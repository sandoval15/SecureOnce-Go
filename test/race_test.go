package test

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	so "github.com/sandoval15/SecureOnce-Go"
)

// The zero value must be usable with no constructor and no lazy init, exactly
// like sync.Once.
func Test_ZeroValueIsUsable(t *testing.T) {
	var once so.SecureOnce
	if err := once.Do(func() error { return nil }); err != nil {
		t.Fatalf("first Do on a zero value returned %v, want nil", err)
	}
	if err := once.Do(func() error { t.Fatal("f ran twice"); return nil }); err != nil {
		t.Fatalf("fast path returned %v, want nil", err)
	}
}

// Coalescing must hand followers the leader's actual result. A follower that
// silently gets nil while the leader failed is worse than no coalescing at all.
func Test_FollowersReceiveLeaderError(t *testing.T) {
	var once so.SecureOnce
	var wg sync.WaitGroup
	var runs atomic.Int32
	var entered atomic.Int32

	want := errors.New("leader failed")
	started := make(chan struct{})
	release := make(chan struct{})

	f := func() error {
		runs.Add(1)
		close(started)
		<-release
		return want
	}

	wg.Add(1)
	go func() { defer wg.Done(); once.Do(f) }()
	<-started // a leader is now provably inside f

	const followers = 500
	got := make([]error, followers)
	for i := range followers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			entered.Add(1)
			got[i] = once.Do(f)
		}()
	}
	for entered.Load() < followers { // let every follower reach Do
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // and park inside it
	close(release)
	wg.Wait()

	for i, e := range got {
		if !errors.Is(e, want) {
			t.Fatalf("follower %d got %v, want %v", i, e, want)
		}
	}
	if r := runs.Load(); r != 1 {
		t.Fatalf("f ran %d times, want 1: followers did not coalesce", r)
	}
}

func Test_ConcurrentOnceAndRetry(t *testing.T) {
	var once so.SecureOnce
	var wg sync.WaitGroup
	var num int // guarded by the leader role, never run concurrently with itself

	for range 10001 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			once.Do(func() error {
				num += 1
				if num < 10 {
					return fmt.Errorf("error")
				}
				return nil
			})
		}()
	}
	wg.Wait()

	if num != 10 {
		t.Fatalf("f must run exactly 10 times (9 failures + 1 success), ran %d", num)
	}
}

// Coalescing under contention: thousands of callers collapse onto very few real
// executions of f, and the once still retries correctly once f can succeed.
//
// Deliberately gated on a channel rather than a wall clock: the property under
// test is coalescing, not whether the scheduler meets a deadline.
func Test_ConcurrentLeader(t *testing.T) {
	var once so.SecureOnce
	var wg sync.WaitGroup
	var runs atomic.Int32
	var nErr atomic.Int32
	var entered atomic.Int32

	want := errors.New("not ready yet")
	release := make(chan struct{})

	f := func() error {
		runs.Add(1)
		<-release
		return want
	}

	const n = 10001
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			entered.Add(1)
			if err := once.Do(f); err != nil {
				if !errors.Is(err, want) {
					t.Errorf("caller got %v, want %v", err, want)
				}
				nErr.Add(1)
			}
		}()
	}
	for entered.Load() < n {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	if r := runs.Load(); r > 5 {
		t.Fatalf("f ran %d times for %d callers: coalescing is not working", r, n)
	}
	if nErr.Load() != n {
		t.Fatalf("%d callers reported an error, want all %d", nErr.Load(), n)
	}
	t.Logf("%d callers collapsed onto %d execution(s) of f", n, runs.Load())

	if err := once.Do(func() error { return nil }); err != nil {
		t.Fatalf("retry after the failures returned %v, want nil", err)
	}
}

func Test_ConcurrentRestore(t *testing.T) {
	var once so.SecureOnce
	var wg sync.WaitGroup
	var pass atomic.Bool
	var tr atomic.Bool
	var t1 atomic.Int32
	var t2 atomic.Int32

	// CompareAndSwap so the transition is claimed exactly once.
	once.SetReset(func() bool { return pass.CompareAndSwap(true, false) }, 10, 100*time.Millisecond)

	tr.Store(true)
	go func() {
		time.Sleep(9 * time.Millisecond)
		pass.Store(true)
		tr.Store(false)
	}()

	const n = 50001
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := once.Do(func() error { return nil }); err == nil {
				if tr.Load() {
					t1.Add(1)
				} else {
					t2.Add(1)
				}
			}
		}()
	}
	wg.Wait()

	if t1.Load() == 0 || t2.Load() == 0 {
		t.Fatalf("the once did not reopen mid-flight (before=%d, after=%d)", t1.Load(), t2.Load())
	}
	if got := t1.Load() + t2.Load(); got != n {
		t.Fatalf("accounted for %d callers, want %d: a caller was lost or double counted", got, n)
	}
	t.Logf("reopened mid-flight: %d callers before, %d after", t1.Load(), t2.Load())
}

