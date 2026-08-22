// Package secureonce provides SecureOnce, a variant of sync.Once for work that
// must run exactly once while a condition holds, but that should be able to run
// again once that condition stops holding.
//
// It differs from sync.Once in three ways:
//
//   - Retry on error: if the function returns a non-nil error, the once stays
//     open and the next call retries it.
//   - Single-flight: concurrent callers coalesce; only one ("the leader")
//     executes the function, and the rest receive its exact result.
//   - Asynchronous revalidation: after the once closes, a call takes the fast
//     path but may spawn one background goroutine that polls an escape function.
//     If that function reports the condition no longer holds, the once reopens
//     and a later call runs the function again.
//
// The zero value is ready to use. A SecureOnce must not be copied after first use.
package secureonce

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// round is one single-flight generation: the channel a leader closes when it
// finishes, and the result every follower of that same generation reads.
//
// Each generation gets its own round, so a follower descheduled between the
// receive and the read of err cannot observe a later leader's result.
type round struct {
	wait chan struct{}
	err  error
}

// SecureOnce runs a function exactly once while a condition holds. See the
// package documentation for the full model. The zero value is ready to use;
// do not copy a SecureOnce after first use.
type SecureOnce struct {
	_ noCopy

	done          atomic.Bool
	checkReset    atomic.Bool
	stopReset     atomic.Bool
	thereIsLeader atomic.Bool

	m sync.Mutex

	escapeFunc atomic.Pointer[func() bool]
	poll       atomic.Int32
	interval   atomic.Int64 // nanoseconds

	// round is only ever written by a leader under m, and only read by a
	// follower under m. Guaranteed non-nil whenever thereIsLeader is true.
	round *round
}

// Do runs f if the once is open, and reports what f reported.
//
// While the once is open, concurrent callers coalesce: exactly one becomes the
// leader and runs f, and every other caller blocks until the leader finishes
// and then returns the leader's result without running f itself.
//
// If f returns nil the once closes and later calls return nil without running
// f again. If f returns an error, or panics, the once stays open and the next
// call retries. A panic inside f is recovered and converted into the returned
// error (kept as-is if the panic value already was an error).
//
// Once closed, Do takes the fast path: an atomic read and a nil return. On that
// same path, if an escape function is registered (see SetReset) and no
// revalidation is already in flight, Do starts exactly one background goroutine
// to poll it. Do never waits for that goroutine.
func (o *SecureOnce) Do(f func() error) (err error) {
	if o.done.Load() {
		// The plain Load in front of the CAS is not redundant: it keeps the
		// common case a shared read instead of an exclusive write, so callers
		// on different cores do not ping-pong this cache line on every call.
		// Losing the race here only skips one revalidation trigger, and the
		// next call starts the cycle anyway.
		if o.escapeFunc.Load() != nil && !o.checkReset.Load() && o.checkReset.CompareAndSwap(false, true) {
			go o.reset()
		}
		return nil
	}

	o.m.Lock()
	if !o.thereIsLeader.CompareAndSwap(false, true) {
		// Follower: take this generation's round and wait for its leader.
		r := o.round
		o.m.Unlock()
		<-r.wait
		return r.err
	}
	// Leader: open a fresh generation for the followers that arrive from now on.
	cur := &round{wait: make(chan struct{})}
	o.round = cur
	o.m.Unlock()

	defer func() {
		if r := recover(); r != nil {
			switch _r := r.(type) {
			case error:
				err = _r
			default:
				err = fmt.Errorf("panic recovered in principal do function: %v", _r)
			}
		}
		o.m.Lock()
		// Publish the result before closing: the close happens-before every
		// follower's receive, so the write to cur.err is visible to all of them.
		cur.err = err
		close(cur.wait)
		o.thereIsLeader.Store(false)
		o.m.Unlock()
	}()

	// Re-check under the leader role: a caller can read done as false at the
	// top of Do and only reach the mutex after a previous leader has already
	// closed the once. Without this, f would run again after completion.
	if !o.done.Load() {
		if err = f(); err == nil {
			o.done.Store(true)
		}
	}
	return err
}

// SetReset registers the escape function used to revalidate the once after it
// closes, along with how many times one revalidation cycle polls it (poll) and
// how long it sleeps between polls (interval).
//
// The escape function reports whether the condition that justified closing no
// longer holds: returning true reopens the once immediately and ends the cycle
// early. It stays registered across reopens, so revalidation keeps happening
// for the lifetime of the SecureOnce without being re-registered.
//
// It runs in a background goroutine, so it must be cheap and side-effect free:
// a comparison, a flag read, an expiration check. Heavy or blocking work there
// delays the reopen and desynchronizes the once from the state it represents.
//
// SetReset is a no-op once the SecureOnce has closed; register the escape
// function before the first successful Do.
func (o *SecureOnce) SetReset(s func() bool, poll int32, interval time.Duration) {
	if o.done.Load() {
		return
	}
	o.escapeFunc.Store(&s)
	o.poll.Store(poll)
	o.interval.Store(int64(interval))
}

// reset runs one revalidation cycle in its own goroutine. At most one cycle is
// in flight at a time, enforced by the checkReset CAS in Do.
func (o *SecureOnce) reset() {
	defer func() {
		o.checkReset.Store(false)
		if r := recover(); r != nil {
			fmt.Println("panic recovered in escape function: ", r)
		}
	}()
	f := o.escapeFunc.Load()
	if f == nil {
		return
	}
	fn := *f
	d := time.Duration(o.interval.Load())
	for range o.poll.Load() {
		if o.stopReset.CompareAndSwap(true, false) {
			return
		}
		if fn() {
			o.done.Store(false)
			return
		}
		time.Sleep(d)
	}
}

// StopReset cancels the current revalidation cycle before it exhausts its polls,
// for when the caller already knows the outcome and does not want to wait out
// the remaining interval.
//
// The request is sticky: if no cycle is in flight, it is consumed by the first
// poll of the next one.
func (o *SecureOnce) StopReset() {
	o.stopReset.Store(true)
}

type noCopy struct{}

func (*noCopy) Lock()   {}
func (*noCopy) Unlock() {}
