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
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

const script = "#!/bin/sh\n[ 1 -lt 2 ] && echo '100% für <&> %41' >&2\n"

func sample() Package {
	return Package{
		Name:       "demo",
		Version:    "1.2.3",
		Origin:     "local/demo",
		Comment:    "Demo & more",
		Desc:       "Demo: 100% für alle",
		Maintainer: "demo@example.com",
		WWW:        "https://example.com/demo",
		Files: []File{
			{Path: "/usr/local/sbin/demo", Mode: 0o755, Content: []byte("binary")},
			{Path: "/usr/local/etc/rc.d/demo", Mode: 0o555, Content: []byte("#!/bin/sh\n")},
			{Path: "/usr/local/etc/demo 100% ü.conf", Mode: 0o600, Content: nil},
		},
		Scripts: map[string]string{"post-install": script, "pre-deinstall": "service demo stop\n"},
		Message: "Run 100% <now>",
		ModTime: time.Date(2026, 1, 2, 3, 4, 5, 678, time.UTC),
	}
}

type entry struct {
	hdr     *tar.Header
	content []byte
}

func write(t *testing.T, p Package) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := Write(&b, p); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func read(t *testing.T, b []byte) []entry {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if zr.Name != "" || !zr.ModTime.IsZero() {
		t.Errorf("gzip header: name %q, mtime %v, want none", zr.Name, zr.ModTime)
	}
	var out []entry
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		c, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, entry{h, c})
	}
}

// parse decodes both manifests, keyed by entry name.
func parse(t *testing.T, entries []entry) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, e := range entries[:2] {
		var m map[string]any
		if err := json.Unmarshal(e.content, &m); err != nil {
			t.Fatalf("%s: %v", e.hdr.Name, err)
		}
		out[e.hdr.Name] = m
	}
	return out
}

