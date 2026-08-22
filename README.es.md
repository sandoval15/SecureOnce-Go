🇺🇸 [English](README.md) | 🇪🇸 Español

# SecureOnce

`SecureOnce` es una adaptación de `sync.Once` de la librería estándar de Go, pensada para los casos en los que necesitás ejecutar algo **una sola vez**, como con el `Once` original, pero donde ese "una sola vez" **no es del todo definitivo**: si las condiciones que permitieron cerrar el `Once` dejan de cumplirse, `SecureOnce` se reabre solo, sin que tengas que gestionar ese estado a mano.

Mantiene el fast path libre de asignaciones y dentro de ~3x del `sync.Once` nativo, a cambio de un poco más de memoria y cómputo en segundo plano.

## Motivación

`sync.Once` es rapidísimo, pero es **ciego**: una vez que `Do` se ejecuta con éxito, queda cerrado para siempre, sin importar si la condición que lo justificaba sigue siendo válida.

`SecureOnce` agrega una capa de seguridad para esos casos, con tres ideas centrales:

1. **Reintento en caso de error**: si la función a ejecutar falla, el `SecureOnce` no se cierra. La próxima llamada lo vuelve a intentar (a diferencia de `sync.Once`, que se considera "gastado" incluso si el usuario maneja el error manualmente adentro).
2. **Revalidación asíncrona**: una vez cerrado, en la *siguiente* llamada se dispara una goroutine en segundo plano que evalúa una función de escape (`func() bool`). Si esa función determina que ya no se dan las condiciones para seguir cerrado, `SecureOnce` se reabre, y una futura llamada volverá a ejecutar la función original.
3. **Coalescing de llamadas concurrentes (single-flight)**: mientras está abierto, si varias goroutines llaman a `Do` al mismo tiempo, solo una de ellas (el "líder") ejecuta realmente `f`. El resto ("seguidoras") no llama a `f` por su cuenta — esperan y reciben el mismo resultado que obtuvo el líder. Esto evita ejecuciones redundantes de `f` cuando varios llamadores coinciden mientras un intento anterior todavía no terminó (o sigue fallando).

### ¿Por qué revalidar en la llamada siguiente y no en la misma?

Se podría pensar que sería mejor detectar el error y solucionarlo en la misma llamada. El problema es que eso rompería la velocidad nativa que es justamente la razón de ser de `Once`: agregar lógica de revalidación en el propio hilo de ejecución te obliga a bloquear o esperar un resultado antes de devolver el control.

Con este enfoque, la llamada que detecta la necesidad de revalidar **devuelve el control inmediatamente** (igual que un `Once` normal) y la revalidación ocurre en paralelo, en una goroutine. El costo real es:

- Más memoria/cómputo por la goroutine y por los campos atómicos extra.
- Una lectura atómica adicional en el fast path.

A cambio, se gana la capacidad de autocorregirse sin intervención manual, manteniendo el fast path cerca del nivel de `sync.Once`.

### ¿Por qué una función de escape y no un TTL?

Un TTL es la alternativa obvia, y encaja bien cuando la expiración es realmente una cuestión de tiempo transcurrido. Pero un TTL solo conoce el reloj: tenés que decidir de antemano *cuánto tiempo* sigue siendo válido el resultado, y va a reabrir en su horario haya cambiado algo o no — demasiado pronto y rehacés trabajo al pedo, demasiado tarde y servís estado viejo por el resto de la ventana.

La función de escape reabre según **la condición misma**, no según una estimación sobre ella, y lo hace sin que el llamador gestione nada: la registrás una vez y `SecureOnce` sigue revalidando durante toda su vida. Un TTL igual se puede expresar acá — una función de escape `func() bool { return time.Since(cargadoEn) > ttl }` te da exactamente ese comportamiento — así que la función de escape es la más general de las dos.

