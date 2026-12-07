package waittest

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const short = 5 * time.Millisecond

// fakeTB records Fatalf and Cleanup instead of acting on a real test; end cancels its Context like a test's end.
type fakeTB struct {
	testing.TB
	msg      string
	cleanups []func()
	ctx      context.Context
	end      context.CancelFunc
}

func newFake() *fakeTB {
	f := &fakeTB{}
	f.ctx, f.end = context.WithCancel(context.Background())
	return f
}

func (f *fakeTB) Helper() {}

func (f *fakeTB) Fatalf(format string, args ...any) {
	f.msg = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

func (f *fakeTB) Cleanup(fn func()) { f.cleanups = append(f.cleanups, fn) }

func (f *fakeTB) Context() context.Context { return f.ctx }

// runFake runs fn with a fake TB in its own goroutine (Fatalf exits it) and returns the recorded message.
func runFake(t *testing.T, fn func(tb testing.TB)) string {
	t.Helper()
	f := newFake()
	t.Cleanup(f.end)
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(f)
	}()
	<-done
	return f.msg
}

func wantMsg(t *testing.T, msg string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(msg, p) {
			t.Fatalf("message = %q, want it to contain %q", msg, p)
		}
	}
}

func TestForCounter(t *testing.T) {
	n := 0
	For(t, "third call", func() bool {
		n++
		return n >= 3
	})
	if n != 3 {
		t.Fatalf("cond called %d times, want 3", n)
	}
}

func TestForOtherGoroutine(t *testing.T) {
	var ready atomic.Bool
	polled := make(chan struct{})
	go func() {
		<-polled
		ready.Store(true)
	}()
	n := 0
	For(t, "ready", func() bool {
		n++
		if n == 3 {
			close(polled)
		}
		return ready.Load()
	})
	if n < 3 {
		t.Fatalf("cond called %d times, want at least 3", n)
	}
}

func TestForTimeout(t *testing.T) {
	msg := runFake(t, func(tb testing.TB) {
		forGuard(tb, "never true", func() bool { return false }, short)
	})
	wantMsg(t, msg, "never true", "not reached")
}

func TestRecvValue(t *testing.T) {
	ch := make(chan int, 1)
	ch <- 42
	if got := Recv(t, "value", ch); got != 42 {
		t.Fatalf("got %d, want 42", got)
	}
}

func TestRecvClosed(t *testing.T) {
	ch := make(chan string)
	close(ch)
	msg := runFake(t, func(tb testing.TB) {
		Recv(tb, "value channel", ch)
	})
	wantMsg(t, msg, "value channel", "closed")
}

func TestRecvTimeout(t *testing.T) {
	msg := runFake(t, func(tb testing.TB) {
		recvGuard(tb, "silent channel", make(chan int), short)
	})
	wantMsg(t, msg, "silent channel", "not reached")
}

func TestDoneClosed(t *testing.T) {
	ch := make(chan struct{})
	close(ch)
	Done(t, "done", ch)
}

func TestDoneTimeout(t *testing.T) {
	msg := runFake(t, func(tb testing.TB) {
		doneGuard(tb, "open done", make(chan struct{}), short)
	})
	wantMsg(t, msg, "open done", "not reached")
}

func TestContext(t *testing.T) {
	f := newFake()
	ctx := Context(f)
	if _, ok := ctx.Deadline(); !ok {
		t.Fatal("context has no deadline")
	}
	if ctx.Err() != nil {
		t.Fatalf("context done before the test ended: %v", ctx.Err())
	}
	f.end()
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("after test end err = %v, want Canceled", ctx.Err())
	}
	for _, fn := range f.cleanups {
		fn()
	}
}

func TestContextGuardExpires(t *testing.T) {
	f := newFake()
	t.Cleanup(f.end)
	ctx := contextGuard(f, short)
	Done(t, "context deadline", ctx.Done())
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", ctx.Err())
	}
	for _, fn := range f.cleanups {
		fn()
	}
}
