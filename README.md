🇺🇸 English | 🇪🇸 [Español](README.es.md)

# SecureOnce

`SecureOnce` is an adaptation of Go's standard library `sync.Once`, designed for cases where you need to run something **exactly once** — like the original `Once` — but where that "once" **isn't entirely final**: if the conditions that allowed the `Once` to close stop being true, `SecureOnce` can reopen itself automatically, without you having to manage that state by hand.

It keeps (almost) the same speed as native `sync.Once` on the fast path, in exchange for a bit more memory and background computation.

## Motivation

`sync.Once` is extremely fast, but it's **blind**: once `Do` runs successfully, it stays closed forever, regardless of whether the condition that justified it is still valid.

`SecureOnce` adds a safety layer for those cases, built around two core ideas:

1. **Retry on error**: if the function fails, `SecureOnce` doesn't close. The next call retries it (unlike `sync.Once`, which is considered "spent" even if the caller handles the error manually inside).
2. **Asynchronous revalidation**: once closed, the *next* call triggers a background goroutine that evaluates an escape function (`s func() bool`). If that function determines the conditions for staying closed no longer hold, `SecureOnce` reopens, and a future call to `Do` will run the original function again.
3. **Concurrent-call coalescing (single-flight)**: while it's open, if several goroutines call `Do` at the same time, only one of them (the "leader") actually executes `f`. The rest ("followers") don't call `f` themselves — they wait and receive the exact same result the leader got. This avoids redundant executions of `f` when several callers race in while a previous attempt hasn't finished (or keeps failing).

### Why revalidate on the next call instead of the same one?

You might think it'd be better to detect and fix the error within the same call. The problem is that this would break the native speed that is the whole point of `Once`: adding revalidation logic to the execution thread itself forces you to block or wait for a result before returning control.

With this approach, the call that detects the need to revalidate **returns control immediately** (just like a normal `Once`), and revalidation happens in parallel, in a goroutine. The real cost is:

- More memory/computation from the goroutine and the extra atomic fields.
- One extra atomic check on the fast path (the `CompareAndSwap` in `checkReset`).

In exchange, you gain the ability to self-correct without manual intervention, while keeping the fast path practically at `sync.Once` level.

## Installation

``` bash
go get <module-path>/secureonce
```

## API

``` go
func (o *SecureOnce) Do(f func() error, s *func() bool, snd int, ms int) error
func (o *SecureOnce) StopReset()
```

- **`f func() error`**: the function that runs exactly once (while the `Once` is "open"). It returns its result directly. `nil` closes the `Once`; a non-nil error keeps it open and the next call retries.
- **`s *func() bool`**: **pointer** to the escape function (optional, pass `nil` to skip it). Evaluated in the background after the `Once` is closed, to decide whether it should reopen. If it returns `true`, `SecureOnce` reopens. It's taken as a pointer, not by value, on purpose — see [Benchmarks](#benchmarks) for why that matters.
- **`snd int`**: how many times the background revalidation goroutine polls the escape function during one cycle.
- **`ms int`**: how many milliseconds it sleeps between each poll.
- **`StopReset()`**: cancels an in-flight revalidation cycle early, before it exhausts its `snd` polls. Useful if you already know externally that the condition changed and don't want to wait out the remaining interval.

The zero value of `SecureOnce` is ready to use, just like `sync.Once`. No constructor needed.

### Step-by-step behavior

