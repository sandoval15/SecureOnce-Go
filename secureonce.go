package secureonce

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

type SecureOnce struct {
	_	noCopy

	done atomic.Bool
	checkReset atomic.Bool
	stopReset atomic.Bool
	thereIsLeader atomic.Bool
	m sync.Mutex
	escapeFunc atomic.Pointer[func() bool]

	channels []chan(error)
}

func (o *SecureOnce) Do(f func() error, s *func() bool, snd int, ms int) (err error) {
	if o.done.Load() {
		if s != nil && o.checkReset.CompareAndSwap(false, true) { go o.reset(snd, ms) } 
		return nil 
	}
	o.m.Lock()
	if o.channels == nil {
		o.channels = []chan(error){}
	}
	if !o.thereIsLeader.CompareAndSwap(false, true) {
		c := make(chan error, 1)
		o.channels = append(o.channels, c)
		o.m.Unlock()
		r := <- c
		return r
	}
	o.m.Unlock()
	defer func() {
		if r := recover(); r != nil {
			switch _r := r.(type) {
			case error:
				err = _r
			case string:
				err = fmt.Errorf("panic recovered in principal do function: %v", _r)
			default:
				err = fmt.Errorf("panic recovered in principal do function: %v", _r)
			}
		}
		o.m.Lock()
		for _, c := range o.channels {
			c <- err
		}
		o.channels = []chan(error){}
		o.thereIsLeader.Store(false)
		o.m.Unlock()
	}()
	if !o.done.Load() {
		err = f()
		if err == nil {
			if s != nil { o.escapeFunc.Store(s) }
			o.done.Store(true)
		}
	}
	return err
}

func (o *SecureOnce) reset(snd int, ms int) {
	defer func() {
		o.checkReset.Store(false)
		if r := recover(); r != nil { fmt.Println("panic recovered in escape function: ", r) }
	}()
	if f := o.escapeFunc.Load(); f != nil {
		o.stopReset.CompareAndSwap(true, false)
		for range snd {
			if o.stopReset.CompareAndSwap(true, false) { break }
			if fn := *f; fn() { o.escapeFunc.Store(nil); o.done.Store(false); break }
			time.Sleep(time.Duration(ms) * time.Millisecond)
		}
	}
}

func (o *SecureOnce) StopReset() {
	o.stopReset.Store(true)
}

type noCopy struct {}

func (*noCopy) Lock() {}
func (*noCopy) Unlock() {}