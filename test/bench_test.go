package test

import (
	"sync"
	"testing"
	"time"

	so "github.com/sandoval15/SecureOnce-Go"
)

func BenchmarkSecureOnce_FastPath(b *testing.B) {
	var once so.SecureOnce
	once.SetReset(func() bool { return false }, 10, 100*time.Millisecond)
	once.Do(func() error { return nil })

	f := func() error { return nil }
	b.ResetTimer()
	for b.Loop() {
		once.Do(f)
	}
}

// Fast path with no escape function registered: neither this nor sync.Once has
// any revalidation to trigger, so it isolates the cost of the rest of the path.
func BenchmarkSecureOnce_FastPathNoReset(b *testing.B) {
	var once so.SecureOnce
	once.Do(func() error { return nil })

	f := func() error { return nil }
	b.ResetTimer()
	for b.Loop() {
		once.Do(f)
	}
}

func BenchmarkSyncOnce_FastPath(b *testing.B) {
	var once sync.Once
	once.Do(func() {})

	b.ResetTimer()
	for b.Loop() {
		once.Do(func() {})
	}
}

func BenchmarkSecureOnce_FastPathParallel(b *testing.B) {
	var once so.SecureOnce
	once.SetReset(func() bool { return false }, 10, 100*time.Millisecond)
	once.Do(func() error { return nil })

	f := func() error { return nil }
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			once.Do(f)
		}
	})
}

func BenchmarkSyncOnce_FastPathParallel(b *testing.B) {
	var once sync.Once
	once.Do(func() {})

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			once.Do(func() {})
		}
	})
}