El trade-off es honesto: la revalidación es por sondeo, no instantánea, así que existe una ventana (acotada por `interval`) en la que el `Once` sigue cerrado pero la condición ya cambió. Ver [Importante: sobre la función de escape](#️-importante-sobre-la-función-de-escape).

## Instalación

``` bash
go get github.com/sandoval15/SecureOnce-Go
```

``` go
import secureonce "github.com/sandoval15/SecureOnce-Go"
```

La ruta del módulo termina en `SecureOnce-Go`, pero el paquete se llama `secureonce`. Go lo resuelve solo sin el alias; el alias de arriba simplemente hace explícita esa diferencia en el punto de uso.

## API

``` go
func (o *SecureOnce) Do(f func() error) error
func (o *SecureOnce) SetReset(s func() bool, poll int32, interval time.Duration)
func (o *SecureOnce) StopReset()
```

- **`Do(f func() error) error`**: ejecuta `f` una única vez mientras el `Once` esté "abierto", y devuelve su resultado directamente. `nil` cierra el `Once`; un error no-nulo lo mantiene abierto y la próxima llamada lo reintenta.
- **`SetReset(s, poll, interval)`**: registra la función de escape y su política de sondeo.
  - `s func() bool` — se evalúa en segundo plano después de que el `Once` ya está cerrado, para decidir si corresponde reabrirlo. Devolver `true` lo reabre de inmediato y termina el ciclo antes de tiempo.
  - `poll int32` — cuántas veces sondea `s` un ciclo de revalidación.
  - `interval time.Duration` — cuánto duerme entre sondeos.

  La función de escape **permanece registrada a través de las reaperturas**, así que la autorrecuperación sigue funcionando durante toda la vida del `SecureOnce` sin tener que volver a registrar nada. `SetReset` se puede llamar **en cualquier momento — antes o después de que el `Once` haya cerrado — y tantas veces como haga falta**: gana la llamada más reciente. Un ciclo que ya está en curso termina con la política con la que arrancó, y el siguiente toma la nueva. Pasar una función de escape `nil` desactiva la revalidación.
- **`StopReset()`**: cancela un ciclo de revalidación en curso antes de que agote sus `poll` sondeos. Útil si ya sabés externamente que la condición cambió y no querés esperar el intervalo restante. El pedido es **persistente**: si no hay ningún ciclo en curso, lo consume el primer sondeo del siguiente.

El valor cero de `SecureOnce` ya está listo para usarse, igual que `sync.Once`. No necesita constructor.

### Comportamiento paso a paso

1. **Mientras está abierto** (`done == false`):

   - Se toma el `Mutex` interno brevemente para decidir el rol del llamador:
     - Si nadie más está ejecutando `f` en este momento (el CAS de `thereIsLeader` de `false` a `true` tiene éxito), el llamador se convierte en **líder**: abre una *ronda* nueva para esta generación, libera el lock y ejecuta `f` por su cuenta, fuera del mutex.
     - Si ya hay un líder, el llamador se convierte en **seguidor**: toma la ronda actual, libera el lock y se bloquea en el canal de esa ronda hasta que el líder lo cierre — nunca ejecuta `f` por sí mismo.
   - El líder vuelve a chequear `done` antes de llamar a `f`. Un llamador puede leer `done` como `false` al principio de `Do` y recién llegar al mutex después de que un líder anterior ya cerró el `Once`; sin ese re-chequeo, `f` se ejecutaría de nuevo después de haber terminado.
   - La ejecución de `f` por parte del líder está envuelta en un `recover()`. Si `f` hace panic, ese panic se convierte en el `error` devuelto (se conserva tal cual si ya era un `error`).
   - Si `f` reporta `nil` (y no hizo panic), el `Once` se marca como cerrado.
   - Si `f` reporta un error (o hizo panic), ese error se devuelve, pero el `Once` sigue abierto para el próximo intento.
   - En todos los casos (éxito, error o panic) el líder vuelve a tomar el mutex, publica su resultado en la ronda, cierra el canal de la ronda para liberar a todos los seguidores, y suelta el rol de líder (`thereIsLeader = false`) para que una llamada futura pueda tomarlo.

2. **Una vez cerrado** (`done == true`):

   - Las llamadas siguientes van por el fast path: dos lecturas atómicas y `return nil`, sin tocar el mutex ni volver a ejecutar `f`.
   - En ese mismo paso, si hay una política registrada y no hay ya una revalidación en curso, se dispara una única goroutine que sondea la función de escape hasta `poll` veces, durmiendo `interval` entre sondeos — en lugar de lanzar una goroutine nueva en cada llamada al fast path. Esto acota cuántas goroutines se crean bajo tasas de llamada altas.
   - Si la función de escape devuelve `true` en algún sondeo, el `Once` se reabre inmediatamente (`done` vuelve a `false`) y deja de sondear. Una llamada futura a `Do` va a ejecutar `f` desde cero. Como la revalidación es asíncrona, la llamada que *dispara* el ciclo igual devuelve `nil` — la reapertura la observa una llamada **posterior**.
   - `StopReset()` puede llamarse en cualquier momento para cortar un ciclo de sondeo desde afuera.

### Garantías de concurrencia

- `SecureOnce` no debe copiarse después del primer uso (igual que `sync.Once`); incluye un campo `noCopy` para que `go vet` lo detecte.
- Solo una goroutine puede ser líder a la vez, gestionado con `thereIsLeader` (un `atomic.Bool` con `CompareAndSwap`). **`f` se ejecuta fuera del mutex** — el líder libera el lock antes de llamarla. Lo que serializa las ejecuciones de `f` es el rol de líder, no el lock; el lock es lo que provee la relación *happens-before* entre la ejecución de un líder y la del siguiente, así que el estado que toca `f` no necesita sincronización propia.
- Cada generación de single-flight tiene su **propia ronda** (un canal más un espacio para el resultado). El líder escribe el resultado y después cierra el canal, ambas cosas bajo el mutex; el cierre de un canal ocurre-antes de cada recepción sobre él, así que todos los seguidores ven esa escritura. Como la ronda es por generación, un seguidor desplanificado entre su recepción y la lectura del resultado no puede observar el resultado de un líder *posterior*.
- Solo puede haber una goroutine de revalidación en curso a la vez, gestionado con `checkReset` (un `atomic.Bool` con `CompareAndSwap`).
- La función de escape la copia el `SecureOnce` en `SetReset`. El llamador no conserva estado compartido, así que no hay forma de que un llamador entre en carrera con la goroutine de revalidación reasignándola.
- La política (función de escape, cantidad de sondeos, intervalo) se publica como **un único valor inmutable detrás de un solo `atomic.Pointer`**, no como tres atómicos independientes. Eso es lo que hace seguro un `SetReset` concurrente: un lector nunca puede emparejar una función de escape recién puesta con un conteo de sondeos viejo. Un ciclo de revalidación carga ese puntero una sola vez al arrancar y corre entero sobre esa foto, así que una política cambiada a mitad de ciclo nunca produce una configuración mezclada.
- Un `SecureOnce` que nunca llama a `SetReset` no tiene política alguna. El fast path lo verifica antes de tocarla, así que un uso como `Once` común nunca dereferencia una política nil.
- Un panic dentro de `f` lo recupera el líder y se convierte en el `error` devuelto; no tumba al llamador, todos los seguidores en espera se liberan con ese mismo error, el rol de líder no se filtra, y el `SecureOnce` sigue abierto para que la próxima llamada reintente.
- Un panic dentro de la función de escape `s` también se recupera, pero **no** se convierte en error — solo se imprime por stdout y se descarta. En ese caso el `SecureOnce` sigue cerrado. Mantené `s` libre de panics si dependés de ella para disparar una reapertura.

## Ejemplo de uso

``` go
var once secureonce.SecureOnce

func init() {
    // Lógica de escape: solo booleana, liviana. También se puede registrar
    // después del primer Do, o reemplazar más tarde — gana la más reciente.
    once.SetReset(
        func() bool { return configDesactualizada() },
        10,                     // sondear la función de escape hasta 10 veces por ciclo
        100*time.Millisecond,   // durmiendo 100ms entre sondeos
    )
}

func cargarConfig() error {
    return once.Do(func() error {
        cfg, err := leerConfigDeDisco()
        if err != nil {
            return err
        }
        configGlobal = cfg
        return nil
    })
}
```

- Mientras `leerConfigDeDisco` falle, cada llamada a `cargarConfig` va a reintentar la carga.
- Una vez cargada con éxito, las llamadas siguientes son prácticamente gratis.
- Si en algún momento `configDesactualizada` devuelve `true`, una llamada posterior a `Do` (después de la revalidación en segundo plano) va a volver a ejecutar `leerConfigDeDisco` — y va a seguir haciéndolo cada vez que la config quede vieja, no solo la primera.

## ⚠️ Importante: sobre la función de escape

La función de escape se ejecuta en una goroutine dedicada, fuera del `Mutex` principal, cada vez que se dispara una revalidación. Por eso es crítico que:

- **Contenga solo lógica booleana**: una comparación, la lectura de un flag, un chequeo de expiración, etc.
- **No contenga lógica de negocio pesada, llamadas bloqueantes ni I/O costoso.**

Si la función de escape es demasiado lenta o costosa:

- La goroutine de revalidación va a tardar más de lo necesario, demorando el momento en que el `Once` realmente se reabre.
- Podés introducir una **desincronización impredecible** entre el estado real de tu sistema y el estado que el `SecureOnce` cree tener, ya que mientras la goroutine sigue evaluando, todas las llamadas concurrentes siguen yendo por el fast path como si nada hubiese cambiado.

En resumen: la función de escape es una señal, no un lugar donde hacer trabajo.

## Benchmarks

Medido con `go test -bench=. -benchmem -benchtime=3s -count=5` en un Intel i5-8265U, comparando el fast path de `SecureOnce` (el `Once` ya cerrado, la función de escape resolviendo `false`) contra `sync.Once`. Medianas de cinco corridas:

| Fast path | ns/op | vs `sync.Once` | B/op | allocs/op |
| --- | --- | --- | --- | --- |
| `sync.Once` (línea base de la stdlib) | 1.778 | 1.0x | 0 | 0 |
| `SecureOnce`, sin política registrada | 4.320 | 2.4x | 0 | 0 |
| `SecureOnce`, con política registrada | 5.171 | 2.9x | 0 | 0 |

| Fast path, `RunParallel` (8 hilos) | ns/op | vs `sync.Once` |
| --- | --- | --- |
| `sync.Once` (línea base de la stdlib) | 0.5078 | 1.0x |
| `SecureOnce`, con política registrada | 1.713 | 3.4x |

### Cómo se llegó hasta acá

Estos números salieron de iterar de verdad sobre la forma de la API, no solo de la intención — cada fila de abajo es una medición real tomada mientras se rastreaba de dónde venía el costo. **Los ns/op absolutos no son comparables entre filas**: se midieron en sesiones distintas, en una máquina con distinta carga. La proporción contra la línea base de `sync.Once` de la *misma* sesión es la cifra que significa algo.

| Variante | ns/op | vs `sync.Once` (misma corrida) | allocs/op |
| --- | --- | --- | --- |
| v1 — `f func(*error)`, `s func() bool` por valor, goroutine de reset relanzada en cada llamada del fast path | 89.50 | 67.8x | 2 |
| v1 con la goroutine de reset eliminada por completo (para aislar el costo de lanzarla) | 60.26 | 45.6x | 2 |
| v2 — `f func() error`, `s *func() bool`, reset limitado | 8.427 | 6.4x | 0 |
| v3 — función de escape sacada de `Do` y movida a `SetReset` | 8.151 | 6.0x | 0 |
| v4 — lectura simple antes del CAS de `checkReset` | 3.165 | 2.3x | 0 |
| **v5 (actual)** — política agrupada detrás de un solo `atomic.Pointer` | **5.171** | **2.9x** | **0** |

**Lo que mostró v1 → v2:** sacar la goroutine de reset casi no movió `allocs/op` (seguían siendo 2). Así que la brecha de ~68x no era principalmente cuestión de planificación de goroutines — era **escape analysis**. El compilador de Go analiza el cuerpo entero de una función una sola vez, de forma estática. Como el `Do` original tomaba la dirección de sus parámetros en algún punto de su cuerpo (`o.escapeFunc.Store(&s)` para el closure, `f(&err)` para el puntero al error), el compilador tenía que asumir de forma conservadora que ambos podían escapar al heap en *cada* llamada, incluso en los call sites que nunca tocaban esa rama. Cambiar `f` para que devuelva `error` directamente, y sacar los address-of del cuerpo de `Do`, es lo que llevó `allocs/op` a cero.

**Por qué v3:** recibir `s *func() bool` mantenía a `Do` libre de asignaciones, pero solo empujándole el puntero al llamador — que entonces tenía que mantener la función de escape en una variable viva y podía reasignarla mientras la goroutine de revalidación la estaba dereferenciando. `go test -race` marcó eso como un data race real. Mover el registro a `SetReset` deja el address-of en una función que no está en el hot path, así que `Do` se queda en 0 allocs *y* el llamador no conserva estado compartido.

**Lo que mostró v3 → v4, y por qué el número monohilo mentía:** el mismo benchmark corrido en paralelo contaba una historia muy distinta.

| Variante | ns/op (`RunParallel`, 8 hilos) | vs `sync.Once` (misma corrida) |
| --- | --- | --- |
| v3 — `CompareAndSwap` incondicional en el fast path | 25.26 | 95x |
| v4 — lectura simple antes del CAS | 0.8389 | 3.2x |

Un `CompareAndSwap` es una escritura *exclusiva* sobre una línea de caché incluso cuando falla. Con todos los núcleos ejecutando `Do` en un loop, esa línea rebota entre núcleos, y el fast path se derrumbaba a ~95x más lento que `sync.Once` — justo bajo la concurrencia para la que existe un `Once`. Poner el CAS detrás de un `Load` simple devuelve el caso común a una lectura *compartida*, y el costo en paralelo cae ~30x. La semántica no cambia: perder esa carrera solo saltea un disparo de revalidación, y la llamada siguiente arranca el ciclo igual.

**Lo que costó v5, y por qué vale la pena:** agrupar la política detrás de un solo `atomic.Pointer` movió el fast path de 2.3x a 2.9x sobre `sync.Once`. Eso no es ruido — leer la función de escape ahora implica cargar un puntero *y* dereferenciarlo, un acceso a memoria extra en otra línea de caché, mientras que v4 leía el puntero a función directamente. Lo que se compra es correctitud que v4 no tenía: tres atómicos independientes permitían que un lector emparejara una función de escape recién puesta con un conteo de sondeos viejo, y `SetReset` solo se podía llamar antes de que el `Once` cerrara. Un solo puntero publica los tres campos como una unidad indivisible, que es justamente lo que hace seguro llamar a `SetReset` en cualquier momento, desde cualquier goroutine, tantas veces como quieras.

Para cualquier cosa que no se mida en nanosegundos de un solo dígito, un fast path de ~5 ns es indistinguible de uno de ~1.8 ns.

## Trade-offs

|                                    | `sync.Once`         | `SecureOnce`                                                                 |
| ---------------------------------- | -------------------- | ----------------------------------------------------------------------------- |
| Fast path                          | 1 lectura atómica (~1.8 ns/op, 0 allocs) | 2–3 lecturas atómicas (~5.2 ns/op, 0 allocs — ver [Benchmarks](#benchmarks)) |
| Reintento tras error               | No (queda "gastado") | Sí, en la llamada siguiente                                                    |
| Autorrecuperación / reapertura     | No                   | Sí, vía función de escape asíncrona, de forma repetible                        |
| Llamadas concurrentes estando abierto | Cada una se bloquea en el lock interno, solo la primera ejecuta `f` | Coalescidas vía líder/seguidor: solo el líder ejecuta `f`, los seguidores reutilizan su resultado |
| Panic dentro de `f`                 | Se propaga al llamador | Recuperado y devuelto como `error` al líder y a cada seguidor; el `SecureOnce` queda abierto para reintentar |
| Panic dentro de la función de escape `s` | N/A              | Recuperado y logueado por stdout, no se expone como error                      |
| Memoria extra                      | —                     | `atomic.Bool`s extra, un `atomic.Pointer` para la función de escape, y una ronda (canal + resultado) por generación con contención |
| Cómputo extra                      | —                     | Goroutine de revalidación ocasional                                            |

`SecureOnce` cambia un poco de memoria y cómputo en segundo plano por seguridad y autorrecuperación, sin resignar gran parte de la velocidad del fast path que es lo que hace atractivo a `Once` en primer lugar.

## Tests de concurrencia

`test/race_test.go` ejercita las afirmaciones de arriba bajo contención real (miles de goroutines, `go test -race`), en vez de dejarlas como intención sin verificar:

- **`Test_ZeroValueIsUsable`** — el valor cero funciona sin constructor y sin inicialización perezosa, exactamente como `sync.Once`.
- **`Test_FollowersReceiveLeaderError`** — se retiene al líder dentro de `f` hasta que 500 seguidores están demostrablemente estacionados; cada uno de ellos recibe el error exacto del líder, y `f` se ejecuta exactamente una vez. Un seguidor que recibiera `nil` en silencio mientras el líder falló sería peor que no tener coalescing.
- **`Test_ConcurrentOnceAndRetry`** — 10001 goroutines llaman a `Do` concurrentemente sobre una `f` que falla hasta su décima ejecución real. Verifica que `f` corrió **exactamente** 10 veces (9 fallos + 1 éxito): no "como máximo", así que una `f` que se ejecute después de que el `Once` ya cerró hace fallar el test.
- **`Test_ConcurrentLeader`** — 10001 goroutines llaman a `Do` sobre una `f` gobernada por un canal, no por un reloj. Todo el lote colapsa en una sola ejecución de `f`, cada llamador recibe el error de ese único líder, y un reintento posterior tiene éxito. Usar un canal es deliberado: la propiedad bajo test es el coalescing, no si el planificador cumple un plazo.
- **`Test_ConcurrentRestore`** — 50001 goroutines martillan `Do` mientras una condición externa cambia a los pocos milisegundos, y la función de escape reclama esa transición con un `CompareAndSwap`. La cuenta de éxitos antes de la reapertura más la cuenta posterior da exactamente el total de goroutines (ninguna perdida ni contada dos veces), y ambas cuentas son distintas de cero.
- **`Test_PanicInDoBecomesError`** — un panic con string se convierte en un error envuelto, un panic con `error` se conserva tal cual, y el `Once` queda abierto para reintentar después.
- **`Test_PanicDoesNotLeakLeaderRole`** — después de que `f` hace panic, 200 llamadores posteriores completan todos. Un rol de líder filtrado los bloquearía a todos para siempre.
- **`Test_FollowersReleasedWhenLeaderPanics`** — 100 seguidores estacionados detrás de un líder que hace panic se liberan todos con su error recuperado, en vez de quedar esperando en el canal.
- **`Test_PanicInEscapeFunctionIsContained`** — una función de escape que hace panic no tumba el proceso, no reabre el `Once`, y lo deja usable.
- **`Test_EscapeFunctionReopens`** — el `Once` sigue cerrado mientras la función de escape devuelve `false`, y se reabre cuando devuelve `true`.
- **`Test_ReopenIsRepeatable`** — la función de escape sobrevive a una reapertura, así que la autorrecuperación sigue funcionando indefinidamente en vez de ser de un solo uso.
- **`Test_StopResetCancelsCycle`** — `StopReset()` corta un ciclo de 50 sondeos, y no ocurre ningún sondeo más después.
- **`Test_NoResetConfiguredIsSafe`** — 1000 goroutines martillan un `SecureOnce` que nunca registra una política. La config de revalidación es nil en ese estado, y el fast path no debe dereferenciarla.
- **`Test_SetResetAfterDo`** — una política registrada *después* de que el `Once` ya cerró igual tiene efecto y lo reabre.
- **`Test_SetResetIsReconfigurable`** — un segundo `SetReset` reemplaza al primero: la función de escape nueva empieza a sondearse y la reemplazada deja de hacerlo.

Para correrlos:

``` bash
go test -race ./test/
go test -bench=. -benchmem -run='^$' ./test/
```

## Licencia

[MIT](LICENSE) © Anzhi
