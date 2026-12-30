package stack

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"slices"
	"strings"
	"testing"
)

const testBody = "services:\n  app:\n    image: ghcr.io/trick77/loom:1.2.3\n"

var (
	hex64 = strings.Repeat("ab", 32)
	hex40 = strings.Repeat("cd", 20)
)

func TestParse(t *testing.T) {
	for _, tt := range []struct {
		name, line string
		want       Marker
	}{
		{"by hand", "# ship-agent: Trick77/Loom\n", Marker{Repo: "trick77/loom"}},
		{"no newline at the end", "# ship-agent: trick77/loom", Marker{Repo: "trick77/loom"}},
		{"by hand with allow", "# ship-agent: a/b allow " + hex40 + "\n", Marker{Repo: "a/b", Allow: hex40}},
		{"written", "# ship-agent: a/b 1.2.3 sha256:" + hex64 + "\n", Marker{Repo: "a/b", Version: "1.2.3", Hash: hex64}},
		{
			"written with allow", "# ship-agent: a/b 1.2.3 sha256:" + hex64 + " allow " + hex40 + "\n",
			Marker{Repo: "a/b", Version: "1.2.3", Hash: hex64, Allow: hex40},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body, m, ok, err := Parse([]byte(testBody + tt.line))
			if err != nil || !ok || m != tt.want || string(body) != testBody {
				t.Errorf("Parse = %q, %+v, %v, %v; want marker %+v", body, m, ok, err, tt.want)
			}
		})
	}
}

func TestParse_unmanaged(t *testing.T) {
	for _, file := range []string{"", testBody, testBody + "  # ship-agent: a/b\n", testBody + "# ship-agent\n"} {
		if _, _, ok, err := Parse([]byte(file)); ok || err != nil {
			t.Errorf("Parse(%q) = ok %v, %v; want unmanaged", file, ok, err)
		}
	}
}

func TestParse_errors(t *testing.T) {
	for name, tail := range map[string]string{
		"two lines":            "# ship-agent: a/b\n# ship-agent: a/b\n",
		"text after":           "# ship-agent: a/b\nx: 1\n",
		"blank line after":     "# ship-agent: a/b\n\n",
		"CRLF":                 "# ship-agent: a/b\r\n",
		"empty":                "# ship-agent:\n",
		"no space":             "# ship-agent:a/b\n",
		"two spaces":           "# ship-agent:  a/b\n",
		"trailing space":       "# ship-agent: a/b \n",
		"no owner":             "# ship-agent: b\n",
		"foreign characters":   "# ship-agent: a/b?c\n",
		"version without hash": "# ship-agent: a/b 1.2.3\n",
		"hash without version": "# ship-agent: a/b sha256:" + hex64 + "\n",
		"leading v":            "# ship-agent: a/b v1.2.3 sha256:" + hex64 + "\n",
		"short hash":           "# ship-agent: a/b 1.2.3 sha256:abcd\n",
		"short allow":          "# ship-agent: a/b allow abcd\n",
		"allow before version": "# ship-agent: a/b allow " + hex40 + " 1.2.3 sha256:" + hex64 + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, ok, err := Parse([]byte(testBody + tail)); ok || err == nil {
				t.Errorf("Parse = ok %v, %v; want an error", ok, err)
			}
		})
	}
}

func TestAppend(t *testing.T) {
	for _, body := range []string{testBody, strings.TrimSuffix(testBody, "\n"), "", "a: 1\r\n"} {
		out := Append([]byte(body), "Trick77/Loom", "1.2.3")
		got, m, ok, err := Parse(out)
		if err != nil || !ok {
			t.Fatalf("Parse(%q) = %v, %v", out, ok, err)
		}
		if want := strings.TrimSuffix(body, "\n") + "\n"; string(got) != want {
			t.Errorf("body = %q, want %q", got, want)
		}
		if m.Repo != "trick77/loom" || m.Version != "1.2.3" || m.Allow != "" || !m.Intact(got) {
			t.Errorf("marker %+v, intact %v", m, m.Intact(got))
		}
	}
}

