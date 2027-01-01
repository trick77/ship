package release

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/trick77/ship/internal/config"
	"github.com/trick77/ship/internal/gitx"
	"github.com/trick77/ship/internal/pins"
)

// origin is a bare repo with master and tag 1.4.2 on master's parent; the clone's HEAD is origin/master, a main
// package that builds. gh is a stand-in to which every tag is released: a dry run asks it too, no test asks GitHub.
func clone(t *testing.T) string {
	t.Helper()
	fakeGH(t, "echo false")
	t.Setenv("GITHUB_REPOSITORY", "o/r")
	origin, work := t.TempDir(), t.TempDir()
	mustGit(t, origin, "init", "-q", "--bare", "-b", "master")
	mustGit(t, work, "init", "-q", "-b", "master")
	mustGit(t, work, "config", "user.email", "t@example.com")
	mustGit(t, work, "config", "user.name", "t")
	mustGit(t, work, "config", "commit.gpgsign", "false")
	mustGit(t, work, "commit", "-q", "--allow-empty", "-m", "one")
	mustGit(t, work, "tag", "1.4.2")
	writeMain(t, work, "package main\n\nfunc main() {}\n")
	mustGit(t, work, "commit", "-q", "-m", "two")
	mustGit(t, work, "remote", "add", "origin", origin)
	mustGit(t, work, "push", "-q", "--no-verify", "origin", "master", "1.4.2")
	mustGit(t, work, "fetch", "-q", "origin")
	return work
}

func mustGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	if _, err := gitx.Git(dir, args...); err != nil {
		t.Fatal(err)
	}
}

