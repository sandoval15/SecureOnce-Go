🇺🇸 [English](README.md) | 🇪🇸 Español

# SecureOnce

`SecureOnce` es una adaptación de `sync.Once` de la librería estándar de Go, pensada para los casos en los que necesitás ejecutar algo **una sola vez**, como con el `Once` original, pero donde ese "una sola vez" **no es del todo definitivo**: si las condiciones que permitieron cerrar el `Once` dejan de cumplirse, `SecureOnce` puede reabrirse solo, sin que tengas que gestionar ese estado a mano.

Mantiene (casi) la misma velocidad del `sync.Once` nativo en el fast path, a cambio de un poco más de memoria y cómputo en segundo plano.

## Motivación

`sync.Once` es rapidísimo, pero es **ciego**: una vez que `Do` se ejecuta con éxito, queda cerrado para siempre, sin importar si la condición que lo justificaba sigue siendo válida.

`SecureOnce` agrega una capa de seguridad para esos casos, con dos ideas centrales:

1. **Reintento en caso de error**: si la función a ejecutar falla, el `SecureOnce` no se cierra. La próxima llamada lo vuelve a intentar (a diferencia de `sync.Once`, que se considera "gastado" incluso si el usuario maneja el error manualmente adentro).
2. **Revalidación asíncrona**: una vez cerrado, en la *siguiente* llamada se dispara una goroutine en segundo plano que evalúa una función de escape (`s func() bool`). Si esa función determina que ya no se dan las condiciones para seguir cerrado, `SecureOnce` se reabre, y una futura llamada volverá a ejecutar la función original.
3. **Coalescing de llamadas concurrentes (single-flight)**: mientras está abierto, si varias goroutines llaman a `Do` al mismo tiempo, solo una de ellas (el "líder") ejecuta realmente `f`. El resto ("seguidoras") no llama a `f` por su cuenta — esperan y reciben el mismo resultado que obtuvo el líder. Esto evita ejecuciones redundantes de `f` cuando varios llamadores coinciden mientras un intento anterior todavía no terminó (o sigue fallando).

### ¿Por qué revalidar en la llamada siguiente y no en la misma?

Se podría pensar que sería mejor detectar el error y solucionarlo en la misma llamada. El problema es que eso rompería la velocidad nativa que es justamente la razón de ser de `Once`: agregar lógica de revalidación en el propio hilo de ejecución te obliga a bloquear o esperar un resultado antes de devolver el control.

Con este enfoque, la llamada que detecta la necesidad de revalidar **devuelve el control inmediatamente** (igual que un `Once` normal) y la revalidación ocurre en paralelo, en una goroutine. El costo real es:

- Más memoria/cómputo por la goroutine y por los campos atómicos extra.
- Una comprobación atómica adicional en el fast path (el `CompareAndSwap` de `checkReset`).

A cambio, se gana la capacidad de autocorregirse sin intervención manual, manteniendo el fast path prácticamente al nivel de `sync.Once`.

## Instalación

``` bash
go get <ruta-del-modulo>/secureonce
```

## API

``` go
func (o *SecureOnce) Do(f func() error, s *func() bool, snd int, ms int) error
func (o *SecureOnce) StopReset()
```

