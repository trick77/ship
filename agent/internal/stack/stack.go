// Package stack holds the logic of a managed compose stack: the agent's marker line in compose.yaml, the pinned image
// lines, the compose file an image label carries, and the guard on what a new file may ask for beyond the old one.
package stack

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/trick77/ship/agent/internal/docker"
)

// MaxCompose is the largest compose file a label may unpack to.
const MaxCompose = 1 << 20

// Marker is the agent's line, the last of a managed compose.yaml.
type Marker struct {
	Repo    string // owner/repo, lowercased
	Version string // "" on a line set by hand
	Hash    string // hex sha256, "" on a line set by hand
	Allow   string // a 40-hex commit the owner approved new rights for; "" none
}

var (
	markerStart = regexp.MustCompile(`(?m)^# ship-agent:`)
	markerLine  = regexp.MustCompile(`^# ship-agent: ([A-Za-z0-9._-]+/[A-Za-z0-9._-]+)` +
		`(?: (\d+\.\d+\.\d+) sha256:([0-9a-f]{64}))?(?: allow ([0-9a-f]{40}))?$`)
)

// Parse splits file into the body before the marker line and the marker. ok is false, without an error, when no line
// starts like a marker: the stack is not managed. A marker that is malformed, doubled or not the last line is an
// error, never an unmanaged stack.
func Parse(file []byte) (body []byte, m Marker, ok bool, err error) {
	at := markerStart.FindAllIndex(file, -1)
	switch len(at) {
	case 0:
		return nil, Marker{}, false, nil
	case 1:
	default:
		return nil, Marker{}, false, errors.New("stack: more than one ship-agent line")
	}
	body = file[:at[0][0]]
	line, after, _ := bytes.Cut(file[at[0][0]:], []byte("\n"))
	if len(after) > 0 {
		return nil, Marker{}, false, errors.New("stack: the ship-agent line is not the last one")
	}
	if bytes.HasSuffix(line, []byte("\r")) {
		return nil, Marker{}, false, errors.New("stack: the ship-agent line ends in CRLF")
	}
	f := markerLine.FindSubmatch(line)
	if f == nil {
		return nil, Marker{}, false, errors.New("stack: malformed ship-agent line")
	}
	return body, Marker{
		Repo:    strings.ToLower(string(f[1])),
		Version: string(f[2]),
		Hash:    string(f[3]),
		Allow:   string(f[4]),
	}, true, nil
}

// Hash is the marker's hash: hex sha256 over body, repo (lowercased) and version, separated by 0 bytes.
func Hash(body []byte, repo, version string) string {
	h := sha256.New()
	h.Write(body)
	h.Write([]byte("\x00" + strings.ToLower(repo) + "\x00" + version))
	return hex.EncodeToString(h.Sum(nil))
}

// Intact tells whether body is what the agent wrote. A line set by hand carries no hash and vouches for any body.
func (m Marker) Intact(body []byte) bool {
	if m.Version == "" && m.Hash == "" {
		return true
	}
	return Hash(body, m.Repo, m.Version) == m.Hash
}

// Append returns body with its marker line. It never writes an allow: an approval holds for one deploy.
func Append(body []byte, repo, version string) []byte {
	out := bytes.Clone(body) // appending to body itself could write into the caller's array
	if !bytes.HasSuffix(out, []byte("\n")) {
		out = append(out, '\n')
	}
	return fmt.Appendf(out, "# ship-agent: %s %s sha256:%s\n", strings.ToLower(repo), version, Hash(out, repo, version))
}

// registry holds the repos' own images. A var for the trial build alone (trial.go).
var registry = "ghcr.io"

