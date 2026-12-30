package stack

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// MaxFile is the largest compose.yaml read or written.
const MaxFile = 1 << 20

// ErrChanged is returned when the file is no longer the one the caller read.
var ErrChanged = errors.New("stack: file changed")

// ReadFile reads a regular file of at most MaxFile bytes. symlink tells whether path itself is a symlink; it is read
// all the same, an unmanaged stack may use one.
func ReadFile(path string) (b []byte, symlink bool, err error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, false, err
	}
	symlink = fi.Mode()&fs.ModeSymlink != 0
	// O_NONBLOCK: opening a fifo would wait for its writer before readAll can refuse it.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // the stack's compose file, by design
	if err != nil {
		return nil, symlink, err
	}
	defer func() { _ = f.Close() }()
	b, err = readAll(f)
	return b, symlink, err
}

// WriteFile replaces path's content by next if its hex sha256 is still prevSHA256, else ErrChanged. A symlink is an
// error. It writes in place, not temp file + rename: the caller has only this one file mounted, not its directory;
// owner and mode stay as well.
func WriteFile(path, prevSHA256 string, next []byte) error {
	if len(next) > MaxFile {
		return fmt.Errorf("%s: more than %d bytes to write", path, MaxFile)
	}
	//nolint:gosec // the stack's compose file, by design
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }() // overwrite has synced
	old, err := readAll(f)
	if err != nil {
		return err
	}
	if sum := sha256.Sum256(old); hex.EncodeToString(sum[:]) != prevSHA256 {
		return ErrChanged
	}
	return overwrite(f, old, next)
}

// readAll reads f, which must be a regular file of at most MaxFile bytes.
func readAll(f *os.File) ([]byte, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", f.Name())
	}
	b, err := io.ReadAll(io.LimitReader(f, MaxFile+1))
	if err != nil {
		return nil, err
	}
	if len(b) > MaxFile {
		return nil, fmt.Errorf("%s: larger than %d bytes", f.Name(), MaxFile)
	}
	return b, nil
}

type writable interface {
	io.WriterAt
	Truncate(size int64) error
	Sync() error
}

// overwrite puts next in f's place and, when that fails (a full disk), old back.
func overwrite(f writable, old, next []byte) error {
	put := func(b []byte) error {
		if err := f.Truncate(0); err != nil {
			return err
		}
		if _, err := f.WriteAt(b, 0); err != nil {
			return err
		}
		return f.Sync()
	}
	err := put(next)
	if err == nil {
		return nil
	}
	if rerr := put(old); rerr != nil {
		return errors.Join(err, fmt.Errorf("restore the old content: %w", rerr))
	}
	return err
}

// Symlinks returns the paths that have a symlink among their components from root (included) down. Each path must be
// absolute, clean, and root or below it. A component that does not exist ends the walk: docker creates a missing bind
// source.
func Symlinks(root string, paths []string) ([]string, error) {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return nil, fmt.Errorf("root %q: not an absolute clean path", root)
	}
	var found []string
	for _, p := range paths {
		if filepath.Clean(p) != p || p != root && !below(root, p) {
			return nil, fmt.Errorf("path %q: not a clean path in %s", p, root)
		}
		link, err := hasSymlink(root, p)
		if err != nil {
			return nil, err
		}
		if link {
			found = append(found, p)
		}
	}
	return found, nil
}

func hasSymlink(root, path string) (bool, error) {
	steps := []string{""}
	if path != root {
		steps = append(steps, strings.Split(strings.TrimPrefix(path[len(root):], "/"), "/")...)
	}
	at := root
	for _, s := range steps {
		at = filepath.Join(at, s)
		fi, err := os.Lstat(at)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return true, nil
		}
	}
	return false, nil
}

// below tells whether path is strictly below dir, both clean and absolute.
func below(dir, path string) bool {
	return path != dir && strings.HasPrefix(path, strings.TrimSuffix(dir, "/")+"/")
}
