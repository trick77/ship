package release

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"debug/elf"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/trick77/ship/internal/gitx"
)

const assetYAML = `assets:
  - kind: freebsd-pkg
    name: guard
    comment: Network guard
    main: ./cmd/guard
    bin: /usr/local/sbin/guard
    files:
      - {src: pkg/rc, dst: /usr/local/etc/rc.d/guard, mode: "0755"}
      - {src: pkg/guard.conf, dst: /usr/local/etc/guard.conf}
    scripts:
      post-install: pkg/post-install.sh
    message: pkg/message
`

const assetFile = "guard-freebsd-amd64.pkg"

// assetClone is clone with what assetYAML names, extra files on top, pushed. kit is a stand-in module outside the
// repo: no network. TMPDIR is the test's own: what a release leaves there shows, and goes with the test.
func assetClone(t *testing.T, extra map[string]string) string {
	t.Helper()
	work, kit := clone(t), t.TempDir()
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOWORK", "off")
	write := func(dir, name, body string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(kit, "go.mod", "module github.com/trick77/ship/kit\n\ngo 1.24\n")
	write(kit, "version/version.go", "package version\n\nvar Version = \"dev\"\n")
	files := map[string]string{
		"go.mod": "module ex\n\ngo 1.24\n\nrequire github.com/trick77/ship/kit v0.0.0\n\n" +
			"replace github.com/trick77/ship/kit => " + kit + "\n",
		"cmd/guard/main.go": "package main\n\nimport \"github.com/trick77/ship/kit/version\"\n\n" +
			"func main() { println(version.Version) }\n",
		"pkg/rc":              "#!/bin/sh\n# rc\n",
		"pkg/guard.conf":      "a=1\n",
		"pkg/post-install.sh": "echo installed\n",
		"pkg/message":         "Enable it in rc.conf\n",
	}
	for name, body := range extra {
		files[name] = body
	}
	for name, body := range files {
		write(work, name, body)
	}
	mustGit(t, work, "add", "-A")
	mustGit(t, work, "commit", "-q", "-m", "guard: package")
	mustGit(t, work, "push", "-q", "--no-verify", "origin", "master")
	t.Setenv("TMPDIR", t.TempDir())
	return work
}

type pkgEntry struct {
	mode int64
	body []byte
}

func readPkg(t *testing.T, path string) map[string]pkgEntry {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	entries := map[string]pkgEntry{}
	for tr := tar.NewReader(zr); ; {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return entries
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		entries[h.Name] = pkgEntry{h.Mode, body}
	}
}

// noAssetDir fails when a release left its temp dir behind.
func noAssetDir(t *testing.T) {
	t.Helper()
	if left, err := filepath.Glob(filepath.Join(os.Getenv("TMPDIR"), "ship-assets-*")); err != nil || len(left) > 0 {
		t.Errorf("temp dir left: %v %v", left, err)
	}
}

func readCalls(t *testing.T, log string) string {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

func TestRunAsset_whenDryRun_thenPackageKept(t *testing.T) {
	work := assetClone(t, nil)
	c := mustParse(t, assetYAML)
	out, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch", DryRun: true}) })
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	path, ok := strings.CutPrefix(lines[len(lines)-1], "ship: dry run: asset kept at ")
	if !ok || !filepath.IsAbs(path) || filepath.Base(path) != assetFile {
		t.Fatalf("last line %q", lines[len(lines)-1])
	}
	if _, in := gitx.Inside(work, path); in {
		t.Errorf("asset inside the repo: %s", path)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), "bin")); !os.IsNotExist(err) {
		t.Errorf("bin dir left: %v", err)
	}

	entries := readPkg(t, path)
	var m struct {
		Name, Version, Origin, ABI, Maintainer, WWW string

		Scripts  map[string]string
		Messages []struct{ Message string }
	}
	if err := json.Unmarshal(entries["+MANIFEST"].body, &m); err != nil {
		t.Fatal(err)
	}
	if m.Name != "guard" || m.Version != "1.4.3" || m.Origin != "local/guard" || m.ABI != "FreeBSD:*:amd64" ||
		m.Maintainer != "o@users.noreply.github.com" || m.WWW != "https://github.com/o/r" {
		t.Errorf("manifest: %+v", m)
	}
	if len(m.Scripts) != 1 || m.Scripts["post-install"] != "echo installed\n" ||
		len(m.Messages) != 1 || m.Messages[0].Message != "Enable it in rc.conf\n" {
		t.Errorf("scripts %v, messages %v", m.Scripts, m.Messages)
	}
	for name, want := range map[string]pkgEntry{
		"/usr/local/etc/rc.d/guard": {0o755, []byte("#!/bin/sh\n# rc\n")},
		"/usr/local/etc/guard.conf": {0o644, []byte("a=1\n")},
	} {
		if got := entries[name]; got.mode != want.mode || !bytes.Equal(got.body, want.body) {
			t.Errorf("%s: %o %q", name, got.mode, got.body)
		}
	}

	bin := entries["/usr/local/sbin/guard"]
	if bin.mode != 0o755 || !bytes.HasPrefix(bin.body, []byte(elf.ELFMAG)) {
		t.Fatalf("binary: mode %o, %d bytes, no ELF?", bin.mode, len(bin.body))
	}
	f, err := elf.NewFile(bytes.NewReader(bin.body))
	if err != nil {
		t.Fatal(err)
	}
	if f.OSABI != elf.ELFOSABI_FREEBSD || f.Machine != elf.EM_X86_64 {
		t.Errorf("binary for %v %v", f.OSABI, f.Machine)
	}
	if !bytes.Contains(bin.body, []byte("1.4.3")) {
		t.Error("version not stamped")
	}
	if dirty, err := gitx.Dirty(work); err != nil || dirty != "" {
		t.Errorf("tree after the build: %q %v", dirty, err)
	}
}