func mustParse(t *testing.T, yaml string) *config.Config {
	t.Helper()
	c, err := config.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// fakeGH puts a gh first on PATH that runs the shell line sh.
func fakeGH(t *testing.T, sh string) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\n"+sh+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// writeMain writes and stages go.mod and main.go. Module mode forced: GOPATH mode builds anything.
func writeMain(t *testing.T, dir, src string) {
	t.Helper()
	t.Setenv("GO111MODULE", "on")
	for name, body := range map[string]string{"go.mod": "module ex\n\ngo 1.24\n", "main.go": src} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustGit(t, dir, "add", "go.mod", "main.go")
}

func capture(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	runErr := fn()
	os.Stdout = old
	_ = w.Close()
	b, _ := io.ReadAll(r)
	return string(b), runErr
}

func TestRun_whenDryRun_thenTagImagesReleaseMovingTags(t *testing.T) {
	work := clone(t)
	t.Setenv("GITHUB_REPOSITORY", "Owner/Repo")
	// Off a GitHub-hosted runner: a dry run with images is allowed anywhere.
	t.Setenv("RUNNER_ENVIRONMENT", "")
	c := mustParse(t, "images:\n  - {}\n  - suffix: -dashboard\n    target: dashboard\n"+
		"    platforms: [linux/amd64, linux/arm64]\n")
	out, err := capture(t, func() error { return Run(work, c, Options{Bump: "minor", Cache: "gha", DryRun: true}) })
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"1.4.2 -> 1.5.0 (minor)",
		"-t ghcr.io/owner/repo:1.5.0",
		"--target dashboard",
		"imagetools create -t ghcr.io/owner/repo-dashboard:1.5 -t ghcr.io/owner/repo-dashboard:1 -t ghcr.io/owner/repo-dashboard:latest ghcr.io/owner/repo-dashboard:1.5.0",
		"--cache-from type=gha,scope=ghcr.io/owner/repo -t ",
		"--cache-from type=gha,scope=ghcr.io/owner/repo-dashboard -t ",
		"--build-arg VERSION=1.5.0",
		"gh api repos/Owner/Repo/git/refs -f ref=refs/tags/1.5.0",
		"gh release create 1.5.0 --repo Owner/Repo",
		"--notes **other**\n- two\n\nContainer images: `ghcr.io/owner/repo:1.5.0`",
		"--sbom=true --provenance=mode=max --metadata-file ",
		"--label org.opencontainers.image.version=1.5.0 --label org.opencontainers.image.revision=",
		"--label org.opencontainers.image.source=https://github.com/Owner/Repo --label org.opencontainers.image.created=",
		"--label io.github.trick77.ship.image=ghcr.io/owner/repo --cache-from",
		"--label io.github.trick77.ship.image=ghcr.io/owner/repo-dashboard --target dashboard",
		" ghcr.io/aquasecurity/trivy:" + pins.Trivy + " image --scanners vuln --no-progress --exit-code 1 --severity HIGH,CRITICAL --ignore-unfixed --platform linux/amd64 ghcr.io/owner/repo-dashboard@<digest>",
		"--platform linux/amd64,linux/arm64",
		// Every platform of an index scanned, not only the one trivy picks.
		"--ignore-unfixed --platform linux/amd64 ghcr.io/owner/repo@<digest>",
		"--ignore-unfixed --platform linux/arm64 ghcr.io/owner/repo-dashboard@<digest>",
		"+ cosign sign --yes ghcr.io/owner/repo@<digest>",
		"+ cosign sign --yes ghcr.io/owner/repo-dashboard@<digest>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if !regexp.MustCompile(`image\.revision=[0-9a-f]{40} .*image\.created=\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ `).MatchString(out) {
		t.Errorf("revision or created label malformed:\n%s", out)
	}
	tag, build, rel := strings.Index(out, "gh api"), strings.Index(out, "docker buildx build"), strings.Index(out, "gh release")
	scan, sign := strings.Index(out, "+ docker run --rm"), strings.Index(out, "+ cosign sign")
	retag := strings.Index(out, "docker buildx imagetools create -t ghcr.io/owner/repo:1.5 -t ghcr.io/owner/repo:1 -t ghcr.io/owner/repo:latest ghcr.io/owner/repo:1.5.0")
	if tag < 0 || retag < 0 || tag > build || build > scan || scan > sign || sign > rel || rel > retag {
		t.Errorf("want tag claim < build < scan < sign < release < moving tags, got %d %d %d %d %d %d", tag, build, scan, sign, rel, retag)
	}
	if strings.Contains(out[:rel], ":latest") {
		t.Error(":latest pushed before the release exists")
	}
	tagged := strings.LastIndex(out, "imagetools create")
	if strings.Contains(out[:tagged], "--cache-to") {
		t.Errorf("cache exported before the moving tags:\n%s", out)
	}
	for _, want := range []string{
		"+ docker buildx build --output type=cacheonly --platform linux/amd64 --build-arg VERSION=1.5.0 -f Containerfile " +
			"--cache-from type=gha,scope=ghcr.io/owner/repo --cache-to type=gha,scope=ghcr.io/owner/repo,mode=max .\n",
		"+ docker buildx build --output type=cacheonly --platform linux/amd64,linux/arm64 --build-arg VERSION=1.5.0 " +
			"-f Containerfile --target dashboard --cache-from type=gha,scope=ghcr.io/owner/repo-dashboard " +
			"--cache-to type=gha,scope=ghcr.io/owner/repo-dashboard,mode=max .\n",
	} {
		if !strings.Contains(out[tagged:], want) {
			t.Errorf("missing %q after the moving tags in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "go build") {
		t.Error("go build with images: the image build compiles")
	}
}

func TestRun_whenComposeNamesOwnImage_thenComposeLabelOnEveryImage(t *testing.T) {
	work := clone(t)
	const body = "services:\n  app:\n    image: ghcr.io/o/r:1.4.2\n"
	commitFile(t, work, "compose.yaml", body, "compose")
	mustGit(t, work, "push", "-q", "--no-verify", "origin", "master")
	c := mustParse(t, "images:\n  - {}\n  - suffix: -x\n")
	out, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch", DryRun: true}) })
	if err != nil {
		t.Fatal(err)
	}
	labels := regexp.MustCompile(`--label io\.github\.trick77\.ship\.image=(\S+) --label io\.github\.trick77\.ship\.compose=(\S+) `).
		FindAllStringSubmatch(out, -1)
	if len(labels) != 2 || labels[0][1] != "ghcr.io/o/r" || labels[1][1] != "ghcr.io/o/r-x" {
		t.Fatalf("want both labels on both images, got %q in:\n%s", labels, out)
	}
	for _, l := range labels {
		if got := unpack(t, l[2]); got != body {
			t.Errorf("%s: compose label holds %q", l[1], got)
		}
	}
}

func TestRun_whenComposeTooLarge_thenNothingBuiltAndTagDeleted(t *testing.T) {
	work := clone(t)
	commitFile(t, work, "compose.yaml", hugeCompose(), "compose")
	mustGit(t, work, "push", "-q", "--no-verify", "origin", "master")
	log := fakeTools(t, "")
	c := mustParse(t, "images:\n  - {}\n")
	_, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch"}) })
	if err == nil || !strings.Contains(err.Error(), "the image label holds at most") {
		t.Fatalf("err = %v", err)
	}
	b, _ := os.ReadFile(log)
	if calls := string(b); strings.Contains(calls, "docker") || !strings.Contains(calls, "-X DELETE repos/o/r/git/refs/tags/1.4.3") {
		t.Fatalf("want no build and the tag given back:\n%s", calls)
	}
}

func TestRun_whenImagesOffGitHub_thenRefusedBeforeAnyCommand(t *testing.T) {
	c := mustParse(t, "images:\n  - {}\n")
	if len(c.Images) != 1 {
		t.Fatalf("images: %+v", c.Images)
	}
	// Self-hosted runner, then a laptop (no RUNNER_ENVIRONMENT at all).
	for _, env := range []string{"self-hosted", ""} {
		t.Setenv("RUNNER_ENVIRONMENT", env)
		if env == "" {
			_ = os.Unsetenv("RUNNER_ENVIRONMENT")
		}
		// No clone: the refusal comes before git, gh or docker run.
		out, err := capture(t, func() error { return Run(t.TempDir(), c, Options{Bump: "patch"}) })
		if err == nil || !strings.Contains(err.Error(), "GitHub-hosted runners only") || out != "" {
			t.Fatalf("RUNNER_ENVIRONMENT %q: err %v, out %q", env, err, out)
		}
	}
}

func TestRun_whenTagPrefixNoImages_thenPrefixedTagOnly(t *testing.T) {
	work := clone(t)
	out, err := runDir(t, work, "", "patch")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "docker") || !strings.Contains(out, "ref=refs/tags/v0.0.1") || !strings.Contains(out, "released v0.0.1") ||
		!strings.Contains(out, "--notes Release 0.0.1") {
		t.Fatalf("plain 1.4.2 must not count for prefix v:\n%s", out)
	}
	if build, tag := strings.Index(out, "+ go build -o "+os.DevNull+" ./..."), strings.Index(out, "+ gh api"); build < 0 || build > tag {
		t.Fatalf("want go build before the tag claim:\n%s", out)
	}
	// A main package: without -o the build leaves a binary ex in the tree.
	if dirty, err := gitx.Dirty(work); err != nil || dirty != "" {
		t.Fatalf("tree after the build: %q %v", dirty, err)
	}
}

func TestRun_whenUINoImages_thenNoBuild(t *testing.T) {
	work := clone(t)
	c, _ := config.Parse([]byte("ui: {}\n"))
	out, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch", DryRun: true}) })
	if err != nil || strings.Contains(out, "go build") {
		t.Fatalf("go build with a UI (its embed needs node): %v\n%s", err, out)
	}
}

// A repo of UI alone (ui.dir ., no go:, no go.mod): the tag and the GitHub release, no Go at all.
func TestRun_whenUIOnly_thenTagAndReleaseNoGo(t *testing.T) {
	work := clone(t)
	mustGit(t, work, "rm", "-q", "go.mod", "main.go")
	commitFile(t, work, "index.ts", "export const a = 1;\n", "ui alone")
	mustGit(t, work, "push", "-q", "--no-verify", "origin", "master")
	mustGit(t, work, "fetch", "-q", "origin")
	c, _ := config.Parse([]byte("ui:\n  dir: .\n"))
	out, err := capture(t, func() error { return Run(work, c, Options{Bump: "auto", DryRun: true}) })
	if err != nil || strings.Contains(out, "go ") || !strings.Contains(out, "1.4.2 -> 1.4.3") ||
		!strings.Contains(out, "refs/tags/1.4.3") || !strings.Contains(out, "gh release create 1.4.3") {
		t.Fatalf("release of UI alone: %v\n%s", err, out)
	}
}

func TestRun_whenNoImagesBuildFails_thenNothingTagged(t *testing.T) {
	work := clone(t)
	writeMain(t, work, "package main\n\nfunc main() { broken }\n")
	mustGit(t, work, "commit", "-q", "-m", "broken")
	mustGit(t, work, "push", "-q", "--no-verify", "origin", "master")
	log := fakeTools(t, "")
	c, _ := config.Parse([]byte("tag_prefix: v\n"))
	_, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch"}) })
	if err == nil || !strings.Contains(err.Error(), "go build (nothing tagged)") {
		t.Fatalf("err = %v", err)
	}
	if b, _ := os.ReadFile(log); len(b) > 0 {
		t.Fatalf("gh or docker ran after a failed build:\n%s", b)
	}
}

func TestRun_whenNotOnOriginOrDirty_thenRefused(t *testing.T) {
	work := clone(t)
	c, _ := config.Parse(nil)
	if err := os.WriteFile(work+"/wip", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch", DryRun: true}) }); err == nil || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("dirty: %v", err)
	}
	mustGit(t, work, "add", "wip")
	mustGit(t, work, "commit", "-q", "-m", "local")
	if _, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch", DryRun: true}) }); err == nil || !strings.Contains(err.Error(), "not origin/master") {
		t.Fatalf("ahead: %v", err)
	}
}