// Own tells whether the compose image ref is one of repo's own images on ghcr.io (<repo> or <repo>-<suffix>), and its
// name without tag and digest, lowercased. A ref with a variable is never own: nobody knows what it names.
func Own(ref, repo string) (name string, ok bool) {
	if strings.Contains(ref, "$") {
		return "", false
	}
	name = strings.ToLower(docker.Repo(ref))
	own := registry + "/" + strings.ToLower(repo)
	return name, name == own || strings.HasPrefix(name, own+"-")
}

// composeImg matches an image: line, a list item's too (a hook's), or the key inside a flow mapping
// (db: { image: postgres:17 }). Lines, not a parse: the file is edited in place and every other byte stays. Same idea
// as composeImg in ship's conform.
var composeImg = regexp.MustCompile(`(?m)^\s*(?:-[ \t]+)*(?:[^#\n]*[{,]\s*)?image:[ \t]+["']?([^\s"'#,}]+)`)

// Images are the refs of the file's image: lines, in order, duplicates kept.
func Images(b []byte) []string {
	var refs []string
	for _, m := range composeImg.FindAllSubmatch(b, -1) {
		refs = append(refs, string(m[1]))
	}
	return refs
}

// Pin replaces, in image: lines only, each ref that is a key of pins by its value. Every other byte stays.
func Pin(b []byte, pins map[string]string) []byte {
	var out []byte
	last := 0
	for _, m := range composeImg.FindAllSubmatchIndex(b, -1) {
		next, ok := pins[string(b[m[2]:m[3]])]
		if !ok {
			continue
		}
		out = append(out, b[last:m[2]]...)
		out = append(out, next...)
		last = m[3]
	}
	return append(out, b[last:]...)
}

// Decode unpacks the compose file an image label carries: base64 of a gzip stream. It stops at MaxCompose, the label
// comes from a registry and may be a gzip bomb.
func Decode(label string) ([]byte, error) {
	if label == "" {
		return nil, errors.New("image carries no compose file")
	}
	zr, err := gzip.NewReader(base64.NewDecoder(base64.StdEncoding, strings.NewReader(label)))
	if err != nil {
		return nil, fmt.Errorf("compose label: %w", err)
	}
	b, err := io.ReadAll(io.LimitReader(zr, MaxCompose+1))
	if err != nil {
		return nil, fmt.Errorf("compose label: %w", err)
	}
	if len(b) > MaxCompose {
		return nil, fmt.Errorf("compose label: unpacks to more than %d bytes", MaxCompose)
	}
	return b, nil
}

// Unsupported finds what a managed file may not use, one "service app: extends" each, sorted. It parses the YAML,
// anchors and merges resolved: compose's resolved config no longer shows extends and include, so nothing after this
// holds them, and the file they point to can change once the checks are done.
func Unsupported(b []byte) []string {
	d := yaml.NewDecoder(bytes.NewReader(b))
	var doc, more any
	if err := d.Decode(&doc); err != nil {
		return []string{"unreadable YAML: " + strings.Join(strings.Fields(err.Error()), " ")}
	}
	// Compose merges every document of a file.
	if err := d.Decode(&more); !errors.Is(err, io.EOF) {
		return []string{"more than one YAML document"}
	}
	top, ok := mapping(doc)
	if !ok {
		return []string{"not a mapping"}
	}
	var found []string
	if _, ok := top["include"]; ok {
		found = append(found, "include")
	}
	services, ok := mapping(top["services"])
	if !ok {
		return append(found, "no services mapping")
	}
	for name, v := range services {
		service, _ := mapping(v)
		for _, key := range []string{"build", "extends"} {
			if _, ok := service[key]; ok {
				found = append(found, fmt.Sprintf("service %s: %s", name, key))
			}
		}
	}
	slices.Sort(found)
	return found
}

// mapping is v as a map by string. yaml decodes a mapping to map[any]any as soon as one key is no string.
func mapping(v any) (map[string]any, bool) {
	switch t := v.(type) {
	case map[string]any:
		return t, true
	case map[any]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[fmt.Sprint(k)] = e
		}
		return out, true
	}
	return nil, false
}
