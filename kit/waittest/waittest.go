// Package waittest waits in tests for an event to happen. The deadline only guards against a hang: it is generous on
// purpose, so a test never goes red because a loaded machine (-race, parallel packages) was slow. Wait on the event
// itself, never sleep and then assert.
package waittest

import (
	"context"
	"testing"
	"time"
)

// HangGuard is how long a wait lasts before the test fails as hung.
const HangGuard = 30 * time.Second

const (
	pollStart = time.Millisecond
	pollMax   = 50 * time.Millisecond
)

// For polls cond until it reports true; it fails the test after HangGuard.
// Polling starts at 1 ms and backs off (doubling) to at most 50 ms, so a slow
// condition does not steal the CPU from the code it waits on.
// what names the awaited state in the failure message.
// It must be called from the test goroutine (it calls Fatalf).
func For(t testing.TB, what string, cond func() bool) {
	t.Helper()
	forGuard(t, what, cond, HangGuard)
}

func forGuard(t testing.TB, what string, cond func() bool, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	step := pollStart
	for !cond() {
		if !time.Now().Before(deadline) {
			t.Fatalf("waittest: %s: not reached within %s", what, d)
		}
		time.Sleep(step)
		step = min(step*2, pollMax)
	}
}

// Recv receives one value from ch; it fails the test after HangGuard, or at once
// when ch is closed (a closed channel has no value to give). Use Done to wait for
// a done channel.
// It must be called from the test goroutine (it calls Fatalf).
func Recv[T any](t testing.TB, what string, ch <-chan T) T {
	t.Helper()
	return recvGuard(t, what, ch, HangGuard)
}

func recvGuard[T any](t testing.TB, what string, ch <-chan T, d time.Duration) T {
	t.Helper()
	var v T
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case got, ok := <-ch:
		if !ok {
			t.Fatalf("waittest: %s: channel closed", what)
		}
		v = got
	case <-timer.C:
		t.Fatalf("waittest: %s: not reached within %s", what, d)
	}
	return v
}

// Done waits until ch is closed or receives; it fails the test after HangGuard.
// It must be called from the test goroutine (it calls Fatalf).
func Done[T any](t testing.TB, what string, ch <-chan T) {
	t.Helper()
	doneGuard(t, what, ch, HangGuard)
}

func doneGuard[T any](t testing.TB, what string, ch <-chan T, d time.Duration) {
	t.Helper()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		t.Fatalf("waittest: %s: not reached within %s", what, d)
	}
}

// Context returns a context cancelled after HangGuard or when the test ends,
// before its Cleanup functions run, for calls that need a deadline (replaces
// short context.WithTimeout in tests).
func Context(t testing.TB) context.Context {
	t.Helper()
	return contextGuard(t, HangGuard)
}

func contextGuard(t testing.TB, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	t.Cleanup(cancel)
	return ctx
}
