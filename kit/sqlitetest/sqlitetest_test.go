package sqlitetest

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeTB records Fatalf and stops its goroutine, as testing.T does.
type fakeTB struct {
	testing.TB
	fatal string
}

func (f *fakeTB) Helper() {}

func (f *fakeTB) Fatalf(format string, args ...any) {
	f.fatal = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// run calls fn with a fakeTB in its own goroutine and returns the Fatalf message, "" if none.
func run(t *testing.T, fn func(tb testing.TB)) string {
	t.Helper()
	f := &fakeTB{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(f)
	}()
	<-done
	return f.fatal
}

func writeFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o600)
}

func TestBuildRunsOnce(t *testing.T) {
	var calls atomic.Int32
	tmpl := New(func(path string) error {
		calls.Add(1)
		return writeFile(path, "db")
	})
	for range 5 {
		got, err := os.ReadFile(tmpl.Path(t))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "db" {
			t.Fatalf("copy = %q, want %q", got, "db")
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("build ran %d times, want 1", n)
	}
}

func TestBuildRunsOnceParallel(t *testing.T) {
	var calls atomic.Int32
	tmpl := New(func(path string) error {
		calls.Add(1)
		return writeFile(path, "db")
	})
	t.Run("group", func(t *testing.T) {
		for i := range 8 {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				t.Parallel()
				if got, err := os.ReadFile(tmpl.Path(t)); err != nil || string(got) != "db" {
					t.Errorf("copy = %q, %v", got, err)
				}
			})
		}
	})
	if n := calls.Load(); n != 1 {
		t.Fatalf("build ran %d times, want 1", n)
	}
}

func TestCopiesIndependent(t *testing.T) {
	tmpl := New(func(path string) error { return writeFile(path, "original") })
	first := tmpl.Path(t)
	if err := writeFile(first, "changed"); err != nil {
		t.Fatal(err)
	}
	second := tmpl.Path(t)
	if first == second {
		t.Fatalf("both copies at %s", first)
	}
	got, err := os.ReadFile(second)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "original" {
		t.Fatalf("second copy = %q, want %q", got, "original")
	}
}

func TestCopyTo(t *testing.T) {
	tmpl := New(func(path string) error { return writeFile(path, "db") })
	path := filepath.Join(t.TempDir(), "custom.sqlite")
	tmpl.CopyTo(t, path)
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte("db")) {
		t.Fatalf("copy = %q, want %q", got, "db")
	}
}

func TestCopyToMissingDir(t *testing.T) {
	tmpl := New(func(path string) error { return writeFile(path, "db") })
	path := filepath.Join(t.TempDir(), "missing", "x.db")
	msg := run(t, func(tb testing.TB) { tmpl.CopyTo(tb, path) })
	if !strings.Contains(msg, "write copy") {
		t.Fatalf("Fatalf = %q, want a write error", msg)
	}
}

func TestBuildErrorFailsEveryCall(t *testing.T) {
	var calls atomic.Int32
	tmpl := New(func(string) error {
		calls.Add(1)
		return errors.New("migration 3 failed")
	})
	for i := range 3 {
		msg := run(t, func(tb testing.TB) { tmpl.Path(tb) })
		if !strings.Contains(msg, "migration 3 failed") {
			t.Fatalf("call %d: Fatalf = %q, want the build error", i, msg)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("build ran %d times, want 1", n)
	}
}

func TestBuildGoexitFailsLaterCalls(t *testing.T) {
	tmpl := New(func(path string) error {
		if err := writeFile(path, "db"); err != nil {
			return err
		}
		runtime.Goexit() // what t.Fatal inside build does
		return nil
	})
	// First use dies inside build; its goroutine never reaches CopyTo's own checks.
	if msg := run(t, func(tb testing.TB) { tmpl.Path(tb) }); msg != "" {
		t.Fatalf("first call: Fatalf = %q, want none", msg)
	}
	path := filepath.Join(t.TempDir(), "x.db")
	for i := range 2 {
		msg := run(t, func(tb testing.TB) { tmpl.CopyTo(tb, path) })
		if !strings.Contains(msg, "build did not complete") {
			t.Fatalf("call %d: Fatalf = %q, want the incomplete-build error", i, msg)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("copy written after incomplete build: %v", err)
	}
}

func TestCopyToRemovesStaleJournals(t *testing.T) {
	tmpl := New(func(path string) error { return writeFile(path, "db") })
	path := filepath.Join(t.TempDir(), "reused.db")
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := writeFile(path+suffix, "stale pages"); err != nil {
			t.Fatal(err)
		}
	}
	tmpl.CopyTo(t, path)
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Stat(path + suffix); !os.IsNotExist(err) {
			t.Fatalf("stale %s still there: %v", suffix, err)
		}
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "db" {
		t.Fatalf("copy = %q, %v", got, err)
	}
}

func TestLeftoverJournal(t *testing.T) {
	for _, suffix := range []string{"-wal", "-journal"} {
		t.Run(suffix, func(t *testing.T) {
			tmpl := New(func(path string) error {
				if err := writeFile(path, "db"); err != nil {
					return err
				}
				return writeFile(path+suffix, "pages")
			})
			msg := run(t, func(tb testing.TB) { tmpl.Path(tb) })
			if !strings.Contains(msg, "template.db"+suffix) || !strings.Contains(msg, "close every connection") {
				t.Fatalf("Fatalf = %q, want a leftover %s error", msg, suffix)
			}
		})
	}
}

func TestEmptyWALFine(t *testing.T) {
	tmpl := New(func(path string) error {
		if err := writeFile(path, "db"); err != nil {
			return err
		}
		return writeFile(path+"-wal", "")
	})
	msg := run(t, func(tb testing.TB) { tmpl.Path(tb) })
	if msg != "" {
		t.Fatalf("Fatalf = %q, want none", msg)
	}
}

func TestMissingFile(t *testing.T) {
	tmpl := New(func(string) error { return nil })
	msg := run(t, func(tb testing.TB) { tmpl.Path(tb) })
	if !strings.Contains(msg, "no database file") {
		t.Fatalf("Fatalf = %q, want a missing-file error", msg)
	}
}

func TestBuildDirRemoved(t *testing.T) {
	var dir string
	tmpl := New(func(path string) error {
		dir = filepath.Dir(path)
		return writeFile(path, "db")
	})
	tmpl.Path(t)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("build dir %s still exists: %v", dir, err)
	}
}