func Test_PanicInDoBecomesError(t *testing.T) {
	var once so.SecureOnce

	err := once.Do(func() error { panic("boom") })
	if err == nil {
		t.Fatal("a panic inside f must surface as an error")
	}
	t.Logf("string panic -> %v", err)

	sentinel := errors.New("sentinel")
	if err = once.Do(func() error { panic(sentinel) }); !errors.Is(err, sentinel) {
		t.Fatalf("an error panic must be preserved as-is, got %v", err)
	}

	// The once must still be open: a panic is a failure, not a completion.
	if err := once.Do(func() error { return nil }); err != nil {
		t.Fatalf("retry after panic returned %v, want nil", err)
	}
}

// A panic must not strand the leader role, or every later caller blocks forever.
func Test_PanicDoesNotLeakLeaderRole(t *testing.T) {
	var once so.SecureOnce
	var wg sync.WaitGroup

	once.Do(func() error { panic("boom") })

	done := make(chan struct{})
	go func() {
		for range 200 {
			wg.Add(1)
			go func() { defer wg.Done(); once.Do(func() error { return nil }) }()
		}
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("callers blocked after a panic: the leader role was leaked")
	}
}

// Followers waiting on a leader that panics must be released with its error,
// not left parked on the channel.
func Test_FollowersReleasedWhenLeaderPanics(t *testing.T) {
	var once so.SecureOnce
	var wg sync.WaitGroup
	var entered atomic.Int32

	started := make(chan struct{})
	release := make(chan struct{})

	wg.Add(1)
	go func() {
		defer wg.Done()
		once.Do(func() error { close(started); <-release; panic("boom") })
	}()
	<-started

	const followers = 100
	got := make([]error, followers)
	for i := range followers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			entered.Add(1)
			got[i] = once.Do(func() error { return nil })
		}()
	}
	for entered.Load() < followers {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	close(release)

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("followers were never released after the leader panicked")
	}
	for i, e := range got {
		if e == nil {
			t.Fatalf("follower %d got nil, want the recovered panic from its leader", i)
		}
	}
}

func Test_PanicInEscapeFunctionIsContained(t *testing.T) {
	var once so.SecureOnce
	var polled atomic.Int32

	once.SetReset(func() bool { polled.Add(1); panic("escape boom") }, 5, time.Millisecond)
	once.Do(func() error { return nil })
	once.Do(func() error { return nil }) // triggers the revalidation cycle
	time.Sleep(100 * time.Millisecond)

	if polled.Load() == 0 {
		t.Fatal("the escape function was never polled")
	}
	// The panic is swallowed, so the once stays closed and stays usable.
	if err := once.Do(func() error { t.Fatal("f ran after an escape panic"); return nil }); err != nil {
		t.Fatalf("Do returned %v after an escape panic, want nil", err)
	}
}

func Test_EscapeFunctionReopens(t *testing.T) {
	var once so.SecureOnce
	var runs atomic.Int32
	var reopen atomic.Bool

	f := func() error { runs.Add(1); return nil }

	once.SetReset(func() bool { return reopen.CompareAndSwap(true, false) }, 20, 5*time.Millisecond)
	once.Do(f)
	once.Do(f)
	if runs.Load() != 1 {
		t.Fatalf("f ran %d times while the once was closed, want 1", runs.Load())
	}

	reopen.Store(true)
	deadline := time.Now().Add(2 * time.Second)
	for runs.Load() < 2 && time.Now().Before(deadline) {
		once.Do(f)
		time.Sleep(5 * time.Millisecond)
	}
	if runs.Load() < 2 {
		t.Fatal("the escape function returned true but the once never reopened")
	}
}

