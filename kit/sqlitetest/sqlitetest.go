// Package sqlitetest hands every test its own copy of a database file built once per test process. Under -race the
// ncruces/go-sqlite3 driver (SQLite compiled to Go) makes one migrated open cost ~0.4 s; with copies, a package that
// opened ~100 test databases went from 75 s to 11 s.
//
// Only the main file is copied, so the build must leave no journal content behind: rollback DELETE/TRUNCATE and
// default WAL (checkpointed and removed on the last close) work; PERSIST journal or a persistent WAL leave a
// non-empty file and are rejected.
package sqlitetest

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// Template is a database file built once and copied per test. Safe for parallel tests: data is never mutated after
// the build.
type Template struct {
	build func(path string) error
	once  sync.Once
	data  []byte
	err   error
}

// New returns a Template whose build runs at most once per process, on first use.
// build creates the database at path (open, migrate, close every connection). Journal modes: DELETE, TRUNCATE or
// default WAL; PERSIST or a persistent WAL leave a non-empty journal and fail every copy.
func New(build func(path string) error) *Template {
	return &Template{build: build}
}

// Path writes a fresh copy to filepath.Join(tb.TempDir(), "test.db") and returns that path.
func (t *Template) Path(tb testing.TB) string {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "test.db")
	t.CopyTo(tb, path)
	return path
}

// CopyTo writes a fresh copy to path (its directory must exist), for callers that pick the file name. The caller
// must have closed every connection to path: its -wal, -shm and -journal files are removed first.
func (t *Template) CopyTo(tb testing.TB, path string) {
	tb.Helper()
	t.once.Do(t.load)
	// Every caller fails with the build's error, not only the first one to trigger it.
	if t.err != nil {
		tb.Fatalf("sqlitetest: %v", t.err)
	}
	// A stale WAL next to a reused path would be replayed onto the fresh copy.
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			tb.Fatalf("sqlitetest: remove stale %s: %v", suffix, err)
		}
	}
	if err := os.WriteFile(path, t.data, 0o600); err != nil {
		tb.Fatalf("sqlitetest: write copy: %v", err)
	}
}

func (t *Template) load() {
	dir, err := os.MkdirTemp("", "sqlitetest-*")
	if err != nil {
		t.err = fmt.Errorf("temp dir: %w", err)
		return
	}
	defer func() { _ = os.RemoveAll(dir) }()
	// sync.Once counts a panic or runtime.Goexit (t.Fatal in build) as done; without this every later copy would be
	// an empty file.
	t.err = errors.New("build did not complete (panic or t.Fatal inside it)")
	t.data, t.err = build(dir, t.build)
}

func build(dir string, fn func(path string) error) ([]byte, error) {
	path := filepath.Join(dir, "template.db")
	if err := fn(path); err != nil {
		return nil, fmt.Errorf("build: %w", err)
	}
	// Only the main file is copied: content still in a WAL or rollback journal would be lost.
	for _, suffix := range []string{"-wal", "-journal"} {
		info, err := os.Stat(path + suffix)
		if err == nil && info.Size() > 0 {
			return nil, fmt.Errorf("build left a non-empty %s file: close every connection before returning", "template.db"+suffix)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("stat %s: %w", "template.db"+suffix, err)
		}
	}
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("build created no database file: %w", err)
	}
	return data, nil
}