- **`f func() error`**: la función que se ejecuta una única vez (mientras el `Once` esté "abierto"). Devuelve su resultado directamente. `nil` cierra el `Once`; un error no-nulo lo mantiene abierto y la próxima llamada lo reintenta.
- **`s *func() bool`**: **puntero** a la función de escape (opcional, pasá `nil` para omitirla). Se evalúa en segundo plano después de que el `Once` ya está cerrado, para decidir si corresponde reabrirlo. Si devuelve `true`, se reabre. Se recibe como puntero, no por valor, a propósito — ver [Benchmarks](#benchmarks) para entender por qué importa.
- **`snd int`**: cuántas veces la goroutine de revalidación en segundo plano sondea la función de escape durante un ciclo.
- **`ms int`**: cuántos milisegundos duerme entre cada sondeo.
- **`StopReset()`**: cancela un ciclo de revalidación en curso antes de que agote sus `snd` sondeos. Útil si ya sabés externamente que la condición cambió y no quieres esperar el intervalo restante.

El valor cero de `SecureOnce` ya está listo para usarse, igual que `sync.Once`. No necesita constructor.

### Comportamiento paso a paso

1. **Mientras está abierto** (`done == false`):

   - Se toma el `Mutex` interno brevemente para decidir el rol del llamador:
     - Si nadie más está ejecutando `f` en este momento (el CAS de `thereIsLeader` de `false` a `true` tiene éxito), el llamador se convierte en **líder**: libera el lock y ejecuta `f` por su cuenta, fuera del mutex.
     - Si ya hay un líder, el llamador se convierte en **seguidor**: registra un canal con buffer en `channels`, libera el lock, y se bloquea esperando en ese canal el resultado del líder — nunca ejecuta `f` por sí mismo.
   - La ejecución de `f` por parte del líder está envuelta en un `recover()`. Si `f` hace panic, ese panic se convierte en el `error` devuelto (se conserva tal cual si ya era un `error`, o se envuelve en uno si no lo era).
   - Si `f` reporta `nil` (y no hizo panic), se marca como cerrado y, en ese mismo éxito, si se pasó una `s` no nula, se guarda (reemplazando la función de escape guardada anteriormente, si había una). Al reabrirse, la función de escape guardada se limpia — así que una llamada posterior a `Do` necesita volver a pasar una `s` no nula si querés que la revalidación siga ocurriendo.
   - Si `f` reporta un error (o hizo panic), ese error se devuelve, pero el `Once` sigue abierto para el próximo intento.
   - En todos los casos (éxito, error o panic) el líder vuelve a tomar el mutex, transmite su resultado a cada canal de las seguidoras en espera, vacía `channels`, y libera el rol de líder (`thereIsLeader = false`) para que una futura llamada pueda convertirse en el nuevo líder.

2. **Una vez cerrado** (`done == true`):

   - Las llamadas siguientes toman el fast path: una simple lectura atómica y `return nil`, sin tocar el mutex ni volver a ejecutar `f`.
   - En ese mismo paso, si no hay ya una revalidación en curso **y hay una función de escape registrada**, se dispara una única goroutine (gracias al `CompareAndSwap` sobre `checkReset`) que sondea la función de escape hasta `snd` veces, durmiendo `ms` milisegundos entre cada sondeo — en vez de lanzar una goroutine nueva por cada llamada al fast path. Esto acota cuántas goroutines se crean bajo alta frecuencia de llamadas; ver [Benchmarks](#benchmarks) para entender por qué importa en la práctica.
   - Si la función de escape devuelve `true` en cualquier sondeo, el `Once` se reabre de inmediato (`done` vuelve a `false`) y deja de sondear. Una futura llamada a `Do` volverá a ejecutar `f` desde cero.
   - `StopReset()` puede llamarse en cualquier momento para cortar un ciclo de sondeo desde afuera.

### Garantías de concurrencia

- `SecureOnce` no se debe copiar después de usarse (igual que `sync.Once`); incluye un campo `noCopy` para que `go vet` lo detecte.
- La función de escape se guarda con `atomic.Pointer`, evitando data races entre quien la registra y la goroutine que la lee.
- Solo una goroutine de revalidación puede estar en vuelo a la vez, gestionada mediante `checkReset` (un `atomic.Bool` con `CompareAndSwap`).
- Solo una goroutine puede ser líder a la vez, gestionado mediante `thereIsLeader` (un `atomic.Bool` con `CompareAndSwap`). El acceso al slice `channels` (seguidoras registrándose, líder transmitiendo el resultado) siempre ocurre bajo el `Mutex`, así que no hay data race ahí aunque el líder ejecute `f` fuera del lock.
- Un panic dentro de `f` es recuperado por el líder y convertido en el `error` devuelto; no tumba al llamador, y `SecureOnce` se mantiene abierto para que la próxima llamada reintente.
- Un panic dentro de la función de escape `s` también se recupera, pero **no** se convierte en error — solo se imprime por stdout y se descarta. `SecureOnce` se mantiene cerrado en ese caso. Conviene que `s` sea libre de panics si dependes de ella para disparar la reapertura.

## Ejemplo de uso

``` go
var once secureonce.SecureOnce

var escape = func() bool {
    // Lógica de escape: solo booleana, liviana.
    return configuracionDesactualizada()
}

func cargarConfiguracion() error {
    return once.Do(
        func() error {
            cfg, e := leerConfigDesdeDisco()
            if e != nil {
                return e
            }
            configGlobal = cfg
            return nil
        },
        &escape,
        10,  // sondea la función de escape hasta 10 veces por ciclo de revalidación
        100, // durmiendo 100ms entre cada sondeo
    )
}
```

- Mientras `leerConfigDesdeDisco` falle, cada llamada a `cargarConfiguracion` reintentará cargar la config.
- Una vez cargada con éxito, las llamadas siguientes son prácticamente gratis.
- Si en algún momento `configuracionDesactualizada` devuelve `true`, la próxima llamada a `Do` (después de la revalidación en segundo plano) volverá a ejecutar `leerConfigDesdeDisco`.

## ⚠️ Importante: sobre la función de escape (`s`)

La función de escape se ejecuta en una goroutine dedicada, fuera del `Mutex` principal, cada vez que se detecta que corresponde revalidar. Por eso es crítico que:

- **Contenga únicamente lógica booleana**: una comparación, una lectura de un flag, un chequeo de expiración, etc.
- **No contenga lógica de negocio pesada, llamadas bloqueantes o I/O costoso.**

Si la función de escape es muy lenta o costosa:

- La goroutine de revalidación demorará más de lo necesario, retrasando el momento en que el `Once` realmente se reabre.
- Puedes introducir **desincronizaciones impredecibles** entre el estado real de tu sistema y el estado que `SecureOnce` cree tener, ya que mientras la goroutine sigue evaluando, todas las llamadas concurrentes siguen tomando el fast path como si nada hubiera cambiado.

En resumen: la función de escape es una señal, no un lugar para trabajar.

## Benchmarks

Medido con `go test -bench=. -benchmem`, comparando el fast path de `SecureOnce` (con el `Once` ya cerrado, `s` resolviendo `false`) contra `sync.Once`. Estos números salieron de iterar de verdad sobre la forma de la API, no de la intención de diseño — cada fila es una medición real tomada mientras se buscaba de dónde venía el costo:

| Variante | ns/op | B/op | allocs/op |
| --- | --- | --- | --- |
| `sync.Once` (baseline de la stdlib) | 1.321 | 0 | 0 |
| Firma original (`f func(*error)`, `s func() bool` por valor), goroutine de reset relanzada en cada llamada al fast path | 89.50 | 24 | 2 |
| Misma firma, sin la goroutine/CAS de reset en el fast path (aísla el costo de lanzar goroutines) | 60.26 | 24 | 2 |
| Firma final (`f func() error`, `s *func() bool`, reset con throttling) | 8.427 | 0 | 0 |

Lo que muestra esa fila del medio: sacar la goroutine de reset casi no movió `allocs/op` (seguía en 2). O sea, la brecha de ~68x no era mayormente por scheduling de goroutines — era por **escape analysis**. El compilador de Go analiza el cuerpo entero de una función una sola vez, de forma estática. Como el `Do` original tomaba la dirección de sus parámetros en algún punto del cuerpo (`o.escapeFunc.Store(&s)` para la clausura, `f(&err)` para el puntero a error), el compilador tenía que asumir de forma conservadora que ambos podían escapar al heap en **cada** llamada, incluso en call sites que nunca tocaban esa rama. Cambiar `f` para que devuelva `error` directamente, y recibir `s` como un puntero ya existente en vez de tomar `&s` adentro de `Do`, eliminó ambas operaciones de "tomar dirección" del cuerpo de la función — eso fue lo que llevó `allocs/op` a cero.

La diferencia restante de ~6.4x contra `sync.Once` (8.427 ns vs 1.321 ns) es el costo real e irreducible de lo único que `sync.Once` no hace: un `CompareAndSwap` extra sobre `checkReset` para decidir si dispara la revalidación. Para cualquier cosa que no se mida en nanosegundos de un solo dígito, esa diferencia es insignificante en la práctica.

## Trade-offs

|                                       | `sync.Once`             | `SecureOnce`                                                                        |
| -------------------------------------- | ------------------------- | -------------------------------------------------------------------------------------- |
| Fast path                              | 1 lectura atómica (~1.3 ns/op, 0 allocs) | 1 lectura atómica + 1 `CompareAndSwap` + `s != nil` (~8.4 ns/op, 0 allocs — ver [Benchmarks](#benchmarks)) |
| Reintento tras error                    | No (queda "gastado")       | Sí, en la próxima llamada                                                               |
| Autorrecuperación / reapertura          | No                         | Sí, vía función de escape asíncrona                                                     |
| Llamadas concurrentes mientras está abierto | Cada una espera el lock interno, solo la primera ejecuta `f` | Coalescidas vía líder/seguidoras: solo el líder ejecuta `f`, las seguidoras reutilizan su resultado |
| Panic dentro de `f`                     | Se propaga al llamador     | Se recupera y se devuelve como `error`; `SecureOnce` sigue abierto para reintentar       |
| Panic dentro de la función de escape `s` | N/A                        | Se recupera y se loguea por stdout, no se expone como error                             |
| Memoria extra                           | —                          | `atomic.Bool`s extra, `atomic.Pointer` para la función de escape, y un slice de canales de seguidoras |
| Cómputo extra                           | —                          | Goroutine ocasional de revalidación                                                     |

`SecureOnce` cambia algo de memoria y cómputo en segundo plano por seguridad y autorrecuperación, sin resignar en gran medida la velocidad del fast path que hace atractivo a `Once` en primer lugar.

## Tests de concurrencia

`test/race_test.go` y `test/bench_test.go` ponen a prueba lo de arriba bajo contención real (miles de goroutines, `go test -race`), en vez de dejarlo como intención sin verificar:

- **`Test_ConcurrentOnceAndRetry`** — 10001 goroutines llaman a `Do` de forma concurrente sobre un `f` que falla hasta su décima ejecución real. Resultado: `f` se ejecuta exactamente 10 veces, confirmando que el mutex serializa por completo cada ejecución de `f` — nada corre en paralelo consigo mismo, aunque el contador compartido dentro de `f` no sea atómico (no necesita serlo, porque solo se toca bajo el lock).
- **`Test_ConcurrentLeader`** — 10001 goroutines llaman a `Do` sobre un `f` que duerme 2s y solo tiene éxito una vez que una condición externa se activa (en t≈3s). Gracias al coalescing líder/seguidoras, todo el lote colapsa en una sola ejecución del líder en vez de 10001 corridas independientes de `f`; esa única ejecución arrancó en t≈0 y terminó de chequear la condición en t≈2s — un segundo antes de que se activara — así que las 10001 llamadas recibieron legítimamente el mismo error, no por un bug sino por timing. Una llamada manual de seguimiento un segundo después tiene éxito, confirmando que el camino de reintento funciona una vez que la condición realmente se cumple.
- **`Test_ConcurrentRestore`** — 50001 goroutines bombardean `Do` mientras una condición externa se activa a los pocos milisegundos, y la función de escape reclama esa transición con un `CompareAndSwap`. Resultado: el conteo de éxitos antes de la reapertura más el conteo de después siempre suma exactamente el total de goroutines (ninguna se pierde ni se cuenta dos veces), y ambos conteos son distintos de cero — confirmando que `SecureOnce` puede reabrirse en pleno vuelo mientras miles de goroutines siguen compitiendo activamente por él, sin perder el rastro de ninguna llamadora.

## Licencia

*Anzhi*