// The escape function must survive a reopen. If it were cleared, self-recovery
// would be a one-shot, which is the opposite of what this type promises.
func Test_ReopenIsRepeatable(t *testing.T) {
	var once so.SecureOnce
	var runs atomic.Int32

	f := func() error { runs.Add(1); return nil }
	once.SetReset(func() bool { return true }, 1, time.Millisecond)

	deadline := time.Now().Add(3 * time.Second)
	for runs.Load() < 4 && time.Now().Before(deadline) {
		once.Do(f)
		time.Sleep(5 * time.Millisecond)
	}
	if runs.Load() < 4 {
		t.Fatalf("f ran only %d times: reopening is not repeatable", runs.Load())
	}
	t.Logf("reopened repeatedly without re-registering the escape function (%d runs)", runs.Load())
}

func Test_StopResetCancelsCycle(t *testing.T) {
	var once so.SecureOnce
	var polled atomic.Int32

	// 50 polls x 20ms = 1s if the cycle is never cut short.
	once.SetReset(func() bool { polled.Add(1); return false }, 50, 20*time.Millisecond)
	once.Do(func() error { return nil })
	once.Do(func() error { return nil }) // starts the cycle

	time.Sleep(60 * time.Millisecond)
	once.StopReset()
	time.Sleep(100 * time.Millisecond)

	stopped := polled.Load()
	time.Sleep(300 * time.Millisecond)
	if after := polled.Load(); after != stopped {
		t.Fatalf("the escape function was polled %d more times after StopReset", after-stopped)
	}
	if stopped >= 50 {
		t.Fatalf("the cycle ran to completion (%d polls): StopReset had no effect", stopped)
	}
	t.Logf("cycle cut short after %d of 50 polls", stopped)
}

// A SecureOnce that never registers a policy is just a Once, and must survive
// the fast path: the revalidation config is nil in that state.
func Test_NoResetConfiguredIsSafe(t *testing.T) {
	var once so.SecureOnce
	var wg sync.WaitGroup
	var runs atomic.Int32

	f := func() error { runs.Add(1); return nil }
	for range 1000 {
		wg.Add(1)
		go func() { defer wg.Done(); once.Do(f) }()
	}
	wg.Wait()

	if runs.Load() != 1 {
		t.Fatalf("f ran %d times with no policy registered, want 1", runs.Load())
	}
}

// The policy can be registered after the once has already closed.
func Test_SetResetAfterDo(t *testing.T) {
	var once so.SecureOnce
	var runs atomic.Int32
	var reopen atomic.Bool

	f := func() error { runs.Add(1); return nil }
	once.Do(f) // closes with no policy at all
	once.Do(f)
	if runs.Load() != 1 {
		t.Fatalf("f ran %d times before any policy existed, want 1", runs.Load())
	}

	reopen.Store(true)
	once.SetReset(func() bool { return reopen.CompareAndSwap(true, false) }, 20, 5*time.Millisecond)

	deadline := time.Now().Add(2 * time.Second)
	for runs.Load() < 2 && time.Now().Before(deadline) {
		once.Do(f)
		time.Sleep(5 * time.Millisecond)
	}
	if runs.Load() < 2 {
		t.Fatal("a policy registered after the once closed never took effect")
	}
}

// The most recent SetReset wins; the replaced escape function stops being polled.
func Test_SetResetIsReconfigurable(t *testing.T) {
	var once so.SecureOnce
	var first, second atomic.Int32

	f := func() error { return nil }
	// One poll per cycle, so a cycle starts and finishes between calls to Do.
	once.SetReset(func() bool { first.Add(1); return false }, 1, time.Millisecond)
	once.Do(f) // closes
	once.Do(f) // runs a cycle under the first policy

	deadline := time.Now().Add(2 * time.Second)
	for first.Load() == 0 && time.Now().Before(deadline) {
		once.Do(f)
		time.Sleep(5 * time.Millisecond)
	}
	if first.Load() == 0 {
		t.Fatal("the first escape function was never polled")
	}

	once.SetReset(func() bool { second.Add(1); return false }, 1, time.Millisecond)
	time.Sleep(50 * time.Millisecond) // let any in-flight cycle drain
	snapshot := first.Load()

	deadline = time.Now().Add(2 * time.Second)
	for second.Load() == 0 && time.Now().Before(deadline) {
		once.Do(f)
		time.Sleep(5 * time.Millisecond)
	}
	if second.Load() == 0 {
		t.Fatal("the replacement policy was ignored: SetReset is not reconfigurable")
	}
	if got := first.Load(); got != snapshot {
		t.Fatalf("the replaced escape function was polled %d more times", got-snapshot)
	}
}