func TestRunAsset_whenReleased_thenDraftCarriesFileThenPublished(t *testing.T) {
	work := assetClone(t, nil)
	log := fakeTools(t, "")
	// gh keeps a copy of what it is given: the release removes its own.
	gh := filepath.Join(filepath.Dir(log), "gh")
	b, err := os.ReadFile(gh)
	if err != nil {
		t.Fatal(err)
	}
	uploaded := filepath.Join(t.TempDir(), "uploaded.pkg")
	script := strings.TrimSuffix(string(b), "exit 0\n") + "for a in \"$@\"; do case \"$a\" in /*.pkg) cp \"$a\" '" + uploaded + "' ;; esac; done\n"
	if err := os.WriteFile(gh, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c := mustParse(t, assetYAML)
	out, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch"}) })
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	calls := readCalls(t, log)
	claim := strings.Index(calls, "gh api repos/o/r/git/refs -f ref=refs/tags/1.4.3")
	create := strings.Index(calls, "gh release create 1.4.3 --repo o/r --title 1.4.3 --notes ")
	draft := strings.Index(calls, "Release assets: "+assetFile+" (FreeBSD: pkg add) --draft /")
	edit := strings.Index(calls, "gh release edit 1.4.3 --repo o/r --draft=false --latest\n")
	if claim < 0 || create < claim || draft < create || edit < draft || !strings.Contains(calls[draft:edit], "/"+assetFile+"\n") {
		t.Errorf("want claim < draft with the file < publish:\n%s", calls)
	}
	if strings.Contains(calls, "DELETE") || strings.Contains(out, "asset kept") {
		t.Errorf("calls:\n%s\nout:\n%s", calls, out)
	}
	if _, ok := readPkg(t, uploaded)["/usr/local/sbin/guard"]; !ok {
		t.Error("uploaded package without the binary")
	}
	noAssetDir(t)
}

func TestRunAsset_whenGitHubReleaseFails_thenBothWaysOutNoMovingTags(t *testing.T) {
	const (
		publish  = "gh release edit 1.4.3 --repo o/r --draft=false --latest"
		giveBack = "(gh release delete 1.4.3 --repo o/r --yes), give the number back " +
			"(gh api -X DELETE repos/o/r/git/refs/tags/1.4.3) and rerun"
	)
	for failOn, edited := range map[string]bool{"gh release create": false, "gh release edit": true} {
		for images, yaml := range map[bool]string{false: "", true: "images:\n  - {}\n"} {
			t.Run(failOn+" "+yaml, func(t *testing.T) {
				work := assetClone(t, nil)
				log := fakeTools(t, failOn)
				c := mustParse(t, yaml+assetYAML)
				_, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch"}) })
				if err == nil || !strings.Contains(err.Error(), publish) || !strings.Contains(err.Error(), giveBack) ||
					strings.Contains(err.Error(), ", then the moving tags") != images {
					t.Fatalf("err = %v", err)
				}
				calls := readCalls(t, log)
				if !strings.Contains(calls, "gh release create") || strings.Contains(calls, "gh release edit") != edited ||
					strings.Contains(calls, "imagetools") || strings.Contains(calls, "DELETE") {
					t.Errorf("calls:\n%s", calls)
				}
				noAssetDir(t)
			})
		}
	}
}

// vX.Y.Z may be a Go module's version the proxy holds: its tag is never deleted.
func TestRunAsset_whenGitHubReleaseFailsWithPrefix_thenTagStays(t *testing.T) {
	for _, failOn := range []string{"gh release create", "gh release edit"} {
		t.Run(failOn, func(t *testing.T) {
			work := assetClone(t, nil)
			log := fakeTools(t, failOn)
			c := mustParse(t, "tag_prefix: v\n"+assetYAML)
			_, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch"}) })
			if err == nil || strings.Contains(err.Error(), "DELETE") ||
				!strings.Contains(err.Error(), "gh release edit v0.0.1 --repo o/r --draft=false --latest") ||
				!strings.Contains(err.Error(), "(gh release delete v0.0.1 --repo o/r --yes), and, once a commit follows it, count on "+
					"with a bump by hand (ship release patch|minor|major, or the Release workflow): v0.0.1 stays a tag without a release") {
				t.Fatalf("err = %v", err)
			}
			if calls := readCalls(t, log); strings.Contains(calls, "DELETE") {
				t.Errorf("calls:\n%s", calls)
			}
		})
	}
}

func TestRunAsset_whenBuildFails_thenNothingTagged(t *testing.T) {
	// Only the FreeBSD build sees the type error, the go build ./... before it passes.
	work := assetClone(t, map[string]string{
		"cmd/guard/bsd.go": "//go:build freebsd\n\npackage main\n\nvar broken int = \"x\"\n",
	})
	log := fakeTools(t, "")
	c := mustParse(t, assetYAML)
	_, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch"}) })
	if err == nil || !strings.Contains(err.Error(), "release assets (nothing tagged): assets[0]: go build ./cmd/guard") {
		t.Fatalf("err = %v", err)
	}
	if calls := readCalls(t, log); strings.Contains(calls, "gh api") || strings.Contains(calls, "release create") {
		t.Errorf("calls:\n%s", calls)
	}
	noAssetDir(t)
}

func TestBuildAssets_whenSameFileName_thenErrorBeforeBuild(t *testing.T) {
	work := assetClone(t, nil)
	head, err := gitx.Head(work)
	if err != nil {
		t.Fatal(err)
	}
	// The second has no name: the repo's, which is the first's.
	c := mustParse(t, assetYAML+"  - {kind: freebsd-pkg, comment: x, main: ./cmd/guard, bin: /x}\n")
	out, err := capture(t, func() error {
		_, _, err := buildAssets(work, c, "o/Guard", head, Version{1, 0, 0})
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "assets[0] and assets[1] are both "+assetFile) || out != "" {
		t.Fatalf("err = %v, out %q", err, out)
	}
	noAssetDir(t)
}

func TestRunAsset_whenNestedModule_thenPlainRelease(t *testing.T) {
	work := assetClone(t, map[string]string{"lib/go.mod": "module ex/lib\n\ngo 1.24\n", "lib/lib.go": "package lib\n"})
	log := fakeTools(t, "")
	c := mustParse(t, "tag_prefix: v\ngo:\n  modules: [lib]\n"+assetYAML)
	out, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch", Dir: "lib"}) })
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	calls := readCalls(t, log)
	if !strings.Contains(calls, "gh release create lib/v0.0.1") || strings.Contains(calls, "--draft") ||
		strings.Contains(calls, "release edit") || strings.Contains(calls, ".pkg") || strings.Contains(out, "GOOS=freebsd") {
		t.Errorf("calls:\n%s\nout:\n%s", calls, out)
	}
}

// The binary embeds this commit's UI, nothing an older build left there.
func TestBuildAssets_whenUI_thenEmbedCleanedAndBuiltFirst(t *testing.T) {
	work := assetClone(t, map[string]string{
		".gitignore":              "cmd/guard/dist/*\n!.gitkeep\n",
		"cmd/guard/dist/.gitkeep": "",
		"ui/index.ts":             "",
		"cmd/guard/ui.go":         "package main\n\nimport \"embed\"\n\n//go:embed all:dist\nvar dist embed.FS\n\nfunc init() { b, _ := dist.ReadFile(\"dist/new\"); println(string(b)) }\n",
	})
	if err := os.WriteFile(filepath.Join(work, "cmd/guard/dist/old"), []byte("stale-ui-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := mustParse(t, "ui:\n  dir: ui\n  embed: cmd/guard/dist\n  build: printf fresh-ui-bytes > ../cmd/guard/dist/new\n"+assetYAML)
	out, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch", DryRun: true}) })
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	_, path, _ := strings.Cut(strings.TrimSpace(out), "asset kept at ")
	bin := readPkg(t, path)["/usr/local/sbin/guard"].body
	if !bytes.Contains(bin, []byte("fresh-ui-bytes")) || bytes.Contains(bin, []byte("stale-ui-bytes")) {
		t.Errorf("want the fresh UI alone in the binary:\n%s", out)
	}
}

// npm ci runs every dependency's scripts: no build of a release may see what tags, releases or signs.
func TestBuildAssets_whenCredentialsSet_thenBuildsDoNotSeeThem(t *testing.T) {
	work := assetClone(t, map[string]string{"ui/index.ts": ""})
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	seen, bin := t.TempDir(), t.TempDir()
	// The asset's go build alone runs with a UI, no go build ./... before it.
	shim := "#!/bin/sh\nenv > '" + seen + "/go'\nexec '" + realGo + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN",
		"ACTIONS_ID_TOKEN_REQUEST_TOKEN", "ACTIONS_ID_TOKEN_REQUEST_URL", "ACTIONS_RUNTIME_TOKEN"} {
		t.Setenv(k, "s3cret-value")
	}
	c := mustParse(t, "ui:\n  dir: ui\n  build: env > '"+seen+"/ui'\n"+assetYAML)
	if out, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch", DryRun: true}) }); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, build := range []string{"ui", "go"} {
		b, err := os.ReadFile(filepath.Join(seen, build))
		if err != nil {
			t.Fatal(err)
		}
		env := "\n" + string(b)
		if strings.Contains(env, "s3cret-value") {
			t.Errorf("%s build sees a credential", build)
		}
		for _, k := range []string{"PATH", "HOME"} {
			if !strings.Contains(env, "\n"+k+"="+os.Getenv(k)+"\n") {
				t.Errorf("%s build lost %s", build, k)
			}
		}
	}
}

func TestRunAsset_whenMainIsLibrary_thenNothingTagged(t *testing.T) {
	work := assetClone(t, map[string]string{"cmd/guard/main.go": "package guard\n"})
	log := fakeTools(t, "")
	c := mustParse(t, assetYAML)
	_, err := capture(t, func() error { return Run(work, c, Options{Bump: "patch"}) })
	if err == nil || !strings.Contains(err.Error(), "(nothing tagged): assets[0]: go build ./cmd/guard wrote no executable") {
		t.Fatalf("err = %v", err)
	}
	if calls := readCalls(t, log); strings.Contains(calls, "gh api") {
		t.Errorf("calls:\n%s", calls)
	}
	noAssetDir(t)
}

func TestRecoveryAsset_whenTagUnpublished_thenNeverCreateWithoutFile(t *testing.T) {
	for _, prefix := range []string{"", "v"} {
		tag := prefix + "1.4.3"
		for _, images := range []bool{false, true} {
			got := recovery(tag, prefix, "", images, true)
			if strings.Contains(got, "release create") || !strings.Contains(got, "gh release edit "+tag+" --repo <owner>/<repo> --draft=false --latest") ||
				!strings.Contains(got, "gh release delete "+tag) ||
				strings.Contains(got, "-X DELETE repos/<owner>/<repo>/git/refs/tags/"+tag) != (prefix == "") ||
				strings.Contains(got, tag+" stays a tag without a release") != (prefix == "v") ||
				strings.Contains(got, "then the moving tags") != images {
				t.Errorf("%s, images %v: %s", tag, images, got)
			}
		}
	}
}

// Both places Run finds a tag without its release: on HEAD, and as the last one before it.
func TestRunAsset_whenTagUnpublished_thenNumberGivenBackOnlyWithoutPrefix(t *testing.T) {
	for _, prefix := range []string{"", "v"} {
		t.Run("prefix "+prefix, func(t *testing.T) {
			work := assetClone(t, nil)
			tag := prefix + "1.5.0"
			tagPush(t, work, tag)
			fakeGH(t, "echo true") // a draft
			c := mustParse(t, "tag_prefix: \""+prefix+"\"\n"+assetYAML)
			check := func(want string) {
				t.Helper()
				_, err := capture(t, func() error { return Run(work, c, Options{Bump: Auto, DryRun: true}) })
				if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "gh release edit "+tag) ||
					strings.Contains(err.Error(), "-X DELETE") != (prefix == "") ||
					strings.Contains(err.Error(), tag+" stays a tag without a release") != (prefix == "v") {
					t.Errorf("want %q: %v", want, err)
				}
			}
			check("already tagged " + tag)
			commitFile(t, work, "pkg/rc", "two\n", "guard: rc")
			mustGit(t, work, "push", "-q", "--no-verify", "origin", "master")
			check("the last tag " + tag + " has no published GitHub release")
		})
	}
}
