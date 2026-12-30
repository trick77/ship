package stack

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

func sum(b string) string {
	s := sha256.Sum256([]byte(b))
	return hex.EncodeToString(s[:])
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func content(t *testing.T, path string) string {
	t.Helper()
	b, _, err := ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestReadFile(t *testing.T) {
	dir := t.TempDir()
	file, link := filepath.Join(dir, "compose.yaml"), filepath.Join(dir, "link")
	write(t, file, "a: 1\n")
	symlink(t, file, link)
	for path, want := range map[string]bool{file: false, link: true} {
		if b, isLink, err := ReadFile(path); err != nil || string(b) != "a: 1\n" || isLink != want {
			t.Errorf("ReadFile(%s) = %q, %v, %v; want symlink %v", path, b, isLink, err, want)
		}
	}
}

func TestReadFile_refuses(t *testing.T) {
	dir := t.TempDir()
	big, fifo := filepath.Join(dir, "big"), filepath.Join(dir, "fifo")
	write(t, big, string(make([]byte, MaxFile+1)))
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{big, fifo, dir, filepath.Join(dir, "missing")} {
		if _, _, err := ReadFile(path); err == nil {
			t.Errorf("ReadFile(%s): no error", path)
		}
	}
	write(t, big, string(make([]byte, MaxFile)))
	if _, _, err := ReadFile(big); err != nil {
		t.Errorf("a file of exactly MaxFile: %v", err)
	}
}

func TestWriteFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compose.yaml")
	write(t, path, "a longer old content\n")
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(path, sum("a longer old content\n"), []byte("new\n")); err != nil {
		t.Fatal(err)
	}
	if got := content(t, path); got != "new\n" {
		t.Errorf("content = %q", got)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	b, a := before.Sys().(*syscall.Stat_t), after.Sys().(*syscall.Stat_t)
	if !os.SameFile(before, after) || after.Mode() != before.Mode() || a.Uid != b.Uid || a.Gid != b.Gid {
		t.Errorf("inode, mode or owner changed: %v → %v", before.Mode(), after.Mode())
	}
}

func TestWriteFile_refuses(t *testing.T) {
	dir := t.TempDir()
	file, link := filepath.Join(dir, "compose.yaml"), filepath.Join(dir, "link")
	write(t, file, "old\n")
	symlink(t, file, link)
	if err := WriteFile(file, sum("other\n"), []byte("new\n")); !errors.Is(err, ErrChanged) {
		t.Errorf("changed file: %v, want ErrChanged", err)
	}
	if err := WriteFile(link, sum("old\n"), []byte("new\n")); !errors.Is(err, syscall.ELOOP) {
		t.Errorf("symlink: %v, want ELOOP", err)
	}
	if err := WriteFile(file, sum("old\n"), make([]byte, MaxFile+1)); err == nil {
		t.Error("too much to write: no error")
	}
	if err := WriteFile(dir, sum(""), []byte("new\n")); err == nil {
		t.Error("directory: no error")
	}
	if got := content(t, file); got != "old\n" {
		t.Errorf("content = %q, want it untouched", got)
	}
}

// fullDisk fails its first writes after half of the bytes.
type fullDisk struct {
	*os.File
	failures int
}

var errFull = errors.New("disk full")

func (f *fullDisk) WriteAt(b []byte, off int64) (int, error) {
	if f.failures == 0 {
		return f.File.WriteAt(b, off)
	}
	f.failures--
	n, err := f.File.WriteAt(b[:len(b)/2], off)
	return n, errors.Join(errFull, err)
}

func TestOverwrite_restores(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compose.yaml")
	write(t, path, "old\n")
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := overwrite(&fullDisk{f, 1}, []byte("old\n"), []byte("a new content\n")); !errors.Is(err, errFull) {
		t.Errorf("err = %v, want the write error", err)
	}
	if got := content(t, path); got != "old\n" {
		t.Errorf("content = %q, want the old one back", got)
	}
	err = overwrite(&fullDisk{f, 2}, []byte("old\n"), []byte("a new content\n"))
	joined, ok := err.(interface{ Unwrap() []error }) //nolint:errorlint // the join itself is asserted
	if !ok || len(joined.Unwrap()) != 2 {
		t.Errorf("err = %v, want write and restore error", err)
	}
}

func TestSymlinks(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "data", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	in := func(p string) string { return filepath.Join(root, p) }
	symlink(t, "/etc", in("data/link"))
	symlink(t, "/nowhere", in("dangling"))
	paths := []string{
		root, in("data/sub"), in("data/link/x/y"), in("data/link"), in("dangling"), in("missing/a/b"), in("data/sub/new"),
	}
	want := []string{in("data/link/x/y"), in("data/link"), in("dangling")}
	if got, err := Symlinks(root, paths); err != nil || !slices.Equal(got, want) {
		t.Errorf("Symlinks = %q, %v; want %q", got, err, want)
	}
}

func TestSymlinks_root(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	symlink(t, dir, root)
	path := filepath.Join(root, "data")
	if got, err := Symlinks(root, []string{path}); err != nil || !slices.Equal(got, []string{path}) {
		t.Errorf("Symlinks = %q, %v; want the path, its root is a symlink", got, err)
	}
}

func TestSymlinks_errors(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "file"), "")
	for _, p := range []string{
		"/etc", root + "x", filepath.Dir(root), root + "/../x", root + "/a/", "data", "", filepath.Join(root, "file", "x"),
	} {
		if _, err := Symlinks(root, []string{p}); err == nil {
			t.Errorf("Symlinks(%q): no error", p)
		}
	}
	if _, err := Symlinks("data", nil); err == nil {
		t.Error("relative root: no error")
	}
}