func TestRun_whenHeadAlreadyTagged_thenRefusedWithRecovery(t *testing.T) {
	work := clone(t)
	t.Setenv("GITHUB_REPOSITORY", "o/r")
	if _, err := gitx.Git(work, "tag", "1.4.3"); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.Git(work, "push", "-q", "--no-verify", "origin", "1.4.3"); err != nil {
		t.Fatal(err)
	}
	// Without images the tag may be a Go version the proxy holds: never cut again, so no way to delete it is shown.
	for yaml, giveBack := range map[string]bool{"": false, "images:\n  - {}\n": true} {
		c, err := config.Parse([]byte(yaml))
		if err != nil {
			t.Fatal(err)
		}
		_, err = capture(t, func() error { return Run(work, c, Options{Bump: "patch", DryRun: true}) })
		if err == nil || !strings.Contains(err.Error(), "already tagged 1.4.3") || !strings.Contains(err.Error(), "gh release create 1.4.3") ||
			strings.Contains(err.Error(), "-X DELETE repos/<owner>/<repo>/git/refs/tags/1.4.3") != giveBack ||
			strings.Contains(err.Error(), "moving tags") != giveBack {
			t.Errorf("%q: %v", yaml, err)
		}
	}
}

// A second dispatch for a commit released with images: green only once the moving tags, set last, are on the version.
func TestRun_whenHeadTaggedWithImages_thenAutoSkipsOnlyComplete(t *testing.T) {
	const inspect = "docker buildx imagetools inspect "
	for _, tc := range []struct {
		name, bump, failOn, digest, gh string
		dryRun, skipped                bool
		inspects                       int
	}{
		{name: "complete", bump: Auto, skipped: true, inspects: 8},
		{name: "complete, dry run", bump: Auto, dryRun: true, skipped: true, inspects: 8},
		{name: "moving tag elsewhere", bump: Auto, digest: "ghcr.io/o/r-x:latest=sha256:beef", inspects: 8},
		{name: "no digest", bump: Auto, digest: "ghcr.io/o/r:1.4.3=", inspects: 1},
		{name: "inspect fails", bump: Auto, failOn: inspect + "*:1.4 ", inspects: 2},
		{name: "draft", bump: Auto, gh: "echo true"},
		{name: "no release", bump: Auto, gh: "echo 'release not found' >&2; exit 1"},
		{name: "by hand", bump: "patch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := clone(t)
			mustGit(t, work, "tag", "1.4.3")
			mustGit(t, work, "push", "-q", "--no-verify", "origin", "1.4.3")
			log := fakeTools(t, tc.failOn)
			t.Setenv("FAKE_DIGEST", tc.digest)
			if tc.gh != "" {
				fakeGH(t, tc.gh)
			}
			c := mustParse(t, twoImages)
			out, err := capture(t, func() error { return Run(work, c, Options{Bump: tc.bump, DryRun: tc.dryRun}) })
			if tc.skipped {
				if err != nil || !strings.Contains(out, "SKIPPED") || !strings.Contains(out, "already released as 1.4.3") {
					t.Errorf("%v\n%s", err, out)
				}
			} else if err == nil || !strings.Contains(err.Error(), "already tagged 1.4.3") ||
				!strings.Contains(err.Error(), recovery("1.4.3", "", "", true, false)) {
				t.Errorf("%v\n%s", err, out)
			}
			b, _ := os.ReadFile(log) // none without a call
			calls := string(b)
			if n := strings.Count(calls, inspect); n != tc.inspects {
				t.Errorf("%d inspects, want %d:\n%s", n, tc.inspects, calls)
			}
			for _, no := range []string{"buildx build", "imagetools create", "git/refs", "release create"} {
				if strings.Contains(calls, no) {
					t.Errorf("%s ran:\n%s", no, calls)
				}
			}
		})
	}
}

