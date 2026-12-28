package release

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestShipped(t *testing.T) {
	for p, want := range map[string]bool{
		"README.md": false, "docs/x.md": false, "LICENSE": false, "a_test.go": false, "internal/x/x_test.go": false,
		"testdata/ui/package.json": false, "internal/x/testdata/a": false,
		"main.go": true, "go.mod": true, ".github/workflows/check.yaml": true, ".golangci.yaml": true,
		"testdata.go": true,
	} {
		if Shipped(p) != want {
			t.Errorf("Shipped(%q) = %v", p, !want)
		}
	}
}

// autoClone is clone with ship's v-tags: v1.0.0 on origin/master, then commit adds msg on top (with file changed
// to body), pushed.
func autoClone(t *testing.T, file, msg string) string {
	t.Helper()
	work := clone(t)
	mustGit(t, work, "tag", "v1.0.0")
	commitFile(t, work, file, "package main\n", msg)
	mustGit(t, work, "push", "-q", "--no-verify", "origin", "master", "v1.0.0")
	return work
}

func commitFile(t *testing.T, work, p, body, msg string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(work, p)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, p), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, work, "add", p)
	mustGit(t, work, "commit", "-q", "-m", msg)
}

// A doc the build takes in changes what consumers get; one that code or a test merely names does not.
func TestRunAuto_whenDocIsBuildInput_thenReleased(t *testing.T) {
	const embed = "package main\n\nimport _ \"embed\"\n\n//go:embed help/a.md\nvar help string\n"
	for _, tc := range []struct {
		name, yaml, doc, reader, body string
		released                      bool
	}{
		{"embedded", "", "help/a.md", "help.go", embed, true},
		{"embedded by its dir", "", "help/a.md", "help.go", strings.Replace(embed, "help/a.md", "all:help", 1), true},
		{"embedded by a test", "", "help/a.md", "help_test.go", embed, false},
		{"beside the embed", "", "help/b.md", "help.go", embed, false},
		{"named in a comment", "", "README.md", "doc.go", "// See README.md.\npackage main\n", false},
		{"in ui.dir", "ui: {}\n", "ui/src/help.md", "doc.go", "package main\n", true},
		{"outside ui.dir", "ui: {}\n", "docs/help.md", "doc.go", "package main\n", false},
		// Everything lies in a UI at the root, its README too.
		{"ui.dir is the root", "ui:\n  dir: .\n", "README.md", "doc.go", "package main\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := shipTagged(t, "lib: add")
			commitFile(t, work, "help/a.md", "one\n", "help: add")
			commitFile(t, work, tc.reader, tc.body, "help: read")
			mustGit(t, work, "tag", "v1.2.0")
			commitFile(t, work, tc.doc, "two\n", "help: reword")
			mustGit(t, work, "push", "-q", "--no-verify", "origin", "master", "v1.2.0")
			out, err := runDir(t, work, "", Auto, tc.yaml)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(out, "1.2.0 -> 1.2.1 (auto: patch)"); got != tc.released ||
				got == strings.Contains(out, "SKIPPED: only docs") {
				t.Errorf("released %v, want %v\n%s", got, tc.released, out)
			}
		})
	}
}

// What an asset names is packed: it ships whatever its name says, from a nested module's dir too.
func TestRunAuto_whenAssetNamesFile_thenReleased(t *testing.T) {
	const mods = "go:\n  modules: [lib, lib/sub]\n"
	for _, tc := range []struct{ name, yaml, old, file string }{
		{"message is a doc", "", "pkg/message", "packaging/pkg-message.md"},
		{"script in testdata", "", "pkg/post-install.sh", "testdata/post-install.sh"},
		{"src is LICENSE", "", "pkg/guard.conf", "LICENSE"},
		{"src in a nested module", mods, "pkg/guard.conf", "lib/guard.conf"},
		{"src in a module below another", mods, "pkg/guard.conf", "lib/sub/guard.conf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := assetClone(t, map[string]string{tc.file: "one\n", "lib/go.mod": "module ex/lib\n\ngo 1.24\n",
				"lib/sub/go.mod": "module ex/lib/sub\n\ngo 1.24\n"})
			tagPush(t, work, "v1.0.0")
			commitFile(t, work, tc.file, "two\n", "guard: reword")
			mustGit(t, work, "push", "-q", "--no-verify", "origin", "master")
			out, err := runDir(t, work, "", Auto, tc.yaml, strings.Replace(assetYAML, tc.old, tc.file, 1))
			if err != nil || !strings.Contains(out, "1.0.0 -> 1.0.1 (auto: patch)") || !strings.Contains(out, "**guard**\n- reword") {
				t.Errorf("named: %v\n%s", err, out)
			}
			if out, err = runDir(t, work, "", Auto, tc.yaml, assetYAML); err != nil || !strings.Contains(out, "SKIPPED: only docs") {
				t.Errorf("not named: %v\n%s", err, out)
			}
		})
	}
}