func TestAppend_leavesTheCallersArray(t *testing.T) {
	file := []byte(testBody + "# ship-agent: a/b\n")
	before := string(file)
	body, _, _, err := Parse(file)
	if err != nil {
		t.Fatal(err)
	}
	Append(body, "a/b", "1.2.3")
	if string(file) != before {
		t.Errorf("file is now %q", file)
	}
}

func TestIntact(t *testing.T) {
	body, m, _, err := Parse(Append([]byte(testBody), "a/b", "1.2.3"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Intact(append(bytes.Clone(body), ' ')) {
		t.Error("intact after a body edit")
	}
	edited := m
	edited.Repo = "a/c"
	if edited.Intact(body) {
		t.Error("intact after a repo edit")
	}
	edited = m
	edited.Version = "1.2.4"
	if edited.Intact(body) {
		t.Error("intact after a version edit")
	}
	if !(Marker{Repo: "a/b"}).Intact(body) {
		t.Error("a hand-set line is not intact")
	}
}

func TestOwn(t *testing.T) {
	for _, tt := range []struct {
		ref, name string
		ok        bool
	}{
		{"ghcr.io/trick77/loom", "ghcr.io/trick77/loom", true},
		{"ghcr.io/trick77/loom:1.2.3", "ghcr.io/trick77/loom", true},
		{"ghcr.io/trick77/loom-sidecars:latest", "ghcr.io/trick77/loom-sidecars", true},
		{"ghcr.io/trick77/loom:1.2.3@sha256:" + hex64, "ghcr.io/trick77/loom", true},
		{"ghcr.io/trick77/loom@sha256:" + hex64, "ghcr.io/trick77/loom", true},
		{"GHCR.io/Trick77/Loom:1", "ghcr.io/trick77/loom", true},
		{"ghcr.io/trick77/loomx", "ghcr.io/trick77/loomx", false},
		{"ghcr.io/trick77/loom/x", "ghcr.io/trick77/loom/x", false},
		{"trick77/loom", "trick77/loom", false},
		{"postgres:17", "postgres", false},
		{"${X}", "", false},
		{"ghcr.io/trick77/loom:${X}", "", false},
	} {
		if name, ok := Own(tt.ref, "Trick77/loom"); name != tt.name || ok != tt.ok {
			t.Errorf("Own(%q) = %q, %v; want %q, %v", tt.ref, name, ok, tt.name, tt.ok)
		}
	}
}

const imagesFile = `# image: x/comment:1
services:
  a:
    image: x/y:1   # image: x/y:1
  b:
    image: "x/y:10"
  c: { restart: always, image: 'x/y:1' }
  d: {image: x/y:1}
  # image: x/y:1
  e:
    image:   ${IMG}
    command: x/y:1
  f:
    image: x/y:1@sha256:00
  h:
    pre_start:
      - image: x/y:1
      - command: x
        image: x/y:1
      - {image: x/y:1}
      # - image: x/y:1
  g:
    image: x/y:1`

func TestImages(t *testing.T) {
	want := []string{"x/y:1", "x/y:10", "x/y:1", "x/y:1", "${IMG", "x/y:1@sha256:00", "x/y:1", "x/y:1", "x/y:1", "x/y:1"}
	if got := Images([]byte(imagesFile)); !slices.Equal(got, want) {
		t.Errorf("Images = %q, want %q", got, want)
	}
	if got := Images([]byte("a:\n  image:\n  command: x\n")); got != nil {
		t.Errorf("Images of an empty image: = %q", got)
	}
}

func TestPin(t *testing.T) {
	want := `# image: x/comment:1
services:
  a:
    image: x/y:2@sha256:ff   # image: x/y:1
  b:
    image: "x/y:10"
  c: { restart: always, image: 'x/y:2@sha256:ff' }
  d: {image: x/y:2@sha256:ff}
  # image: x/y:1
  e:
    image:   ${IMG}
    command: x/y:1
  f:
    image: x/y:1@sha256:00
  h:
    pre_start:
      - image: x/y:2@sha256:ff
      - command: x
        image: x/y:2@sha256:ff
      - {image: x/y:2@sha256:ff}
      # - image: x/y:1
  g:
    image: x/y:2@sha256:ff`
	if got := string(Pin([]byte(imagesFile), map[string]string{"x/y:1": "x/y:2@sha256:ff"})); got != want {
		t.Errorf("Pin =\n%s\nwant\n%s", got, want)
	}
	if got := string(Pin([]byte(imagesFile), nil)); got != imagesFile {
		t.Errorf("Pin without pins changed the file:\n%s", got)
	}
}

func encode(t *testing.T, b []byte) string {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestDecode(t *testing.T) {
	for _, want := range [][]byte{[]byte(testBody), bytes.Repeat([]byte("x"), MaxCompose)} {
		if got, err := Decode(encode(t, want)); err != nil || !bytes.Equal(got, want) {
			t.Errorf("Decode = %d bytes, %v; want %d", len(got), err, len(want))
		}
	}
	whole := encode(t, []byte(testBody))
	for name, tt := range map[string]struct{ label, want string }{
		"empty":      {"", "image carries no compose file"},
		"not base64": {"!!!", "compose label: "},
		"not gzip":   {base64.StdEncoding.EncodeToString([]byte(testBody)), "compose label: "},
		"cut off":    {whole[:len(whole)-8], "compose label: "},
		"one over":   {encode(t, make([]byte, MaxCompose+1)), "unpacks to more than"},
		"bomb":       {encode(t, make([]byte, 2<<20)), "unpacks to more than"},
	} {
		if _, err := Decode(tt.label); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tt.want)
		}
	}
}

func TestUnsupported(t *testing.T) {
	for _, tt := range []struct {
		name, file string
		want       []string
	}{
		{"plain", `include: [other.yaml]
x-common:
  build: not a service
services:
  a:
    extends:
      service: b
    environment:
      build: "7"
    # build: .
  b:
    build: .
  c: { image: x, build: . }
  build:
    image: x # build: x
`, []string{"include", "service a: extends", "service b: build", "service c: build"}},
		{"none", testBody, nil},
		{"merged from an anchor", "x-b: &b {extends: {file: data/x.yaml, service: s}}\nservices:\n  a: {<<: *b}\n",
			[]string{"service a: extends"}},
		{"merged from a list", "x-b: &b {build: .}\nx-c: &c {image: x}\nservices:\n  a:\n    <<: [*c, *b]\n", []string{"service a: build"}},
		{"alias of a service", "x-b: &b {build: .}\nservices: {a: *b}\n", []string{"service a: build"}},
		{"flow-style root", "{services: {a: {image: x}}, include: [data/x.yaml]}", []string{"include"}},
		{"merged into the root", "x-i: &i {include: [data/x.yaml]}\n<<: *i\nservices: {}\n", []string{"include"}},
		{"escaped key", "services: {a: {\"\\x65xtends\": {service: b}}}\n", []string{"service a: extends"}},
		{"beside a key that is no string", "services: {1: {build: ., 2: x}}\n", []string{"service 1: build"}},
		{"empty include", "include:\nservices: {}\n", []string{"include"}},
		{"second document", testBody + "---\ninclude: [data/x.yaml]\n", []string{"more than one YAML document"}},
		{"list", "- a\n", []string{"not a mapping"}},
		{"empty", "", []string{"unreadable YAML: EOF"}},
		{"no services", "x-a: 1\n", []string{"no services mapping"}},
		{"services a list", "services: [a]\n", []string{"no services mapping"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := Unsupported([]byte(tt.file)); !slices.Equal(got, tt.want) {
				t.Errorf("Unsupported = %q, want %q", got, tt.want)
			}
		})
	}
	for _, file := range []string{"services: {a: [}", "services:\n\ta: x\n", "services: {}\nservices: {}\n", "a: *nope\n"} {
		if got := Unsupported([]byte(file)); len(got) != 1 || !strings.HasPrefix(got[0], "unreadable YAML: yaml: ") ||
			strings.Contains(got[0], "\n") {
			t.Errorf("Unsupported(%q) = %q", file, got)
		}
	}
}