// Behind origin the moving tags may be a newer release's: auto ends before it compares them.
func TestRunAuto_whenBehindWithImages_thenSkippedBeforeAnyLookup(t *testing.T) {
	work := clone(t)
	mustGit(t, work, "reset", "-q", "--hard", "1.4.2")
	log := fakeTools(t, "")
	c := mustParse(t, "images:\n  - {}\n")
	out, err := capture(t, func() error { return Run(work, c, Options{Bump: Auto}) })
	if err != nil || !strings.Contains(out, "SKIPPED") || !strings.Contains(out, "is behind origin/master") {
		t.Errorf("%v\n%s", err, out)
	}
	if b, _ := os.ReadFile(log); len(b) > 0 {
		t.Errorf("calls:\n%s", b)
	}
}

// The command to finish by hand goes through a shell as it is printed: the notes hold globs, newlines and backticks.
func TestRun_whenGitHubReleaseFails_thenCommandPastes(t *testing.T) {
	for yaml, images := range map[string]bool{"": false, "images:\n  - {}\n": true} {
		work := clone(t)
		if _, err := gitx.Git(work, "commit", "-q", "--allow-empty", "-m", "lib: don't glob *"); err != nil {
			t.Fatal(err)
		}
		if _, err := gitx.Git(work, "push", "-q", "--no-verify", "origin", "master"); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GITHUB_REPOSITORY", "o/r")
		fakeTools(t, "gh release create")
		c, err := config.Parse([]byte(yaml))
		if err != nil {
			t.Fatal(err)
		}
		_, err = capture(t, func() error { return Run(work, c, Options{Bump: "patch"}) })
		if err == nil {
			t.Fatalf("%q: a failed release passed", yaml)
		}
		_, cmd, _ := strings.Cut(err.Error(), "finish by hand: ")
		cmd, _, _ = strings.Cut(cmd, "): exit status 1")
		cmd, moving := strings.CutSuffix(cmd, ", then the moving tags")
		if moving != images {
			t.Errorf("%q: moving tags named: %v", yaml, err)
		}
		notes := "**lib**\n- don't glob *\n\n**other**\n- two"
		if images {
			notes += "\n\nContainer images: `ghcr.io/o/r:1.4.3`"
		}
		sh := exec.Command("sh", "-c", `gh() { printf '<%s>' "$@"; }`+"\n"+cmd)
		sh.Dir = work // a glob would match here
		out, err := sh.CombinedOutput()
		if want := "<release><create><1.4.3><--repo><o/r><--title><1.4.3><--notes><" + notes + ">"; err != nil || string(out) != want {
			t.Errorf("%q: pasted, gh gets %s (%v)\nwant %s", yaml, out, err, want)
		}
	}
}

func TestRepoSlug_whenGHFails_thenItsReason(t *testing.T) {
	t.Setenv("GITHUB_REPOSITORY", "")
	fakeGH(t, "echo 'run gh auth login' >&2; exit 4")
	if _, err := repoSlug(t.TempDir()); err == nil || err.Error() != "gh repo view: exit status 4: run gh auth login" {
		t.Fatalf("err = %v", err)
	}
}