func decode(t *testing.T, s string) string {
	t.Helper()
	d, err := url.PathUnescape(s)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestWrite_whenRead_thenManifestsFirstAndFilesSorted(t *testing.T) {
	p := sample()
	entries := read(t, write(t, p))

	var names []string
	for _, e := range entries {
		names = append(names, e.hdr.Name)
		if e.hdr.Typeflag != tar.TypeReg || e.hdr.Uname != "root" || e.hdr.Gname != "wheel" || e.hdr.Uid != 0 || e.hdr.Gid != 0 {
			t.Errorf("%s: header %+v, want a regular file of root:wheel", e.hdr.Name, e.hdr)
		}
		if want := p.ModTime.Truncate(time.Second); !e.hdr.ModTime.Equal(want) {
			t.Errorf("%s: mtime %v, want %v", e.hdr.Name, e.hdr.ModTime, want)
		}
		if _, ok := e.hdr.PAXRecords["mtime"]; ok {
			t.Errorf("%s: has a PAX mtime record", e.hdr.Name)
		}
	}
	want := []string{
		"+COMPACT_MANIFEST", "+MANIFEST",
		"/usr/local/etc/demo 100% ü.conf", "/usr/local/etc/rc.d/demo", "/usr/local/sbin/demo",
	}
	if !slices.Equal(names, want) {
		t.Fatalf("entries %q, want %q", names, want)
	}
	for _, e := range entries[:2] {
		if e.hdr.Mode != 0o644 {
			t.Errorf("%s: mode %o, want 644", e.hdr.Name, e.hdr.Mode)
		}
	}
	for _, f := range p.Files {
		e := entries[slices.Index(names, f.Path)]
		if e.hdr.Mode != int64(f.Mode) || !bytes.Equal(e.content, f.Content) {
			t.Errorf("%s: mode %o content %q, want %o %q", f.Path, e.hdr.Mode, e.content, f.Mode, f.Content)
		}
	}
}

func TestWrite_whenRead_thenBothManifestsComplete(t *testing.T) {
	p := sample()
	ms := parse(t, read(t, write(t, p)))
	for name, m := range ms {
		for k, want := range map[string]any{
			"name": p.Name, "version": p.Version, "origin": p.Origin, "comment": p.Comment,
			"maintainer": p.Maintainer, "www": p.WWW, "prefix": "/usr/local",
			"desc": "Demo: 100%25 f%c3%bcr alle",
			"abi":  "FreeBSD:*:amd64", "arch": "freebsd:*:x86:64",
			"licenselogic": "single", "flatsize": float64(len("binary") + len("#!/bin/sh\n")),
		} {
			if m[k] != want {
				t.Errorf("%s: %s = %v, want %v", name, k, m[k], want)
			}
		}
		if got := fmt.Sprint(m["categories"]); got != "[local]" {
			t.Errorf("%s: categories %s", name, got)
		}
		if _, ok := m["annotations"]; ok {
			t.Errorf("%s: has annotations", name)
		}
		msgs, _ := m["messages"].([]any)
		if len(msgs) != 1 {
			t.Fatalf("%s: messages %v, want one", name, m["messages"])
		}
		if msg, _ := msgs[0].(map[string]any); msg["message"] != p.Message || msg["type"] != "install" {
			t.Errorf("%s: message %v", name, msg)
		}
		for _, k := range []string{"files", "scripts"} {
			if _, ok := m[k]; ok != (name == "+MANIFEST") {
				t.Errorf("%s: has %s = %v", name, k, ok)
			}
		}
	}
}

func TestWrite_whenRead_thenFileAttrsMatchArchive(t *testing.T) {
	entries := read(t, write(t, sample()))
	files, _ := parse(t, entries)["+MANIFEST"]["files"].(map[string]any)
	if len(files) != len(entries)-2 {
		t.Fatalf("%d files in the manifest, %d in the archive", len(files), len(entries)-2)
	}
	byPath := map[string]any{}
	for k, v := range files {
		byPath[decode(t, k)] = v
	}
	perms := map[string]int64{
		"/usr/local/sbin/demo": 0o755, "/usr/local/etc/rc.d/demo": 0o555, "/usr/local/etc/demo 100% ü.conf": 0o600,
	}
	for _, e := range entries[2:] {
		// A plain string: pkg before 2.4 loses the sum of the object form.
		if want := fmt.Sprintf("1$%x", sha256.Sum256(e.content)); byPath[e.hdr.Name] != want {
			t.Errorf("%s: sum %v, want the string %s", e.hdr.Name, byPath[e.hdr.Name], want)
		}
		if e.hdr.Mode != perms[e.hdr.Name] || e.hdr.Uname != "root" || e.hdr.Gname != "wheel" {
			t.Errorf("%s: mode %o of %s:%s", e.hdr.Name, e.hdr.Mode, e.hdr.Uname, e.hdr.Gname)
		}
	}
	if _, ok := files["/usr/local/etc/demo 100%25 %c3%bc.conf"]; !ok {
		t.Errorf("file keys not url-encoded: %v", files)
	}
}

func TestWrite_whenScriptHasPercentAndUmlaut_thenRoundTrips(t *testing.T) {
	entries := read(t, write(t, sample()))
	scripts, _ := parse(t, entries)["+MANIFEST"]["scripts"].(map[string]any)
	got, _ := scripts["post-install"].(string)
	if !strings.Contains(got, "<&>") {
		t.Errorf("script %q lost <&>", got)
	}
	if d := decode(t, got); d != script {
		t.Errorf("script decodes to %q, want %q", d, script)
	}
	for _, want := range []string{"100%25", "f%c3%bcr", "<&>", "%2541"} {
		if !bytes.Contains(entries[1].content, []byte(want)) {
			t.Errorf("raw manifest lacks %q", want)
		}
	}
}

func TestWrite_whenInputEqual_thenBytesEqual(t *testing.T) {
	first := write(t, sample())
	if !bytes.Equal(first, write(t, sample())) {
		t.Error("two writes of equal input differ")
	}
	p := sample()
	slices.Reverse(p.Files)
	before := p.Files[0].Path
	if !bytes.Equal(first, write(t, p)) {
		t.Error("file order changes the bytes")
	}
	if p.Files[0].Path != before {
		t.Error("Write reordered the caller's files")
	}
}

func TestWrite_whenNoMessageOrScripts_thenKeysAbsent(t *testing.T) {
	p := sample()
	p.Message, p.Scripts = "", nil
	for name, m := range parse(t, read(t, write(t, p))) {
		for _, k := range []string{"messages", "scripts"} {
			if _, ok := m[k]; ok {
				t.Errorf("%s: has %s", name, k)
			}
		}
	}
}

func TestWrite_whenInputInvalid_thenErrorAndNothingWritten(t *testing.T) {
	for _, tc := range []struct {
		name string
		mod  func(*Package)
		want string
	}{
		{"name", func(p *Package) { p.Name = "" }, "name is empty"},
		{"version", func(p *Package) { p.Version = "" }, "version is empty"},
		{"origin", func(p *Package) { p.Origin = "" }, "origin is empty"},
		{"comment", func(p *Package) { p.Comment = "" }, "comment is empty"},
		{"desc", func(p *Package) { p.Desc = "" }, "desc is empty"},
		{"maintainer", func(p *Package) { p.Maintainer = "" }, "maintainer is empty"},
		{"www", func(p *Package) { p.WWW = "" }, "www is empty"},
		{"no files", func(p *Package) { p.Files = nil }, "no files"},
		{"relative path", func(p *Package) { p.Files[0].Path = "usr/local/x" }, "clean absolute"},
		{"unclean path", func(p *Package) { p.Files[0].Path = "/usr/local/../x" }, "clean absolute"},
		{"root path", func(p *Package) { p.Files[0].Path = "/" }, "clean absolute"},
		{"path twice", func(p *Package) { p.Files[0].Path = p.Files[1].Path }, "twice"},
		{"unknown script", func(p *Package) { p.Scripts["postinstall"] = "x" }, "unknown script"},
		{"zero mod time", func(p *Package) { p.ModTime = time.Time{} }, "mod time"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := sample()
			tc.mod(&p)
			var b bytes.Buffer
			if err := Write(&b, p); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want %q", err, tc.want)
			}
			if b.Len() != 0 {
				t.Errorf("%d bytes written", b.Len())
			}
		})
	}
}
