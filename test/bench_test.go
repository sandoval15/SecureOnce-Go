package test

import (
	"sync"
	"testing"

	so "github.com/sandoval15/SecureOnce-Go"
)

func BenchmarkSecureOnce_FastPath(b *testing.B) {
	var once so.SecureOnce
	s := func() bool { return false }
	once.Do(func() error { return nil }, &s, 10, 100)

	b.ResetTimer()
	for b.Loop() {
		once.Do(func() error { return nil }, &s, 10, 100)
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