func TestRun_whenLocalOnlyTag_thenIgnored(t *testing.T) {
	work := clone(t)
	mustGit(t, work, "tag", "9.9.9")
	mustGit(t, work, "tag", "1.4.3") // on HEAD, local only
	c, _ := config.Parse(nil)
	out, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch", DryRun: true}) })
	if err != nil || !strings.Contains(out, "1.4.2 -> 1.4.3") {
		t.Fatalf("local tags counted: %v\n%s", err, out)
	}
}

// fakeTools puts docker, gh and cosign scripts first on PATH: each logs its arguments; docker buildx writes a digest
// to its --metadata-file; a trivy ignore file mounted in is copied next to the log (the release removes its own).
// Every ref inspects as sha256:feed, but the one $FAKE_DIGEST (<ref>=<digest>) names.
// A call whose "<tool> <args>" starts with failOn exits 1; a * in failOn matches anything. It poses as a
// GitHub-hosted runner: images build nowhere else.
func fakeTools(t *testing.T, failOn string) (log string) {
	t.Helper()
	t.Setenv("RUNNER_ENVIRONMENT", "github-hosted")
	bin := t.TempDir()
	log = filepath.Join(bin, "calls.log")
	for _, name := range []string{"docker", "gh", "cosign"} {
		script := fmt.Sprintf("#!/bin/sh\necho %s \"$@\" >> %s\n", name, log) +
			"prev=\nfor a in \"$@\"; do\n" +
			"  if [ \"$prev\" = --metadata-file ]; then echo '{\"containerimage.digest\":\"sha256:feed\"}' > \"$a\"; fi\n" +
			"  case \"$a\" in *:/ship/trivyignore.yaml:ro) f=${a%:/ship/trivyignore.yaml:ro}; cp \"$f\" " + bin + "/\"$(basename \"$f\")\" ;; esac\n" +
			"  prev=$a\ndone\n"
		if name == "gh" {
			script += "case \"$*\" in 'release view '*) echo false ;; esac\n" // the last tag is released
		}
		if name == "docker" {
			script += "case \"$*\" in 'buildx imagetools inspect '*)\n" +
				"  case \"$FAKE_DIGEST\" in \"$4=\"*) echo \"${FAKE_DIGEST#*=}\" ;; *) echo sha256:feed ;; esac ;;\nesac\n"
		}
		if failOn != "" {
			pattern := strings.ReplaceAll(strconv.Quote(failOn), "*", `"*"`)
			script += fmt.Sprintf("case \"%s $*\" in %s*) exit 1 ;; esac\n", name, pattern)
		}
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script+"exit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func TestRun_whenBuildScanOrSignFails_thenClaimedTagDeleted(t *testing.T) {
	for failOn, want := range map[string]string{
		"docker buildx build": "image ghcr.io/o/r",
		"docker run":          "trivy ghcr.io/o/r@sha256:feed",
		"cosign sign":         "cosign sign ghcr.io/o/r@sha256:feed",
	} {
		t.Run(failOn, func(t *testing.T) {
			work := clone(t)
			log := fakeTools(t, failOn)
			c, _ := config.Parse([]byte("images:\n  - {}\n"))
			_, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch"}) })
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("err = %v", err)
			}
			b, _ := os.ReadFile(log)
			calls := string(b)
			claim, del := strings.Index(calls, "gh api repos/o/r/git/refs -f ref=refs/tags/1.4.3"), strings.Index(calls, "gh api -X DELETE repos/o/r/git/refs/tags/1.4.3")
			if claim < 0 || del < claim || strings.Contains(calls, "release create") || strings.Contains(calls, "imagetools") {
				t.Fatalf("want claim, failure, delete, no release:\n%s", calls)
			}
			if failOn != "cosign sign" && strings.Contains(calls, "cosign") {
				t.Fatalf("signed after a failed build or scan:\n%s", calls)
			}
		})
	}
}

func TestRun_whenAllSucceeds_thenScannedSignedNoDelete(t *testing.T) {
	work := clone(t)
	log := fakeTools(t, "")
	c, _ := config.Parse([]byte("images:\n  - {}\n  - suffix: -x\n"))
	if _, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch"}) }); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	calls := string(b)
	if strings.Contains(calls, "DELETE") || !strings.Contains(calls, "imagetools create") {
		t.Fatalf("calls:\n%s", calls)
	}
	// Both scans before the first signature, the signatures before the release.
	scan2, sign1 := strings.Index(calls, "image --scanners vuln --no-progress --exit-code 1 --severity HIGH,CRITICAL --ignore-unfixed --platform linux/amd64 ghcr.io/o/r-x@sha256:feed"),
		strings.Index(calls, "cosign sign --yes ghcr.io/o/r@sha256:feed")
	sign2, rel := strings.Index(calls, "cosign sign --yes ghcr.io/o/r-x@sha256:feed"), strings.Index(calls, "gh release create")
	if scan2 < 0 || sign1 < scan2 || sign2 < sign1 || rel < sign2 {
		t.Fatalf("want scans < signatures < release:\n%s", calls)
	}
}

const (
	twoImages  = "images:\n  - {}\n  - suffix: -x\n"
	exportCall = "docker buildx build --output type=cacheonly "
	failedLine = "ship: release failed, exporting the build cache first: "
)

