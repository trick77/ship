package release

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/trick77/ship/internal/config"
	"github.com/trick77/ship/internal/gitx"
)

// kitClone is clone with the root tagged v1.0.0 and two nested modules on top, kit/ and kit/auth/ (module ex/kit,
// ex/kit/auth), pushed untagged. commit writes, commits and pushes files.
func kitClone(t *testing.T) (work string, commit func(msg string, files ...string)) {
	t.Helper()
	work = clone(t)
	t.Setenv("GITHUB_REPOSITORY", "o/r")
	git := func(args ...string) {
		t.Helper()
		if _, err := gitx.Git(work, args...); err != nil {
			t.Fatal(err)
		}
	}
	commit = func(msg string, files ...string) {
		t.Helper()
		for _, f := range files {
			// An existing file gets a comment line more, a new one its package or module line.
			body := "package " + filepath.Base(filepath.Dir(f)) + "\n"
			if b, err := os.ReadFile(filepath.Join(work, f)); err == nil {
				body = string(b) + "// " + strings.SplitN(msg, "\n", 2)[0] + "\n"
			} else if filepath.Base(f) == "go.mod" {
				body = "module ex/" + filepath.Dir(f) + "\n\ngo 1.24\n"
			}
			if err := os.MkdirAll(filepath.Dir(filepath.Join(work, f)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(work, f), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			git("add", f)
		}
		git("commit", "-q", "--allow-empty", "-m", msg)
		git("push", "-q", "--no-verify", "origin", "master")
	}
	git("tag", "v1.0.0")
	git("push", "-q", "--no-verify", "origin", "v1.0.0")
	commit("kit: add", "kit/go.mod", "kit/kit.go", "kit/auth/go.mod", "kit/auth/auth.go")
	return work, commit
}

func tagPush(t *testing.T, work, tag string) {
	t.Helper()
	for _, args := range [][]string{{"tag", tag}, {"push", "-q", "--no-verify", "origin", tag}} {
		if _, err := gitx.Git(work, args...); err != nil {
			t.Fatal(err)
		}
	}
}

func runDir(t *testing.T, work, dir, bump string, yaml ...string) (string, error) {
	t.Helper()
	c, err := config.Parse([]byte("tag_prefix: v\n" + strings.Join(yaml, "")))
	if err != nil {
		t.Fatal(err)
	}
	return capture(t, func() error { return Run(work, c, Options{Bump: bump, DryRun: true, Dir: dir}) })
}

func TestRunDir_whenNoTagYet_thenAutoCutsV010(t *testing.T) {
	work, _ := kitClone(t)
	// images: are the repo's: a nested module never builds them, nor needs a GitHub-hosted runner.
	t.Setenv("RUNNER_ENVIRONMENT", "")
	out, err := runDir(t, work, "kit/", Auto, "images:\n  - {}\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"0.0.0 -> 0.1.0 (auto: minor)", "ref=refs/tags/kit/v0.1.0",
		"gh release create kit/v0.1.0 --repo o/r --title kit/v0.1.0 --notes Release 0.1.0 --latest=false",
		"+ go build -o " + os.DevNull + " ./...", "released kit/v0.1.0"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "docker") {
		t.Errorf("images built for a nested module:\n%s", out)
	}
	// By hand, the same first tag.
	if out, err := runDir(t, work, "kit/auth", "minor"); err != nil || !strings.Contains(out, "ref=refs/tags/kit/auth/v0.1.0") {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestRunDir_whenOnlyNestedChanged_thenScoped(t *testing.T) {
	work, commit := kitClone(t)
	tagPush(t, work, "v1.0.1")
	tagPush(t, work, "kit/v0.1.0")
	tagPush(t, work, "kit/auth/v0.1.0")
	commit("auth: fix\n\nRelease: minor\nRelease-note: auth changed.", "kit/auth/auth.go")
	commit("root: fix", "main.go")
	// kit ignores kit/auth/, the root ignores both; kit/auth sees its own commit and Release lines only.
	mods := "go:\n  modules: [kit, kit/auth]\n"
	if out, err := runDir(t, work, "kit", Auto, mods); err != nil || !strings.Contains(out, "SKIPPED: only docs") {
		t.Fatalf("kit: %v\n%s", err, out)
	}
	out, err := runDir(t, work, "kit/auth", Auto, mods)
	if err != nil || !strings.Contains(out, "0.1.0 -> 0.2.0 (auto: minor)") ||
		!strings.Contains(out, "--notes auth changed.\n\n**auth**\n- fix --latest=false") {
		t.Fatalf("kit/auth: %v\n%s", err, out)
	}
	out, err = runDir(t, work, "", Auto, mods)
	if err != nil || !strings.Contains(out, "1.0.1 -> 1.0.2 (auto: patch)") || !strings.Contains(out, "--notes **root**\n- fix\n") ||
		strings.Contains(out, "latest=false") {
		t.Fatalf("root: %v\n%s", err, out)
	}
}

func TestRunDir_whenAutoNoteMissing_thenHintNamesDir(t *testing.T) {
	work, commit := kitClone(t)
	tagPush(t, work, "kit/v0.1.0")
	if _, err := runDir(t, work, "kit", "patch"); err == nil ||
		!strings.Contains(err.Error(), "gh release create kit/v0.1.0 --latest=false)") {
		t.Fatalf("already tagged: %v", err)
	}
	commit("kit: drop Old\n\nRelease: minor", "kit/kit.go")
	if _, err := runDir(t, work, "kit", Auto); err == nil || !strings.Contains(err.Error(), "ship release minor|major -dir kit") {
		t.Fatalf("%v", err)
	}
}

// The module's own last tag is asked about, and its recovery keeps the repo's Latest badge.
func TestRunDir_whenLastTagUnpublished_thenAutoStops(t *testing.T) {
	work, commit := kitClone(t)
	tagPush(t, work, "kit/v0.1.0")
	commit("kit: fix", "kit/kit.go")
	fakeGH(t, `case "$3" in kit/*) echo 'release not found' >&2; exit 1 ;; esac; echo false`)
	if out, err := runDir(t, work, "kit", Auto); err == nil || strings.Contains(out, "gh api") ||
		!strings.Contains(err.Error(), "the last tag kit/v0.1.0 has no published") ||
		!strings.Contains(err.Error(), "gh release create kit/v0.1.0 --latest=false)") ||
		strings.Contains(err.Error(), "DELETE") { // a Go module's version, once fetched, is never cut again
		t.Fatalf("%v\n%s", err, out)
	}
	// With an image the number can be given back.
	if _, err := runDir(t, work, "kit", Auto, kitImageYAML); err == nil ||
		!strings.Contains(err.Error(), "gh api -X DELETE repos/<owner>/<repo>/git/refs/tags/kit/v0.1.0") {
		t.Fatalf("with an image: %v", err)
	}
	if out, err := runDir(t, work, "", Auto); err != nil || !strings.Contains(out, "1.0.0 -> 1.0.1") {
		t.Fatalf("root: %v\n%s", err, out)
	}
}

// The excludes are go.modules, wherever go.dir is: a module beside backend/ is cut from the root's release too.
func TestScope_whenModules_thenExcluded(t *testing.T) {
	c, err := config.Parse([]byte("go:\n  dir: backend\n  modules: [lib, backend/kit, backend/kit/auth]\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		dir  string
		want []string
	}{
		{"", []string{".", ":(exclude)lib", ":(exclude)backend/kit", ":(exclude)backend/kit/auth"}},
		{"backend/kit", []string{"backend/kit", ":(exclude)backend/kit/auth"}},
		{"backend/kit/auth", []string{"backend/kit/auth"}},
		{"lib", []string{"lib"}},
	} {
		if got := Scope(c, tc.dir); !slices.Equal(got, tc.want) {
			t.Errorf("%q: %q, want %q", tc.dir, got, tc.want)
		}
	}
	none, _ := config.Parse(nil)
	if got := Scope(none, ""); got != nil {
		t.Errorf("no modules: %q, want the whole repo", got)
	}
	c.Images = []config.Image{{}}
	if got := Scope(c, ""); got != nil {
		t.Errorf("images: %q, want the whole repo", got)
	}
}

func TestRunDir_whenRootHasImages_thenNestedChangesCount(t *testing.T) {
	work, commit := kitClone(t)
	tagPush(t, work, "v1.0.1")
	commit("auth: fix", "kit/auth/auth.go")
	t.Setenv("RUNNER_ENVIRONMENT", "")
	// A build context may copy kit/: the image's release is not cut down to the root module.
	if out, err := runDir(t, work, "", Auto, "images:\n  - {}\n"); err != nil || !strings.Contains(out, "1.0.1 -> 1.0.2") {
		t.Fatalf("%v\n%s", err, out)
	}
}

const kitImageYAML = "go:\n  modules: [kit, kit/auth]\n" +
	"images:\n  - { suffix: -kit, module: kit, containerfile: build/kit.Containerfile }\n"

func TestRunDir_whenModuleHasImage_thenItsReleaseBuildsIt(t *testing.T) {
	work, commit := kitClone(t)
	tagPush(t, work, "v1.0.1")
	tagPush(t, work, "kit/v0.1.0")
	tagPush(t, work, "kit/auth/v0.1.0")
	t.Setenv("RUNNER_ENVIRONMENT", "")
	commit("kit: fix", "kit/kit.go")
	out, err := runDir(t, work, "kit", Auto, kitImageYAML)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"0.1.0 -> 0.1.1 (auto: patch)", "--build-arg VERSION=0.1.1",
		"-f build/kit.Containerfile", "-t ghcr.io/o/r-kit:0.1.1 ", "cosign sign --yes ghcr.io/o/r-kit@<digest>",
		"Container images: `ghcr.io/o/r-kit:0.1.1`", "-t ghcr.io/o/r-kit:latest ghcr.io/o/r-kit:0.1.1"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// The root's release neither builds the module's image nor counts the module's commit.
	if out, err := runDir(t, work, "", Auto, kitImageYAML); err != nil || !strings.Contains(out, "SKIPPED: only docs") ||
		strings.Contains(out, "docker") {
		t.Fatalf("root: %v\n%s", err, out)
	}
	// kit/auth has no image of its own.
	commit("auth: fix", "kit/auth/auth.go")
	if out, err := runDir(t, work, "kit/auth", Auto, kitImageYAML); err != nil || strings.Contains(out, "docker") {
		t.Fatalf("kit/auth: %v\n%s", err, out)
	}
}

// The image's Containerfile outside the module dir is the module's too: a change there rebuilds the image.
func TestRunDir_whenModuleImageContainerfileChanged_thenReleased(t *testing.T) {
	work, commit := kitClone(t)
	tagPush(t, work, "v1.0.1")
	tagPush(t, work, "kit/v0.1.0")
	t.Setenv("RUNNER_ENVIRONMENT", "")
	commit("root: fix", "main.go")
	if out, err := runDir(t, work, "kit", Auto, kitImageYAML); err != nil || !strings.Contains(out, "SKIPPED: only docs") {
		t.Fatalf("other root file: %v\n%s", err, out)
	}
	commit("build: bump base", "build/kit.Containerfile")
	if out, err := runDir(t, work, "kit", Auto, kitImageYAML); err != nil || !strings.Contains(out, "0.1.0 -> 0.1.1") {
		t.Fatalf("Containerfile: %v\n%s", err, out)
	}
}

func TestBuildsImages_whenModuleOwnsImage_thenOnlyItsRelease(t *testing.T) {
	c, err := config.Parse([]byte("tag_prefix: v\n" + kitImageYAML))
	if err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string]bool{"": false, "kit": true, "./kit/": true, "kit/auth": false} {
		if got, err := BuildsImages(c, dir); err != nil || got != want {
			t.Errorf("%q: %v %v, want %v", dir, got, err, want)
		}
	}
	if _, err := BuildsImages(c, "../x"); err == nil {
		t.Error("../x accepted")
	}
}

func TestRunDir_whenNoModule_thenSkippedOrRefused(t *testing.T) {
	work, _ := kitClone(t)
	if out, err := runDir(t, work, "lib", Auto); err != nil || !strings.Contains(out, "SKIPPED: no module at lib") {
		t.Fatalf("auto: %v\n%s", err, out)
	}
	if _, err := runDir(t, work, "lib", "patch"); err == nil || !strings.Contains(err.Error(), "no go.mod") {
		t.Fatalf("by hand: %v", err)
	}
}

func TestRunDir_whenBuildFails_thenNothingTagged(t *testing.T) {
	work, _ := kitClone(t)
	if err := os.WriteFile(filepath.Join(work, "kit/broken.go"), []byte("package kit\n\nfunc f() { broken }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "kit/broken.go"}, {"commit", "-q", "-m", "kit: break"}, {"push", "-q", "--no-verify", "origin", "master"}} {
		if _, err := gitx.Git(work, args...); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := runDir(t, work, "kit", "patch"); err == nil || !strings.Contains(err.Error(), "go build (nothing tagged)") ||
		strings.Contains(out, "gh api") {
		t.Fatalf("%v\n%s", err, out)
	}
	// The root still builds: the failure was kit's.
	if _, err := runDir(t, work, "", "patch"); err != nil {
		t.Fatal(err)
	}
}

func TestNested_whenBadDir_thenError(t *testing.T) {
	v, _ := config.Parse([]byte("tag_prefix: v\n"))
	for _, d := range []string{"../x", "/abs", ".."} {
		if _, _, err := nested(v, d); err == nil {
			t.Errorf("%q accepted", d)
		}
	}
	if c, d, err := nested(v, "./"); err != nil || d != "" || c.TagPrefix != "v" {
		t.Errorf("./ is the repo: %v %q", err, d)
	}
	plain, _ := config.Parse(nil)
	if _, _, err := nested(plain, "kit"); err == nil || !strings.Contains(err.Error(), "tag_prefix: v") {
		t.Errorf("tag_prefix \"\": %v", err)
	}
}