func TestScope_whenAssetInModule_thenOnlyThatModuleKept(t *testing.T) {
	c := mustParse(t, "go:\n  modules: [kit, kit/auth, lib]\n"+strings.Replace(assetYAML, "pkg/rc", "kit/rc", 1))
	if got, want := Scope(c, ""), []string{".", ":(exclude)kit/auth", ":(exclude)lib"}; !slices.Equal(got, want) {
		t.Errorf("root: %q, want %q", got, want)
	}
	// The module's own release has no assets.
	if got, want := Scope(c, "kit"), []string{"kit", ":(exclude)kit/auth"}; !slices.Equal(got, want) {
		t.Errorf("kit: %q, want %q", got, want)
	}
}

func TestRunAuto_whenBehindOrigin_thenSkipped(t *testing.T) {
	work := autoClone(t, "lib.go", "lib: add")
	mustGit(t, work, "reset", "-q", "--hard", "HEAD~1")
	out, err := runDir(t, work, "", Auto)
	if err != nil || !strings.Contains(out, "SKIPPED: HEAD") {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestRunAuto_whenNoPreviousTag_thenRefused(t *testing.T) {
	if _, err := runDir(t, clone(t), "", Auto); err == nil || !strings.Contains(err.Error(), "needs a previous tag") {
		t.Fatalf("got %v", err)
	}
}

// shipTagged is autoClone's lib.go tagged v1.1.0 and pushed, for a change on top.
func shipTagged(t *testing.T, msg string) string {
	t.Helper()
	work := autoClone(t, "lib.go", msg)
	tagPush(t, work, "v1.1.0")
	return work
}

// A second dispatch for a released commit is green, auto alone; a tag without its finished release stays the error.
func TestRun_whenHeadTagged_thenAutoSkipsOnlyPublished(t *testing.T) {
	const images = "images:\n  - {}\n"
	for _, tc := range []struct {
		name, bump, yaml, gh string
		skipped              bool
	}{
		{"published", Auto, "", "echo false", true},
		{"draft", Auto, "", "echo true", false},
		{"no release or lookup failed", Auto, "", "echo 'release not found' >&2; exit 1", false},
		// The moving tags come after the release: it does not prove an image release complete.
		{"images", Auto, images, "echo false", false},
		{"patch", "patch", "", "echo false", false},
		{"minor", "minor", "", "echo false", false},
		{"major", "major", "", "echo false", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := shipTagged(t, "lib: add")
			log := fakeTools(t, "")
			script := "#!/bin/sh\necho gh \"$@\" >> " + log + "\n" + tc.gh + "\n"
			if err := os.WriteFile(filepath.Join(filepath.Dir(log), "gh"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			c := mustParse(t, "tag_prefix: v\n"+tc.yaml)
			out, err := capture(t, func() error { return Run(work, c, Options{Bump: tc.bump}) })
			if tc.skipped {
				if err != nil || !strings.Contains(out, "SKIPPED: HEAD") || !strings.Contains(out, "already released as v1.1.0") {
					t.Errorf("%v\n%s", err, out)
				}
			} else if err == nil || !strings.Contains(err.Error(), "already tagged v1.1.0") {
				t.Errorf("%v\n%s", err, out)
			}
			calls, _ := os.ReadFile(log)
			want := ""
			if tc.bump == Auto && tc.yaml == "" {
				want = "gh release view v1.1.0 --repo o/r --json isDraft --jq .isDraft\n"
			}
			if string(calls) != want {
				t.Errorf("calls %q, want %q", calls, want)
			}
		})
	}
}

// A run killed after its tag leaves one without a release: auto must not count on from it, a bump by hand may. A
// failed lookup is no answer: auto stops on it as well.
func TestRun_whenLastTagUnpublished_thenAutoStops(t *testing.T) {
	for _, tc := range []struct{ name, gh, auto, hand string }{
		{"published", "echo false", "", ""},
		{"no release", "echo 'release not found' >&2; exit 1", "tag v1.0.0 has no published GitHub release",
			"warning: the last tag v1.0.0 has no published GitHub release"},
		{"draft", "echo true", "tag v1.0.0 has no published GitHub release",
			"warning: the last tag v1.0.0 has no published GitHub release"},
		{"lookup failed", "echo 'HTTP 502' >&2; exit 1", "cannot tell whether v1.0.0 was released: gh release view v1.0.0: exit status 1: HTTP 502",
			"warning: cannot tell whether v1.0.0 was released"},
		{"no answer", "true", "cannot tell whether v1.0.0 was released", "warning: cannot tell whether v1.0.0 was released"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := autoClone(t, "lib.go", "lib: add")
			fakeGH(t, tc.gh)
			out, err := runDir(t, work, "", Auto)
			if tc.auto == "" {
				if err != nil || !strings.Contains(out, "1.0.0 -> 1.0.1") {
					t.Errorf("auto: %v\n%s", err, out)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.auto) || strings.Contains(out, "gh api") {
				t.Errorf("auto: %v, want %q and nothing tagged\n%s", err, tc.auto, out)
			}
			out, err = runDir(t, work, "", "patch")
			if err != nil || !strings.Contains(out, "released v1.0.1") || !strings.Contains(out, tc.hand) ||
				(tc.hand == "") != !strings.Contains(out, "warning:") {
				t.Errorf("by hand: %v, want %q\n%s", err, tc.hand, out)
			}
		})
	}
}

func TestRunAuto_whenShippedFileMovedIntoTestdata_thenReleased(t *testing.T) {
	work := shipTagged(t, "lib: add")
	if err := os.Mkdir(filepath.Join(work, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, work, "mv", "lib.go", "testdata/lib.go")
	mustGit(t, work, "commit", "-q", "-m", "lib: move to testdata")
	mustGit(t, work, "push", "-q", "--no-verify", "origin", "master")
	out, err := runDir(t, work, "", Auto)
	if err != nil || !strings.Contains(out, "1.1.0 -> 1.1.1 (auto: patch)") {
		t.Fatalf("a rename hid the removed shipped file: %v\n%s", err, out)
	}
}

func TestRunAuto_whenAheadOfOrigin_thenRefused(t *testing.T) {
	work := shipTagged(t, "lib: add")
	mustGit(t, work, "commit", "-q", "--allow-empty", "-m", "lib: local only")
	if out, err := runDir(t, work, "", Auto); err == nil || !strings.Contains(err.Error(), "is not origin/master") {
		t.Fatalf("ahead skipped as behind: %v\n%s", err, out)
	}
}

func TestRun_whenBumpByHand_thenReleaseNotesKept(t *testing.T) {
	// A typo stops auto; the fallback by hand still carries the note.
	work := autoClone(t, "lib.go", "lib: drop Old\n\nRelease: minr\nRelease-note: Old is gone.")
	if _, err := runDir(t, work, "", Auto); err == nil || !strings.Contains(err.Error(), "nothing tagged; release by hand: the repo's Release workflow") {
		t.Fatalf("auto passed a typo: %v", err)
	}
	out, err := runDir(t, work, "", "minor")
	if err != nil || !strings.Contains(out, "(minor)") || !strings.Contains(out, "--notes Old is gone.\n\n**lib**") {
		t.Fatalf("%v\n%s", err, out)
	}
}