1. **While open** (`done == false`):

   - The internal `Mutex` is acquired briefly to decide the caller's role:
     - If no one else is currently executing `f` (`thereIsLeader` CAS from `false` to `true` succeeds), the caller becomes the **leader**: it releases the lock and runs `f` on its own, outside the mutex.
     - If someone else is already the leader, the caller becomes a **follower**: it registers a buffered channel in `channels`, releases the lock, and blocks waiting on that channel for the leader's result — it never calls `f` itself.
   - The leader's execution of `f` is wrapped in a `recover()`. If `f` panics, the panic is converted into the returned `error` (preserving it as-is if it was already an `error`, wrapping it otherwise).
   - If `f` reports `nil` (and didn't panic), it's marked as closed and, on this same success, if a non-nil `s` was passed, it's stored (replacing whatever escape function was stored before, if any). On reopen, the stored escape function is cleared — so a later `Do` call needs to pass a non-nil `s` again if you want revalidation to keep happening.
   - If `f` reports an error (or panicked), that error is returned, but the `Once` stays open for the next attempt.
   - In all cases (success, error, or panic) the leader locks the mutex once more, broadcasts its result to every waiting follower's channel, clears `channels`, and releases the leader role (`thereIsLeader = false`) so a future call can become the new leader.

2. **Once closed** (`done == true`):

   - Subsequent calls take the fast path: a simple atomic read and `return nil`, without touching the mutex or running `f` again.
   - At that same step, if there isn't already a revalidation in progress **and an escape function was registered**, a single goroutine is triggered (thanks to the `CompareAndSwap` on `checkReset`) that polls the escape function up to `snd` times, sleeping `ms` milliseconds between polls — instead of spawning a brand-new goroutine on every fast-path call. This bounds how often goroutines get created under high call rates; see [Benchmarks](#benchmarks) for why that matters in practice.
   - If the escape function returns `true` on any poll, the `Once` reopens immediately (`done` goes back to `false`) and stops polling early. A future call to `Do` will run `f` from scratch.
   - `StopReset()` can be called at any time to cut a polling cycle short from the outside.

### Concurrency guarantees

- `SecureOnce` must not be copied after first use (just like `sync.Once`); it includes a `noCopy` field so `go vet` can catch this.
- The escape function is stored using `atomic.Pointer`, avoiding data races between whoever registers it and the goroutine that reads it.
- Only one revalidation goroutine can be in flight at a time, managed via `checkReset` (an `atomic.Bool` with `CompareAndSwap`).
- Only one goroutine can be the leader at a time, managed via `thereIsLeader` (an `atomic.Bool` with `CompareAndSwap`). Access to the `channels` slice (followers registering, leader broadcasting) is always done under the `Mutex`, so there's no data race there even though the leader runs `f` outside the lock.
- A panic inside `f` is recovered by the leader and turned into the returned `error`; it does not crash the caller, and `SecureOnce` stays open so the next call retries.
- A panic inside the escape function `s` is also recovered, but it is **not** turned into an error — it's only printed to stdout and swallowed. `SecureOnce` stays closed in that case. Keep `s` panic-free if you rely on it to trigger a reopen.

## Usage example

``` go
var once secureonce.SecureOnce

var escape = func() bool {
    // Escape logic: boolean only, lightweight.
    return configIsOutdated()
}

func loadConfig() error {
    return once.Do(
        func() error {
            cfg, e := readConfigFromDisk()
            if e != nil {
                return e
            }
            globalConfig = cfg
            return nil
        },
        &escape,
        10,  // poll the escape function up to 10 times per revalidation cycle
        100, // sleeping 100ms between polls
    )
}
```

- As long as `readConfigFromDisk` fails, every call to `loadConfig` will retry loading the config.
- Once loaded successfully, subsequent calls are practically free.
- If at some point `configIsOutdated` returns `true`, the next call to `Do` (after the background revalidation) will run `readConfigFromDisk` again.

## ⚠️ Important: about the escape function (`s`)

The escape function runs in a dedicated goroutine, outside the main `Mutex`, every time a revalidation is triggered. Because of that, it's critical that it:

- **Contains only boolean logic**: a comparison, a flag read, an expiration check, etc.
- **Does not contain heavy business logic, blocking calls, or expensive I/O.**

If the escape function is too slow or expensive:

- The revalidation goroutine will take longer than necessary, delaying the moment the `Once` actually reopens.
- You can introduce **unpredictable desynchronization** between your system's real state and the state `SecureOnce` believes it has, since while the goroutine keeps evaluating, all concurrent calls keep taking the fast path as if nothing had changed.

In short: the escape function is a signal, not a place to do work.

## Benchmarks

Measured with `go test -bench=. -benchmem`, comparing `SecureOnce`'s fast path (the `Once` already closed, `s` resolving `false`) against `sync.Once`. These numbers came out of actually iterating on the API shape, not just from intent — each row is a real measurement taken while tracking down where the cost was coming from:

| Variant | ns/op | B/op | allocs/op |
| --- | --- | --- | --- |
| `sync.Once` (stdlib baseline) | 1.321 | 0 | 0 |
| Original signature (`f func(*error)`, `s func() bool` by value), reset goroutine re-spawned on every fast-path call | 89.50 | 24 | 2 |
| Same signature, reset goroutine/CAS removed from the fast path entirely (isolating goroutine-spawn cost) | 60.26 | 24 | 2 |
| Final signature (`f func() error`, `s *func() bool`, throttled reset) | 8.427 | 0 | 0 |

What that middle row shows: removing the reset goroutine barely moved `allocs/op` (still 2). So the ~68x gap wasn't mostly about goroutine scheduling — it was about **escape analysis**. Go's compiler analyzes a function's whole body once, statically. Because the original `Do` took the address of its parameters somewhere in its body (`o.escapeFunc.Store(&s)` for the closure, `f(&err)` for the error pointer), the compiler had to conservatively assume both could escape to the heap on *every* call, even on call sites that never touched that branch. Changing `f` to return `error` directly, and accepting `s` as an already-existing pointer instead of taking `&s` inside `Do`, removed both address-of operations from the function body — which is what took `allocs/op` to zero.

The remaining ~6.4x over `sync.Once` (8.427 ns vs 1.321 ns) is the real, irreducible cost of the one thing `sync.Once` doesn't do: an extra `CompareAndSwap` on `checkReset` to decide whether to kick off revalidation. For anything that isn't itself measured in single-digit nanoseconds, that difference is negligible in practice.

## Trade-offs

|                                    | `sync.Once`         | `SecureOnce`                                                                 |
| ---------------------------------- | -------------------- | ----------------------------------------------------------------------------- |
| Fast path                          | 1 atomic read (~1.3 ns/op, 0 allocs) | 1 atomic read + 1 `CompareAndSwap` + `s != nil` (~8.4 ns/op, 0 allocs — see [Benchmarks](#benchmarks)) |
| Retry after error                  | No (stays "spent")   | Yes, on the next call                                                          |
| Self-recovery / reopening          | No                   | Yes, via async escape function                                                 |
| Concurrent calls while open        | Each blocks on the internal lock, only the first runs `f` | Coalesced via leader/follower: only the leader runs `f`, followers reuse its result |
| Panic inside `f`                    | Propagates to the caller | Recovered and returned as an `error`; `SecureOnce` stays open for retry        |
| Panic inside the escape function `s`| N/A                   | Recovered and logged to stdout, not surfaced as an error                       |
| Extra memory                       | —                     | Extra `atomic.Bool`s, `atomic.Pointer` for the escape function, and a slice of follower channels |
| Extra computation                   | —                     | Occasional revalidation goroutine                                              |

`SecureOnce` trades a bit of memory and background computation for safety and self-recovery, without giving up much of the fast-path speed that makes `Once` attractive in the first place.

## Concurrency tests

`test/race_test.go` and `test/bench_test.go` exercise the claims above under real contention (thousands of goroutines, `go test -race`), instead of leaving them as unverified intent:

- **`Test_ConcurrentOnceAndRetry`** — 10001 goroutines call `Do` concurrently on an `f` that fails until its 10th real execution. Result: `f` runs exactly 10 times, confirming the mutex fully serializes every execution of `f` — nothing runs in parallel with itself, even though the shared counter inside `f` isn't atomic (it doesn't need to be, since it's only ever touched under the lock).
- **`Test_ConcurrentLeader`** — 10001 goroutines call `Do` on an `f` that sleeps 2s and only succeeds once an external condition flips (at t≈3s). Thanks to leader/follower coalescing, the whole batch collapses into a single leader execution instead of 10001 independent runs of `f`; that one execution started at t≈0 and finished checking the condition at t≈2s — one second before it flipped — so every one of the 10001 callers legitimately received the same error, not because of a bug but because of timing. A manual follow-up call one second later succeeds, confirming the retry path works once the condition is actually met.
- **`Test_ConcurrentRestore`** — 50001 goroutines hammer `Do` while an external condition flips a few milliseconds in, and the escape function claims that transition with a `CompareAndSwap`. Result: the count of successes before the reopen plus the count after always equals the total goroutine count exactly (no goroutine lost or double-counted), and both counts are non-zero — confirming `SecureOnce` can reopen mid-flight while thousands of goroutines are still actively contending for it, without losing track of any caller.

## License

*Anzhi*
