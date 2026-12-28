package check

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/trick77/ship/internal/config"
)

const assetsYAML = `go:
  dir: backend
assets:
  - kind: freebsd-pkg
    comment: x
    main: ./cmd/x
    bin: /usr/local/sbin/x
    files:
      - {src: pkg/x.conf, dst: /usr/local/etc/x.conf}
    scripts:
      post-install: pkg/post.sh
    message: pkg/message
`

// assetsFixture is a repo with what assetsYAML names, all tracked, its module below the root: main is relative to
// go.dir, the files are to the root. kit is a stand-in module outside the repo: no network.
func assetsFixture(t *testing.T, cfg string) runner {
	t.Helper()
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOWORK", "off")
	dir, kit := t.TempDir(), t.TempDir()
	writeFile(t, kit, "go.mod", "module github.com/trick77/ship/kit\n\ngo 1.24\n")
	writeFile(t, kit, "version/version.go", "package version\n\nvar Version = \"dev\"\n")
	initRepo(t, dir)
	writeFile(t, dir, "backend/go.mod", "module example.com/m\n\ngo 1.24\n\nrequire github.com/trick77/ship/kit v0.0.0\n\n"+
		"replace github.com/trick77/ship/kit => "+kit+"\n")
	writeFile(t, dir, "backend/cmd/x/main.go", "package main\n\nimport \"github.com/trick77/ship/kit/version\"\n\n"+
		"func main() { println(version.Version) }\n")
	writeFile(t, dir, "pkg/x.conf", "a=1\n")
	writeFile(t, dir, "pkg/post.sh", "echo installed\n")
	writeFile(t, dir, "pkg/message", "Enable it in rc.conf\n")
	docGit(t, dir, "add", "-A")
	docGit(t, dir, "commit", "-q", "-m", "base")
	c, err := config.Parse([]byte(cfg))
	if err != nil {
		t.Fatal(err)
	}
	return runner{root: dir, c: c}
}

func wantAssetsErr(t *testing.T, r runner, want string) {
	t.Helper()
	if err := r.assets(); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

func TestAssets_whenAllGood_thenPass(t *testing.T) {
	r := assetsFixture(t, assetsYAML)
	if err := r.assets(); err != nil {
		t.Fatal(err)
	}
	if left, err := filepath.Glob(filepath.Join(r.root, "backend", "x")); err != nil || len(left) > 0 {
		t.Fatalf("binary left in the tree: %v %v", left, err)
	}
}

func TestAssets_whenDeclaredFileNotTrackedRegular_thenFailNamesIt(t *testing.T) {
	for field, p := range map[string]string{
		"assets[0].files[0]: src ":         "pkg/x.conf",
		"assets[0].scripts: post-install ": "pkg/post.sh",
		"assets[0]: message ":              "pkg/message",
	} {
		t.Run(p, func(t *testing.T) {
			r := assetsFixture(t, assetsYAML)
			full := filepath.Join(r.root, p)
			docGit(t, r.root, "rm", "-q", "--cached", p)
			wantAssetsErr(t, r, field+p+" is not tracked")
			if err := os.Remove(full); err != nil {
				t.Fatal(err)
			}
			wantAssetsErr(t, r, field+p+" does not exist")
			writeFile(t, r.root, p+"/inner", "")
			docGit(t, r.root, "add", "-A")
			wantAssetsErr(t, r, field+p+" is not a regular file")
			if err := os.RemoveAll(full); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("../backend/go.mod", full); err != nil {
				t.Fatal(err)
			}
			docGit(t, r.root, "add", "-A")
			wantAssetsErr(t, r, field+p+" is not a regular file")
		})
	}
}

func TestAssets_whenVersionPackageNotImported_thenFail(t *testing.T) {
	r := assetsFixture(t, assetsYAML)
	writeFile(t, r.root, "backend/cmd/x/main.go", "package main\n\nfunc main() {}\n")
	wantAssetsErr(t, r, "assets[0]: main ./cmd/x does not import github.com/trick77/ship/kit/version: release stamps")
}

func TestAssets_whenMainIsLibrary_thenFail(t *testing.T) {
	r := assetsFixture(t, assetsYAML)
	writeFile(t, r.root, "backend/cmd/x/main.go", "package lib\n\nimport \"github.com/trick77/ship/kit/version\"\n\n"+
		"func V() string { return version.Version }\n")
	wantAssetsErr(t, r, "assets[0]: main ./cmd/x is package lib, not a main package: go build would write a library")
}

func TestAssets_whenMainMissing_thenGoListsReason(t *testing.T) {
	r := assetsFixture(t, strings.Replace(assetsYAML, "main: ./cmd/x", "main: ./cmd/gone", 1))
	wantAssetsErr(t, r, "assets[0]: go list -deps ./cmd/gone: exit status 1: ")
	if err := r.assets(); !strings.Contains(err.Error(), "directory not found") {
		t.Fatalf("go's reason not shown: %v", err)
	}
}

// The point of the step: go build ./... on the host does not see it.
func TestAssets_whenOnlyFreeBSDBroken_thenFailThoughGoBuildPasses(t *testing.T) {
	r := assetsFixture(t, assetsYAML)
	writeFile(t, r.root, "backend/cmd/x/bsd.go", "//go:build freebsd\n\npackage main\n\nvar broken int = \"x\"\n")
	if err := r.goIn("backend", "build", "./..."); err != nil {
		t.Fatalf("host build: %v", err)
	}
	wantAssetsErr(t, r, "assets[0]: go build ./cmd/x for freebsd/amd64: ")
}

func TestAssets_whenMainIsPattern_thenFail(t *testing.T) {
	r := assetsFixture(t, strings.Replace(assetsYAML, "main: ./cmd/x", "main: ./...", 1))
	wantAssetsErr(t, r, "assets[0]: main ./... is a pattern")
}

func TestAssets_whenNoGoSide_thenFail(t *testing.T) {
	dir, _ := uiOnlyFixture(t, "")
	_, assets, _ := strings.Cut(assetsYAML, "dir: backend\n")
	c, err := config.Parse([]byte("ui:\n  dir: .\n" + assets))
	if err != nil {
		t.Fatal(err)
	}
	wantAssetsErr(t, runner{root: dir, c: c}, "this repo has no Go side")
}

func TestAssets_whenDeclared_thenStepRightAfterGoBuildElseNone(t *testing.T) {
	names := func(cfg string) []string {
		c, err := config.Parse([]byte(cfg))
		if err != nil {
			t.Fatal(err)
		}
		steps, stop := gateSteps(&runner{root: t.TempDir(), c: c})
		defer stop()
		var out []string
		for _, s := range steps {
			out = append(out, s.name)
		}
		return out
	}
	without, with := names("go:\n  dir: backend\n"), names(assetsYAML)
	build := slices.Index(without, "go build")
	if build < 0 || slices.Contains(without, "assets") {
		t.Fatalf("steps without assets: %v", without)
	}
	if want := slices.Insert(slices.Clone(without), build+1, "assets"); !slices.Equal(with, want) {
		t.Fatalf("steps with assets:\n%v\nwant\n%v", with, want)
	}
}
