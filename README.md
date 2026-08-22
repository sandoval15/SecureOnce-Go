🇺🇸 English | 🇪🇸 [Español](README.es.md)

# SecureOnce

`SecureOnce` is an adaptation of Go's standard library `sync.Once`, designed for cases where you need to run something **exactly once** — like the original `Once` — but where that "once" **isn't entirely final**: if the conditions that allowed the `Once` to close stop being true, `SecureOnce` reopens itself automatically, without you having to manage that state by hand.

It keeps the fast path allocation-free and within ~3x of native `sync.Once`, in exchange for a bit more memory and background computation.

## Motivation

`sync.Once` is extremely fast, but it's **blind**: once `Do` runs successfully, it stays closed forever, regardless of whether the condition that justified it is still valid.

`SecureOnce` adds a safety layer for those cases, built around three core ideas:

1. **Retry on error**: if the function fails, `SecureOnce` doesn't close. The next call retries it (unlike `sync.Once`, which is considered "spent" even if the caller handles the error manually inside).
2. **Asynchronous revalidation**: once closed, the *next* call triggers a background goroutine that evaluates an escape function (`func() bool`). If that function determines the conditions for staying closed no longer hold, `SecureOnce` reopens, and a future call to `Do` will run the original function again.
3. **Concurrent-call coalescing (single-flight)**: while it's open, if several goroutines call `Do` at the same time, only one of them (the "leader") actually executes `f`. The rest ("followers") don't call `f` themselves — they wait and receive the exact same result the leader got. This avoids redundant executions of `f` when several callers race in while a previous attempt hasn't finished (or keeps failing).

### Why revalidate on the next call instead of the same one?

You might think it'd be better to detect and fix the error within the same call. The problem is that this would break the native speed that is the whole point of `Once`: adding revalidation logic to the execution thread itself forces you to block or wait for a result before returning control.

With this approach, the call that detects the need to revalidate **returns control immediately** (just like a normal `Once`), and revalidation happens in parallel, in a goroutine. The real cost is:

- More memory/computation from the goroutine and the extra atomic fields.
- One extra atomic read on the fast path.

In exchange, you gain the ability to self-correct without manual intervention, while keeping the fast path close to `sync.Once` level.

### Why an escape function instead of a TTL?

A TTL is the obvious alternative, and it's a fine fit when expiry really is a matter of elapsed time. But a TTL only knows the clock: you have to decide up front *how long* the result stays valid, and it will reopen on schedule whether or not anything actually changed — too early and you redo work for nothing, too late and you serve stale state for the rest of the window.

The escape function reopens on **the condition itself**, not on a guess about it, and it does so without the caller managing any of it: you register it once and `SecureOnce` keeps revalidating for its whole lifetime. A TTL is still expressible here — an escape function of `func() bool { return time.Since(loadedAt) > ttl }` gives you exactly that behavior — so the escape function is the more general of the two.

