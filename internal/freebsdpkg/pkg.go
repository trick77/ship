// Package freebsdpkg writes a FreeBSD package (.pkg), as `pkg add` reads it. It exists because the Linux runner has no
// FreeBSD tool to build one. The format is read from freebsd/pkg's source, 1.17 to 2.10; the C functions named below are
// from there. Equal input gives equal bytes.
package freebsdpkg

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"time"
)

// File is one installed file, owned by root:wheel.
type File struct {
	Path    string      // absolute install path, e.g. /usr/local/sbin/x
	Mode    fs.FileMode // permission bits
	Content []byte
}

// Package is the input of Write.
type Package struct {
	Name, Version, Origin, Comment, Desc, Maintainer, WWW string

	Files   []File            // any order
	Scripts map[string]string // pkg's script name (post-install, pre-deinstall, …) -> shell text
	Message string            // shown after installation; "" for none
	ModTime time.Time         // every entry's mtime, whole seconds
}

// manifest has no annotations on purpose: FreeBSD_version among them switches on the OS version check
// (is_valid_os_version).
type manifest struct {
	Name         string              `json:"name"`
	Origin       string              `json:"origin"`
	Version      string              `json:"version"`
	Comment      string              `json:"comment"`
	Maintainer   string              `json:"maintainer"`
	WWW          string              `json:"www"`
	ABI          string              `json:"abi"`
	Arch         string              `json:"arch"`
	Prefix       string              `json:"prefix"`
	FlatSize     int64               `json:"flatsize"`
	LicenseLogic string              `json:"licenselogic"`
	Desc         string              `json:"desc"`
	Categories   []string            `json:"categories"`
	Files        map[string]fileAttr `json:"files,omitempty"`
	Scripts      map[string]string   `json:"scripts,omitempty"`
	Messages     []message           `json:"messages,omitempty"`
}

type fileAttr struct {
	Sum   string `json:"sum"`
	Uname string `json:"uname"`
	Gname string `json:"gname"`
	Perm  string `json:"perm"`
}

type message struct {
	Message string `json:"message"`
	Type    string `json:"type"`
}

// Write writes p as a .pkg to w. Invalid input is refused before the first byte.
func Write(w io.Writer, p Package) error {
	if err := validate(p); err != nil {
		return fmt.Errorf("freebsdpkg: %w", err)
	}
	files := slices.Clone(p.Files)
	slices.SortFunc(files, func(a, b File) int { return strings.Compare(a.Path, b.Path) })

	compact, full, err := manifests(p, files)
	if err != nil {
		return fmt.Errorf("freebsdpkg: %w", err)
	}

	// The gzip header stays empty (no name, no mtime): reproducible bytes.
	zw, err := gzip.NewWriterLevel(w, gzip.BestCompression)
	if err != nil {
		return fmt.Errorf("freebsdpkg: %w", err)
	}
	tw := tar.NewWriter(zw)
	// pkg_open2 stops looking for a manifest at the first name without a leading '+': both come before the files.
	entries := append([]File{
		{Path: "+COMPACT_MANIFEST", Mode: 0o644, Content: compact},
		{Path: "+MANIFEST", Mode: 0o644, Content: full},
	}, files...)
	mtime := time.Unix(p.ModTime.Unix(), 0) // a fraction would need a PAX time record
	for _, f := range entries {
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg,
			Name:     f.Path, // leading '/' kept, as `pkg create` does
			Size:     int64(len(f.Content)),
			Mode:     int64(f.Mode.Perm()),
			Uname:    "root",
			Gname:    "wheel",
			ModTime:  mtime,
			Format:   tar.FormatPAX,
		}); err != nil {
			return fmt.Errorf("freebsdpkg: %s: %w", f.Path, err)
		}
		if _, err := tw.Write(f.Content); err != nil {
			return fmt.Errorf("freebsdpkg: %s: %w", f.Path, err)
		}
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("freebsdpkg: %w", err)
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("freebsdpkg: %w", err)
	}
	return nil
}

func validate(p Package) error {
	// pkg_is_valid refuses a package that misses one of these (and prefix, a constant here).
	for _, f := range []struct{ name, value string }{
		{"name", p.Name},
		{"version", p.Version},
		{"origin", p.Origin},
		{"comment", p.Comment},
		{"desc", p.Desc},
		{"maintainer", p.Maintainer},
		{"www", p.WWW},
	} {
		if f.value == "" {
			return fmt.Errorf("%s is empty", f.name)
		}
	}
	if p.ModTime.IsZero() {
		return errors.New("mod time is zero")
	}
	if len(p.Files) == 0 {
		return errors.New("no files")
	}
	seen := make(map[string]bool, len(p.Files))
	for _, f := range p.Files {
		if !path.IsAbs(f.Path) || path.Clean(f.Path) != f.Path || f.Path == "/" {
			return fmt.Errorf("file path %q is not a clean absolute path", f.Path)
		}
		if seen[f.Path] {
			return fmt.Errorf("file path %q is there twice", f.Path)
		}
		seen[f.Path] = true
	}
	for name := range p.Scripts {
		switch name {
		case "pre-install", "post-install", "pre-deinstall", "post-deinstall":
		default:
			// pkg only logs an unknown script and installs without it.
			return fmt.Errorf("unknown script %q", name)
		}
	}
	return nil
}

// manifests returns +COMPACT_MANIFEST and +MANIFEST; the compact one lacks files and scripts (pkg_emit_object).
func manifests(p Package, files []File) (compact, full []byte, err error) {
	m := manifest{
		Name:       p.Name,
		Origin:     p.Origin,
		Version:    p.Version,
		Comment:    p.Comment,
		Maintainer: p.Maintainer,
		WWW:        p.WWW,
		// is_valid_abi matches these against the system's with fnmatch: '*' is every FreeBSD major version.
		ABI:          "FreeBSD:*:amd64",
		Arch:         "freebsd:*:x86:64",
		Prefix:       "/usr/local",
		LicenseLogic: "single",
		Desc:         urlencode(p.Desc),
		Categories:   []string{"local"},
	}
	for _, f := range files {
		m.FlatSize += int64(len(f.Content))
	}
	if p.Message != "" {
		m.Messages = []message{{Message: p.Message, Type: "install"}}
	}
	if compact, err = encode(m); err != nil {
		return nil, nil, err
	}

	m.Files = make(map[string]fileAttr, len(files))
	for _, f := range files {
		m.Files[urlencode(f.Path)] = fileAttr{
			Sum:   fmt.Sprintf("1$%x", sha256.Sum256(f.Content)), // 1 = pkg's id for sha256, hex
			Uname: "root",
			Gname: "wheel",
			Perm:  fmt.Sprintf("%04o", f.Mode.Perm()),
		}
	}
	m.Scripts = make(map[string]string, len(p.Scripts))
	for name, text := range p.Scripts {
		m.Scripts[name] = urlencode(text)
	}
	if full, err = encode(m); err != nil {
		return nil, nil, err
	}
	return compact, full, nil
}

func encode(m manifest) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // scripts are full of <, > and &
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// urlencode is pkg's own urlencode. pkg runs desc, script texts and file keys through url_decode, so a bare %41 in a
// script would come out as A.
func urlencode(s string) string {
	var b strings.Builder
	for i := range len(s) {
		if c := s[i]; c == '%' || c >= 0x80 {
			fmt.Fprintf(&b, "%%%02x", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}
