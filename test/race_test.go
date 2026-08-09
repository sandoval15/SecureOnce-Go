package test

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	so "github.com/sandoval15/SecureOnce-Go"
)

func Test_ConcurrentOnceAndRetry(t *testing.T) {
	var once so.SecureOnce
	var wg sync.WaitGroup
	var num int

	for i:=0; i<=10000; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := once.Do(func() error {
				num += 1
				if num < 10 {
					return fmt.Errorf("error")
				}
				return nil
			}, nil, 10, 100)
			if err != nil { return }
		}()
	}

	wg.Wait()
	if num > 10 {
		fmt.Printf("There should be a maximum of 10 attempts: %d", num)
	} else {
		fmt.Printf("It ran successfully only once after a maximum of 10 retries: %d", num)
	}
}

func Test_ConcurrentLeader(t *testing.T) {
	var once so.SecureOnce
	var wg sync.WaitGroup
	var pass atomic.Bool

	var nErr atomic.Int32
	var round atomic.Int32

	var f = func() error {
		n := round.Add(1)
		start := time.Now()
		time.Sleep(2 * time.Second)
		fmt.Printf("round #%d start t=%v, pass=%v\n", n, start, pass.Load())
		if !pass.Load() {
			return fmt.Errorf("error")
		}
		return nil
	}

	pass.Store(false)

	go func() {
		time.Sleep(3 * time.Second)
		pass.Store(true)
		}()
	
	for i:=0; i<=10000; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := once.Do(f, nil, 10, 100); err != nil { nErr.Add(1) }
		}()
	}
	wg.Wait()
	if pass.Load() {
		fmt.Println("The Do was unable to solve the concurrent in time")
		return
	}
	fmt.Println("The Gorutinas, despite the margin of error, were resolved in time. Error tally: ", nErr.Load())
	time.Sleep(1 * time.Second)
	if err := once.Do(f, nil, 10, 100); err != nil {
		fmt.Println("The value could not be obtained without an error after quickly resolving the calls that had errors")
	} else {
		fmt.Println("The correct value was restored after the errors in the calls were quickly resolved")
	}
}

func Test_ConcurrentRestore(t *testing.T) {
	var once so.SecureOnce
	var wg sync.WaitGroup
	var pass atomic.Bool

	var tr atomic.Bool
	var t1 atomic.Int32
	var t2 atomic.Int32

	f := func() bool { return pass.CompareAndSwap(true, false) }

	pass.Store(false)
	tr.Store(true)

	go func() {
		time.Sleep(9 * time.Millisecond)
		pass.Store(true)
		tr.Store(false)
	}()

	for i:=0; i<=50000; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := once.Do(func() error {
				if tr.Load() {
					fmt.Println("First task completed")
				} else {
					fmt.Println("New task completed after a restart")
				}
				return nil
			}, &f, 10, 100)
			if err == nil { if tr.Load() { t1.Add(1) } else { t2.Add(1) } }
		}()
	}

	wg.Wait()
	if t1.Load() != 0 && t2.Load() != 0 {
		fmt.Println("The Do was able to reopen while the gorutinas were still running")
		fmt.Println("t1: ", t1.Load())
		fmt.Println("t2: ", t2.Load())
	} else {
		fmt.Println("The Do could not be reopened")
	}
}