The trade-off is honest: revalidation is polled, not instantaneous, so there is a window (bounded by `interval`) where the once is closed but the condition has already changed. See [Important: about the escape function](#️-important-about-the-escape-function).

## Installation

``` bash
go get github.com/sandoval15/SecureOnce-Go
```

``` go
import secureonce "github.com/sandoval15/SecureOnce-Go"
```

The module path ends in `SecureOnce-Go`, but the package is named `secureonce`. Go will resolve it without the alias; the alias above just makes the mismatch explicit at the call site.

## API

``` go
func (o *SecureOnce) Do(f func() error) error
func (o *SecureOnce) SetReset(s func() bool, poll int32, interval time.Duration)
func (o *SecureOnce) StopReset()
```

- **`Do(f func() error) error`**: runs `f` exactly once while the `Once` is "open", and returns its result directly. `nil` closes the `Once`; a non-nil error keeps it open and the next call retries.
- **`SetReset(s, poll, interval)`**: registers the escape function and its polling policy.
  - `s func() bool` — evaluated in the background after the `Once` is closed, to decide whether it should reopen. Returning `true` reopens it immediately and ends the cycle early.
  - `poll int32` — how many times one revalidation cycle polls `s`.
  - `interval time.Duration` — how long it sleeps between polls.

  The escape function **stays registered across reopens**, so self-recovery keeps working for the lifetime of the `SecureOnce` without re-registering anything. `SetReset` can be called **at any point — before or after the `Once` has closed — and as many times as needed**: the most recent call wins. A cycle already in flight finishes under the policy it started with, and the next one picks up the new policy. Passing a `nil` escape function disables revalidation.
- **`StopReset()`**: cancels an in-flight revalidation cycle early, before it exhausts its `poll` polls. Useful if you already know externally that the condition changed and don't want to wait out the remaining interval. The request is **sticky**: if no cycle is in flight, it's consumed by the first poll of the next one.

The zero value of `SecureOnce` is ready to use, just like `sync.Once`. No constructor needed.

### Step-by-step behavior

1. **While open** (`done == false`):

   - The internal `Mutex` is acquired briefly to decide the caller's role:
     - If no one else is currently executing `f` (`thereIsLeader` CAS from `false` to `true` succeeds), the caller becomes the **leader**: it opens a fresh *round* for this generation, releases the lock, and runs `f` on its own, outside the mutex.
     - If someone else is already the leader, the caller becomes a **follower**: it takes the current round, releases the lock, and blocks on that round's channel until the leader closes it — it never calls `f` itself.
   - The leader re-checks `done` before calling `f`. A caller can read `done` as `false` at the top of `Do` and only reach the mutex after a previous leader has already closed the once; without that re-check, `f` would run again after completion.
   - The leader's execution of `f` is wrapped in a `recover()`. If `f` panics, the panic is converted into the returned `error` (preserving it as-is if it was already an `error`).
   - If `f` reports `nil` (and didn't panic), the once is marked as closed.
   - If `f` reports an error (or panicked), that error is returned, but the `Once` stays open for the next attempt.
   - In all cases (success, error, or panic) the leader locks the mutex once more, publishes its result into the round, closes the round's channel to release every follower, and releases the leader role (`thereIsLeader = false`) so a future call can become the new leader.

2. **Once closed** (`done == true`):

   - Subsequent calls take the fast path: two atomic reads and `return nil`, without touching the mutex or running `f` again.
   - At that same step, if a policy is registered and there isn't already a revalidation in progress, a single goroutine is triggered that polls the escape function up to `poll` times, sleeping `interval` between polls — instead of spawning a brand-new goroutine on every fast-path call. This bounds how often goroutines get created under high call rates.
   - If the escape function returns `true` on any poll, the `Once` reopens immediately (`done` goes back to `false`) and stops polling early. A future call to `Do` will run `f` from scratch. Because revalidation is asynchronous, the call that *triggers* the cycle still returns `nil` — the reopen is observed by a **later** call.
   - `StopReset()` can be called at any time to cut a polling cycle short from the outside.

### Concurrency guarantees

- `SecureOnce` must not be copied after first use (just like `sync.Once`); it includes a `noCopy` field so `go vet` can catch this.
- Only one goroutine can be the leader at a time, managed via `thereIsLeader` (an `atomic.Bool` with `CompareAndSwap`). **`f` itself runs outside the mutex** — the leader releases the lock before calling it. What serializes executions of `f` is the leader role, not the lock; the lock is what provides the happens-before edge between one leader's run and the next, so state that `f` touches needs no extra synchronization of its own.
- Each single-flight generation gets its **own round** (a channel plus a result slot). The leader writes the result and then closes the channel, both under the mutex; a channel close happens-before every receive on it, so all followers observe that write. Because the round is per-generation, a follower descheduled between its receive and its read of the result cannot observe a *later* leader's result.
- Only one revalidation goroutine can be in flight at a time, managed via `checkReset` (an `atomic.Bool` with `CompareAndSwap`).
- The escape function is copied into the `SecureOnce` by `SetReset`. The caller keeps no aliased state, so there is no way for a caller to race with the revalidation goroutine by reassigning it.
- The policy (escape function, poll count, interval) is published as **one immutable value behind a single `atomic.Pointer`**, not as three independent atomics. That is what makes a concurrent `SetReset` safe: a reader can never pair a brand-new escape function with a stale poll count. A revalidation cycle loads that pointer once at the start and runs entirely off that snapshot, so a policy swapped in mid-cycle never produces a mixed configuration.
- A `SecureOnce` that never calls `SetReset` has no policy at all. The fast path checks for that before touching it, so a plain `Once` usage never dereferences a nil policy.
- A panic inside `f` is recovered by the leader and turned into the returned `error`; it does not crash the caller, every waiting follower is released with that same error, the leader role is not leaked, and `SecureOnce` stays open so the next call retries.
- A panic inside the escape function `s` is also recovered, but it is **not** turned into an error — it's only printed to stdout and swallowed. `SecureOnce` stays closed in that case. Keep `s` panic-free if you rely on it to trigger a reopen.

## Usage example

``` go
var once secureonce.SecureOnce

func init() {
    // Escape logic: boolean only, lightweight. This can also be registered
    // after the first Do, or replaced later — the most recent call wins.
    once.SetReset(
        func() bool { return configIsOutdated() },
        10,                     // poll the escape function up to 10 times per cycle
        100*time.Millisecond,   // sleeping 100ms between polls
    )
}

func loadConfig() error {
    return once.Do(func() error {
        cfg, err := readConfigFromDisk()
        if err != nil {
            return err
        }
        globalConfig = cfg
        return nil
    })
}
```

- As long as `readConfigFromDisk` fails, every call to `loadConfig` will retry loading the config.
- Once loaded successfully, subsequent calls are practically free.
- If at some point `configIsOutdated` returns `true`, a subsequent call to `Do` (after the background revalidation) will run `readConfigFromDisk` again — and it will keep doing so every time the config goes stale, not just the first time.

## ⚠️ Important: about the escape function

The escape function runs in a dedicated goroutine, outside the main `Mutex`, every time a revalidation is triggered. Because of that, it's critical that it:

- **Contains only boolean logic**: a comparison, a flag read, an expiration check, etc.
- **Does not contain heavy business logic, blocking calls, or expensive I/O.**

If the escape function is too slow or expensive:

- The revalidation goroutine will take longer than necessary, delaying the moment the `Once` actually reopens.
- You can introduce **unpredictable desynchronization** between your system's real state and the state `SecureOnce` believes it has, since while the goroutine keeps evaluating, all concurrent calls keep taking the fast path as if nothing had changed.

In short: the escape function is a signal, not a place to do work.

## Benchmarks

Measured with `go test -bench=. -benchmem -benchtime=3s -count=5` on an Intel i5-8265U, comparing `SecureOnce`'s fast path (the `Once` already closed, the escape function resolving `false`) against `sync.Once`. Medians of five runs:

| Fast path | ns/op | vs `sync.Once` | B/op | allocs/op |
| --- | --- | --- | --- | --- |
| `sync.Once` (stdlib baseline) | 1.778 | 1.0x | 0 | 0 |
| `SecureOnce`, no policy registered | 4.320 | 2.4x | 0 | 0 |
| `SecureOnce`, policy registered | 5.171 | 2.9x | 0 | 0 |

| Fast path, `RunParallel` (8 threads) | ns/op | vs `sync.Once` |
| --- | --- | --- |
| `sync.Once` (stdlib baseline) | 0.5078 | 1.0x |
| `SecureOnce`, policy registered | 1.713 | 3.4x |

### How it got here

These numbers came out of actually iterating on the API shape, not just from intent — each row below is a real measurement taken while tracking down where the cost was coming from. **Absolute ns/op are not comparable across rows**: they were measured in different sessions, on a machine under different load. The ratio against the `sync.Once` baseline of the *same* session is the figure that means something.

| Variant | ns/op | vs `sync.Once` (same run) | allocs/op |
| --- | --- | --- | --- |
| v1 — `f func(*error)`, `s func() bool` by value, reset goroutine re-spawned on every fast-path call | 89.50 | 67.8x | 2 |
| v1 with the reset goroutine removed entirely (isolating goroutine-spawn cost) | 60.26 | 45.6x | 2 |
| v2 — `f func() error`, `s *func() bool`, throttled reset | 8.427 | 6.4x | 0 |
| v3 — escape function moved out of `Do` into `SetReset` | 8.151 | 6.0x | 0 |
| v4 — plain read in front of the `checkReset` CAS | 3.165 | 2.3x | 0 |
| **v5 (current)** — policy grouped behind one `atomic.Pointer` | **5.171** | **2.9x** | **0** |

**What v1 → v2 showed:** removing the reset goroutine barely moved `allocs/op` (still 2). So the ~68x gap wasn't mostly about goroutine scheduling — it was about **escape analysis**. Go's compiler analyzes a function's whole body once, statically. Because the original `Do` took the address of its parameters somewhere in its body (`o.escapeFunc.Store(&s)` for the closure, `f(&err)` for the error pointer), the compiler had to conservatively assume both could escape to the heap on *every* call, even on call sites that never touched that branch. Changing `f` to return `error` directly, and removing the address-of operations from `Do`'s body, is what took `allocs/op` to zero.

**Why v3:** taking `s *func() bool` kept `Do` allocation-free, but only by pushing the pointer onto the caller — who then had to keep the escape function in a live variable and could reassign it while the revalidation goroutine was dereferencing it. `go test -race` flagged that as a real data race. Moving registration into `SetReset` puts the address-of in a function that isn't on the hot path, so `Do` stays at 0 allocs *and* the caller keeps no aliased state.

**What v3 → v4 showed, and why the single-threaded number was lying:** the same benchmark run in parallel told a very different story.

| Variant | ns/op (`RunParallel`, 8 threads) | vs `sync.Once` (same run) |
| --- | --- | --- |
| v3 — unconditional `CompareAndSwap` on the fast path | 25.26 | 95x |
| v4 — plain read in front of the CAS | 0.8389 | 3.2x |

A `CompareAndSwap` is an *exclusive* write to a cache line even when it fails. With every core running `Do` in a loop, that line ping-pongs between cores, and the fast path collapsed to ~95x slower than `sync.Once` — precisely under the concurrency a `Once` exists for. Gating the CAS behind a plain `Load` turns the common case back into a *shared* read, and the parallel cost drops ~30x. The semantics are unchanged: losing that race only skips one revalidation trigger, and the next call starts the cycle anyway.

**What v5 cost, and why it is worth it:** grouping the policy behind a single `atomic.Pointer` moved the fast path from 2.3x to 2.9x over `sync.Once`. That is not noise — reading the escape function now means loading a pointer *and* dereferencing it, one extra memory access on a separate cache line, where v4 read the function pointer directly. What it buys is correctness v4 did not have: three independent atomics let a reader pair a brand-new escape function with a stale poll count, and `SetReset` could only be called before the once closed. One pointer publishes all three fields as an indivisible unit, which is what makes `SetReset` safe to call at any time, from any goroutine, as often as you like.

For anything that is not itself measured in single-digit nanoseconds, a ~5 ns fast path is indistinguishable from a ~1.8 ns one.

## Trade-offs

|                                    | `sync.Once`         | `SecureOnce`                                                                 |
| ---------------------------------- | -------------------- | ----------------------------------------------------------------------------- |
| Fast path                          | 1 atomic read (~1.8 ns/op, 0 allocs) | 2–3 atomic reads (~5.2 ns/op, 0 allocs — see [Benchmarks](#benchmarks)) |
| Retry after error                  | No (stays "spent")   | Yes, on the next call                                                          |
| Self-recovery / reopening          | No                   | Yes, via async escape function, repeatably                                     |
| Concurrent calls while open        | Each blocks on the internal lock, only the first runs `f` | Coalesced via leader/follower: only the leader runs `f`, followers reuse its result |
| Panic inside `f`                    | Propagates to the caller | Recovered and returned as an `error` to the leader and every follower; `SecureOnce` stays open for retry |
| Panic inside the escape function `s`| N/A                   | Recovered and logged to stdout, not surfaced as an error                       |
| Extra memory                       | —                     | Extra `atomic.Bool`s, an `atomic.Pointer` for the escape function, and one round (channel + result) per contended generation |
| Extra computation                   | —                     | Occasional revalidation goroutine                                              |

`SecureOnce` trades a bit of memory and background computation for safety and self-recovery, without giving up much of the fast-path speed that makes `Once` attractive in the first place.

## Concurrency tests

`test/race_test.go` exercises the claims above under real contention (thousands of goroutines, `go test -race`), instead of leaving them as unverified intent:

- **`Test_ZeroValueIsUsable`** — the zero value works with no constructor and no lazy initialization, exactly like `sync.Once`.
- **`Test_FollowersReceiveLeaderError`** — a leader is held inside `f` until 500 followers are provably parked; every one of them receives the leader's exact error value, and `f` runs exactly once. A follower that silently receives `nil` while the leader failed would be worse than no coalescing at all.
- **`Test_ConcurrentOnceAndRetry`** — 10001 goroutines call `Do` concurrently on an `f` that fails until its 10th real execution. Asserts `f` ran **exactly** 10 times (9 failures + 1 success): not "at most", so an `f` that runs after the once has already closed fails the test.
- **`Test_ConcurrentLeader`** — 10001 goroutines call `Do` on an `f` gated on a channel, not a wall clock. The whole batch collapses onto a single execution of `f`, every caller receives that one leader's error, and a retry afterwards succeeds. Gating on a channel is deliberate: the property under test is coalescing, not whether the scheduler meets a deadline.
- **`Test_ConcurrentRestore`** — 50001 goroutines hammer `Do` while an external condition flips a few milliseconds in, and the escape function claims that transition with a `CompareAndSwap`. The count of successes before the reopen plus the count after equals the total goroutine count exactly (no goroutine lost or double-counted), and both counts are non-zero.
- **`Test_PanicInDoBecomesError`** — a string panic becomes a wrapped error, an `error` panic is preserved as-is, and the once stays open for a retry afterwards.
- **`Test_PanicDoesNotLeakLeaderRole`** — after `f` panics, 200 later callers all complete. A leaked leader role would block every one of them forever.
- **`Test_FollowersReleasedWhenLeaderPanics`** — 100 followers parked behind a leader that panics are all released with its recovered error, not left waiting on the channel.
- **`Test_PanicInEscapeFunctionIsContained`** — a panicking escape function doesn't take the process down, doesn't reopen the once, and leaves it usable.
- **`Test_EscapeFunctionReopens`** — the once stays closed while the escape function returns `false`, and reopens once it returns `true`.
- **`Test_ReopenIsRepeatable`** — the escape function survives a reopen, so self-recovery keeps working indefinitely instead of being a one-shot.
- **`Test_StopResetCancelsCycle`** — `StopReset()` cuts a 50-poll cycle short, and no further polls happen afterwards.
- **`Test_NoResetConfiguredIsSafe`** — 1000 goroutines hammer a `SecureOnce` that never registers a policy. The revalidation config is nil in that state, and the fast path must not dereference it.
- **`Test_SetResetAfterDo`** — a policy registered *after* the once has already closed still takes effect and reopens it.
- **`Test_SetResetIsReconfigurable`** — a second `SetReset` replaces the first: the new escape function starts being polled and the replaced one stops.

Run them with:

``` bash
go test -race ./test/
go test -bench=. -benchmem -run='^$' ./test/
```

## License

[MIT](LICENSE) © Anzhi
