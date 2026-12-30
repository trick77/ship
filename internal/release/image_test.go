package release

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/trick77/ship/internal/gitx"
)

// unpack is what a reader of the compose label does.
func unpack(t *testing.T, payload string) string {
	t.Helper()
	zr, err := gzip.NewReader(base64.NewDecoder(base64.StdEncoding, strings.NewReader(payload)))
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// hugeCompose names o/r's image and stays above composeLabelMax packed: hashes do not compress below half their hex.
func hugeCompose() string {
	var b strings.Builder
	b.WriteString("services:\n  app:\n    image: ghcr.io/o/r:1.4.2\n")
	for i := range 4000 {
		fmt.Fprintf(&b, "# %x\n", sha256.Sum256([]byte{byte(i), byte(i >> 8)}))
	}
	return b.String()
}

func headOf(t *testing.T, work string) string {
	t.Helper()
	head, err := gitx.Head(work)
	if err != nil {
		t.Fatal(err)
	}
	return head
}

func TestComposePayload(t *testing.T) {
	const svc = "services:\n  app:\n    image: "
	for name, tc := range map[string]struct {
		repo, body string
		want       bool
	}{
		"no compose.yaml":         {"o/r", "", false},
		"foreign image":           {"o/r", svc + "postgres:17\n", false},
		"longer repo name":        {"o/r", svc + "ghcr.io/o/repo:1.0.0\n", false},
		"other registry":          {"o/r", svc + "docker.io/o/r:1.0.0\n", false},
		"commented out":           {"o/r", svc + "postgres:17\n    # image: ghcr.io/o/r:1.0.0\n", false},
		"tag":                     {"o/r", svc + "ghcr.io/o/r:1.0.0\n", true},
		"no tag":                  {"o/r", svc + "ghcr.io/o/r\n", true},
		"digest":                  {"o/r", svc + "ghcr.io/o/r:1.0.0@sha256:feed\n", true},
		"variable tag":            {"o/r", svc + "ghcr.io/o/r:${TAG:-latest}\n", true},
		"suffix":                  {"o/r", svc + "\"ghcr.io/o/r-agent:1.0.0\"\n", true},
		"mixed case repo":         {"Owner/Repo", svc + "ghcr.io/owner/repo:1.0.0\n", true},
		"flow mapping":            {"o/r", "services:\n  app: { image: ghcr.io/o/r:1.0.0 }\n", true},
		"blank lines at the ends": {"o/r", "\n\n" + svc + "ghcr.io/o/r:1.0.0\n\n\n", true},
		"no newline at the end":   {"o/r", svc + "ghcr.io/o/r:1.0.0", true},
	} {
		t.Run(name, func(t *testing.T) {
			work := clone(t)
			if tc.body != "" {
				commitFile(t, work, "compose.yaml", tc.body, "compose")
			}
			head := headOf(t, work)
			got, err := composePayload(work, head, tc.repo)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.want {
				if got != "" {
					t.Fatalf("want no payload, got %q", unpack(t, got))
				}
				return
			}
			if s := unpack(t, got); s != tc.body {
				t.Errorf("payload holds %q, want %q", s, tc.body)
			}
			if again, err := composePayload(work, head, tc.repo); err != nil || again != got {
				t.Errorf("second call differs (%v):\n%s\n%s", err, got, again)
			}
		})
	}
}

func TestComposePayload_whenWorkTreeDiffers_thenCommitted(t *testing.T) {
	work := clone(t)
	const body = "services:\n  app:\n    image: ghcr.io/o/r:1.0.0\n"
	commitFile(t, work, "compose.yaml", body, "compose")
	if err := os.WriteFile(filepath.Join(work, "compose.yaml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := composePayload(work, headOf(t, work), "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if s := unpack(t, got); s != body {
		t.Fatalf("payload holds %q, want the committed %q", s, body)
	}
}

func TestComposePayload_whenTooLarge_thenError(t *testing.T) {
	work := clone(t)
	commitFile(t, work, "compose.yaml", hugeCompose(), "compose")
	got, err := composePayload(work, headOf(t, work), "o/r")
	if err == nil || got != "" || !strings.HasPrefix(err.Error(), "compose.yaml is ") ||
		!strings.HasSuffix(err.Error(), " bytes packed, the image label holds at most 98304") {
		t.Fatalf("payload of %d bytes, err = %v", len(got), err)
	}
}

// Git failing is not a repo without compose.yaml: the release must not go out without the label.
func TestComposePayload_whenGitFails_thenError(t *testing.T) {
	if got, err := composePayload(clone(t), strings.Repeat("0", 40), "o/r"); err == nil || got != "" {
		t.Fatalf("payload %q, err = %v", got, err)
	}
}