// releaseCached runs a patch release of 1.4.2 with the gha cache and fakeTools: its output, the calls one per line.
// Stderr goes to the calls' file: what ship prints there stands in order with them.
func releaseCached(t *testing.T, yaml, failOn string) (out string, calls []string, err error) {
	t.Helper()
	work := clone(t)
	log := fakeTools(t, failOn)
	c := mustParse(t, yaml)
	stderr, openErr := os.OpenFile(log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if openErr != nil {
		t.Fatal(openErr)
	}
	defer func() { _ = stderr.Close() }()
	old := os.Stderr
	os.Stderr = stderr
	defer func() { os.Stderr = old }()
	out, err = capture(t, func() error { return Run(work, c, Options{Bump: "patch", Cache: "gha"}) })
	b, readErr := os.ReadFile(log)
	if readErr != nil {
		t.Fatal(readErr)
	}
	return out, strings.Split(strings.TrimSpace(string(b)), "\n"), err
}

// exported is the images whose cache the calls export, in order. Any other call with a --cache-to fails the test.
func exported(t *testing.T, calls []string) (names []string) {
	t.Helper()
	for _, l := range calls {
		_, to, ok := strings.Cut(l, "--cache-to type=gha,scope=")
		if ok != strings.HasPrefix(l, exportCall) {
			t.Errorf("want --cache-to in the export calls, nowhere else: %s", l)
		}
		if ok {
			name, _, _ := strings.Cut(to, ",")
			names = append(names, name)
		}
	}
	return names
}

func callIndex(calls []string, prefix string) int {
	return slices.IndexFunc(calls, func(l string) bool { return strings.HasPrefix(l, prefix) })
}

func TestRun_whenCache_thenExportedAfterTheMovingTags(t *testing.T) {
	_, calls, err := releaseCached(t, twoImages, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := exported(t, calls); !slices.Equal(got, []string{"ghcr.io/o/r", "ghcr.io/o/r-x"}) {
		t.Errorf("exported %q", got)
	}
	rel, retag := callIndex(calls, "gh release create"), callIndex(calls, "docker buildx imagetools create")
	// The two images' moving tags, then the exports: nothing after them.
	if export := callIndex(calls, exportCall); rel < 0 || retag < rel || export != retag+2 || export != len(calls)-2 {
		t.Errorf("want release < moving tags < exports:\n%s", strings.Join(calls, "\n"))
	}
	if callIndex(calls, failedLine) >= 0 {
		t.Errorf("a good release reported as failed:\n%s", strings.Join(calls, "\n"))
	}
}

func TestRun_whenCacheExportFails_thenOnlyWarns(t *testing.T) {
	out, calls, err := releaseCached(t, twoImages, exportCall)
	if err != nil {
		t.Fatalf("a failed export failed the release: %v", err)
	}
	for _, name := range []string{"ghcr.io/o/r", "ghcr.io/o/r-x"} {
		if want := "ship: warning: build cache of " + name + " not exported: exit status 1\n"; !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if got := exported(t, calls); len(got) != 2 || callIndex(calls, "gh api -X DELETE") >= 0 {
		t.Errorf("want both exports tried and the tag kept:\n%s", strings.Join(calls, "\n"))
	}
}

func TestRun_whenCacheBudgetSpent_thenOnlyWarns(t *testing.T) {
	old := cacheBudget
	cacheBudget = 0
	t.Cleanup(func() { cacheBudget = old })
	out, calls, err := releaseCached(t, twoImages, "")
	if err != nil {
		t.Fatalf("a spent budget failed the release: %v", err)
	}
	if strings.Count(out, " not exported: the exports' 0s are spent: ") != 2 || len(exported(t, calls)) != 0 {
		t.Errorf("want a warning per image and no export:\n%s\n%s", out, strings.Join(calls, "\n"))
	}
}

func TestRun_whenReleaseFailsAfterBuild_thenCacheStillExported(t *testing.T) {
	for failOn, tagDeleted := range map[string]bool{"docker run": true, "cosign sign": true, "gh release create": false,
		"docker buildx imagetools create": false} {
		t.Run(failOn, func(t *testing.T) {
			_, calls, err := releaseCached(t, twoImages, failOn)
			if err == nil {
				t.Fatal("the failure passed")
			}
			if failOn == "gh release create" && !strings.Contains(err.Error(), "finish by hand") {
				t.Errorf("no command to finish by hand: %v", err)
			}
			// The whole error, before the first export: a timeout during it must not swallow the way to finish.
			before, _, _ := strings.Cut(strings.Join(calls, "\n"), exportCall)
			if !strings.Contains(before, "\n"+failedLine+err.Error()+"\n") {
				t.Errorf("want the error %q before the exports:\n%s", err, strings.Join(calls, "\n"))
			}
			if got := exported(t, calls); len(got) != 2 {
				t.Errorf("exported %q", got)
			}
			del := callIndex(calls, "gh api -X DELETE repos/o/r/git/refs/tags/1.4.3")
			if (del >= 0) != tagDeleted || del > callIndex(calls, exportCall) {
				t.Errorf("want tag deleted %v, before the exports:\n%s", tagDeleted, strings.Join(calls, "\n"))
			}
		})
	}
}

func TestRun_whenLaterImageFails_thenEarlierCacheExported(t *testing.T) {
	_, calls, err := releaseCached(t, twoImages, "docker buildx build --push*ship.image=ghcr.io/o/r-x ")
	if err == nil || !strings.Contains(err.Error(), "image ghcr.io/o/r-x") {
		t.Fatalf("err = %v", err)
	}
	if got := exported(t, calls); !slices.Equal(got, []string{"ghcr.io/o/r"}) {
		t.Errorf("exported %q", got)
	}
	if line := callIndex(calls, failedLine); line < 0 || line > callIndex(calls, exportCall) {
		t.Errorf("want the error before the export:\n%s", strings.Join(calls, "\n"))
	}
}

func TestRun_whenFirstImageFails_thenNothingExportedNorAnnounced(t *testing.T) {
	_, calls, err := releaseCached(t, twoImages, "docker buildx build --push")
	if err == nil || len(exported(t, calls)) != 0 || callIndex(calls, failedLine) >= 0 {
		t.Errorf("err = %v, want no export and no word of one:\n%s", err, strings.Join(calls, "\n"))
	}
}

func TestRun_whenNoCache_thenNoExport(t *testing.T) {
	work := clone(t)
	log := fakeTools(t, "")
	c := mustParse(t, twoImages)
	if _, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch"}) }); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(log); strings.Contains(string(b), "cache-") || strings.Contains(string(b), "cacheonly") ||
		!strings.Contains(string(b), "imagetools create") {
		t.Fatalf("want a release with no cache flags and no export:\n%s", b)
	}
}

const acceptYAML = "images:\n  - {}\n  - suffix: -agent\n    accept:\n" +
	"      - id: CVE-2026-1234\n        path: usr/local/bin/x\n        why: 'not called: says \"no\"'\n" +
	"      - id: GHSA-2c8m-v9jq-xr4p\n        why: no fix released\n"

// trivyLine is the printed or logged trivy call scanning ref.
func trivyLine(t *testing.T, out, ref string) string {
	t.Helper()
	for l := range strings.Lines(out) {
		if strings.Contains(l, "aquasecurity/trivy") && strings.HasSuffix(strings.TrimSpace(l), " "+ref) {
			return strings.TrimSpace(l)
		}
	}
	t.Fatalf("no trivy call for %s in:\n%s", ref, out)
	return ""
}

func TestRun_whenDryRunImageAccepts_thenOnlyItsScanIgnores(t *testing.T) {
	work := clone(t)
	t.Setenv("RUNNER_ENVIRONMENT", "")
	c := mustParse(t, acceptYAML)
	out, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch", DryRun: true}) })
	if err != nil {
		t.Fatal(err)
	}
	agent := trivyLine(t, out, "ghcr.io/o/r-agent@<digest>")
	if !regexp.MustCompile(` -v /\S+/1\.trivyignore\.yaml:/ship/trivyignore\.yaml:ro ghcr\.io/aquasecurity/trivy:`).MatchString(agent) ||
		!strings.HasSuffix(agent, " --ignore-unfixed --ignorefile /ship/trivyignore.yaml --show-suppressed "+
			"--platform linux/amd64 ghcr.io/o/r-agent@<digest>") {
		t.Errorf("accepting image's scan: %s", agent)
	}
	for _, want := range []string{
		"ship: ghcr.io/o/r-agent: scan accepts CVE-2026-1234 (usr/local/bin/x): not called: says \"no\"\n",
		"ship: ghcr.io/o/r-agent: scan accepts GHSA-2c8m-v9jq-xr4p: no fix released\n",
	} {
		if !strings.Contains(out, want) || strings.Index(out, want) > strings.Index(out, agent) {
			t.Errorf("want %q before the agent's scan in:\n%s", want, out)
		}
	}
	// The release notes keep them after the job log expires.
	if want := "Container images: `ghcr.io/o/r:1.4.3`, `ghcr.io/o/r-agent:1.4.3`\n\n" +
		"Accepted scan finding in ghcr.io/o/r-agent: CVE-2026-1234 (usr/local/bin/x): not called: says \"no\"\n" +
		"Accepted scan finding in ghcr.io/o/r-agent: GHSA-2c8m-v9jq-xr4p: no fix released\n"; !strings.Contains(out, want) {
		t.Errorf("release notes: want %q in:\n%s", want, out)
	}
}

// A relative TMPDIR still mounts the ignore file by an absolute path: docker reads a relative -v source as a named
// volume.
func TestRun_whenImageAccepts_thenIgnoreFileHoldsThem(t *testing.T) {
	work := clone(t)
	log := fakeTools(t, "")
	t.Chdir(t.TempDir())
	if err := os.Mkdir("rel", 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", "rel")
	c := mustParse(t, acceptYAML)
	if _, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch"}) }); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	calls := string(b)
	if plain := trivyLine(t, calls, "ghcr.io/o/r@sha256:feed"); strings.Contains(plain, "trivyignore") ||
		strings.Contains(plain, "--show-suppressed") {
		t.Errorf("image without accept got an ignore file: %s", plain)
	}
	if agent := trivyLine(t, calls, "ghcr.io/o/r-agent@sha256:feed"); !strings.Contains(agent,
		"--ignorefile /ship/trivyignore.yaml --show-suppressed") ||
		!regexp.MustCompile(` -v /\S+/rel/ship-release-\S+/1\.trivyignore\.yaml:/ship/trivyignore\.yaml:ro `).MatchString(agent) {
		t.Errorf("accepting image's scan: %s", agent)
	}
	got, err := os.ReadFile(filepath.Join(filepath.Dir(log), "1.trivyignore.yaml"))
	want := "vulnerabilities:\n" +
		"  - id: CVE-2026-1234\n" +
		"    paths:\n" +
		"      - \"usr/local/bin/x\"\n" +
		"    statement: \"not called: says \\\"no\\\"\"\n" +
		"  - id: GHSA-2c8m-v9jq-xr4p\n" +
		"    statement: \"no fix released\"\n"
	if err != nil || string(got) != want {
		t.Fatalf("ignore file:\n got %q %v\nwant %q", got, err, want)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(log), "0.trivyignore.yaml")); err == nil {
		t.Error("ignore file written for the image without accept")
	}
}

const vendoredYAML = "images:\n  - {}\n  - suffix: -agent\n    vendored:\n" +
	"      - { path: usr/local/bin/x, why: copied from upstream }\n"

// The scan that can fail leaves the vendored file out; a second one lists its findings.
func TestRun_whenImageVendors_thenFileOnlyWarns(t *testing.T) {
	work := clone(t)
	log := fakeTools(t, "")
	c := mustParse(t, vendoredYAML)
	if _, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch"}) }); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	calls := string(b)
	gate := strings.Index(calls, "--exit-code 1 --severity HIGH,CRITICAL --ignore-unfixed --skip-files usr/local/bin/x "+
		"--platform linux/amd64 ghcr.io/o/r-agent@sha256:feed")
	warn := strings.Index(calls, "--exit-code 0 --severity HIGH,CRITICAL --ignore-unfixed "+
		"--platform linux/amd64 ghcr.io/o/r-agent@sha256:feed")
	if gate < 0 || warn < gate {
		t.Fatalf("want the failing scan without the file, then the warning one:\n%s", calls)
	}
	if plain := trivyLine(t, calls, "ghcr.io/o/r@sha256:feed"); strings.Contains(plain, "--skip-files") ||
		strings.Count(calls, "aquasecurity/trivy") != 3 {
		t.Errorf("other image's scan changed:\n%s", calls)
	}
	if !strings.Contains(calls, "Vendored in ghcr.io/o/r-agent, scan findings only warn: usr/local/bin/x: copied from upstream") {
		t.Errorf("want the file in the release notes:\n%s", calls)
	}
}

// Only the scan without the vendored files decides: the warning one failing (a registry hiccup) still releases, the
// deciding one failing does not.
func TestRun_whenVendoringImageScanFails_thenOnlyTheGateStops(t *testing.T) {
	for exit, released := range map[string]bool{"0": true, "1": false} {
		t.Run("exit-code "+exit, func(t *testing.T) {
			work := clone(t)
			log := fakeTools(t, "")
			docker := filepath.Join(filepath.Dir(log), "docker")
			b, err := os.ReadFile(docker)
			if err != nil {
				t.Fatal(err)
			}
			script := strings.TrimSuffix(string(b), "exit 0\n") +
				"case \"$*\" in *'--exit-code " + exit + " '*r-agent@*) exit 1 ;; esac\nexit 0\n"
			if err := os.WriteFile(docker, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			c := mustParse(t, vendoredYAML)
			out, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch"}) })
			if (err == nil) != released {
				t.Fatalf("err = %v, want released %v", err, released)
			}
			calls, _ := os.ReadFile(log)
			if strings.Contains(string(calls), "release create") != released || strings.Contains(out, "not scanned") != released {
				t.Fatalf("want released %v:\n%s\n%s", released, calls, out)
			}
		})
	}
}

func TestDigestRef_whenMetadataBroken_thenError(t *testing.T) {
	dir := t.TempDir()
	if _, err := digestRef("i", filepath.Join(dir, "none.json"), false); err == nil {
		t.Error("missing metadata file accepted")
	}
	bad := filepath.Join(dir, "bad.json")
	for body, want := range map[string]string{`{"containerimage.digest":""}`: "no digest", `{`: "buildx metadata"} {
		if err := os.WriteFile(bad, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := digestRef("i", bad, false); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s accepted: %v", body, err)
		}
	}
}

// A single-branch clone of another branch: its fetch config never moves origin/master, the release's fetch must.
func TestRun_whenSingleBranchClone_thenBaseFetched(t *testing.T) {
	work := clone(t)
	mustGit(t, work, "config", "remote.origin.fetch", "+refs/heads/other:refs/remotes/origin/other")
	mustGit(t, work, "update-ref", "refs/remotes/origin/master", "HEAD^")
	c := mustParse(t, "")
	if out, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch", DryRun: true}) }); err != nil ||
		!strings.Contains(out, "1.4.2 -> 1.4.3") {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestRun_whenBadBump_thenError(t *testing.T) {
	work := clone(t)
	c, _ := config.Parse(nil)
	if _, err := capture(t, func() error { return Run(work, c, Options{Bump: "x", DryRun: true}) }); err == nil {
		t.Fatal("bad bump accepted")
	}
}
