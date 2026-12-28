package check

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/trick77/ship/internal/config"
	"github.com/trick77/ship/internal/gitx"
)

// assets checks what release needs to build ship.yaml's assets: a push that breaks one fails here, not at the release.
func (r runner) assets() error {
	if !r.c.HasGo(r.root) {
		return errors.New("assets: a FreeBSD package needs a Go main package: this repo has no Go side")
	}
	for i, a := range r.c.Assets {
		if err := r.asset(a); err != nil {
			return fmt.Errorf("assets[%d]%w", i, err)
		}
		fmt.Printf("ship: asset %s: builds for freebsd/amd64\n", a.Main)
	}
	return nil
}

// asset checks one asset. Its errors continue "assets[i]", as config's do.
func (r runner) asset(a config.Asset) error {
	for j, f := range a.Files {
		if err := r.trackedFile(f.Src); err != nil {
			return fmt.Errorf(".files[%d]: src %w", j, err)
		}
	}
	// Sorted: the same entry is named on every run.
	for _, k := range slices.Sorted(maps.Keys(a.Scripts)) {
		if err := r.trackedFile(a.Scripts[k]); err != nil {
			return fmt.Errorf(".scripts: %s %w", k, err)
		}
	}
	if a.Message != "" {
		if err := r.trackedFile(a.Message); err != nil {
			return fmt.Errorf(": message %w", err)
		}
	}
	// go build takes a pattern too, and with several packages -o means a directory.
	if strings.Contains(a.Main, "...") {
		return fmt.Errorf(": main %s is a pattern, want one package like ./cmd/x", a.Main)
	}
	args, env := a.GoBuild("0.0.0", os.DevNull)
	dir := filepath.Join(r.root, r.c.Go.Dir)
	// The build's own env: the import may sit in a file of another platform.
	list := exec.Command("go", "list", "-deps", "-f", "{{.Name}} {{.ImportPath}}", a.Main) //nolint:gosec // go with the repo's own ship.yaml main
	list.Dir, list.Env = dir, gitx.CleanEnv(env...)
	var stderr bytes.Buffer
	list.Stderr = &stderr
	out, err := list.Output()
	if err != nil {
		return fmt.Errorf(": go list -deps %s: %w: %s", a.Main, err, strings.TrimSpace(stderr.String()))
	}
	deps := strings.Split(strings.TrimSpace(string(out)), "\n")
	// -deps lists a package after all it imports: main is the last one. go build -o takes a library without a word.
	if name, _, _ := strings.Cut(deps[len(deps)-1], " "); name != "main" {
		return fmt.Errorf(": main %s is package %s, not a main package: go build would write a library", a.Main, name)
	}
	if !slices.ContainsFunc(deps, func(d string) bool { return strings.HasSuffix(d, " "+config.VersionPkg) }) {
		return fmt.Errorf(": main %s does not import %s: release stamps the version there (-X), the linker ignores it "+
			"silently otherwise", a.Main, config.VersionPkg)
	}
	if err := r.run(dir, env, "go", args...); err != nil {
		return fmt.Errorf(": go build %s for freebsd/amd64: %w", a.Main, err)
	}
	return nil
}

// trackedFile fails unless p (repo-relative) is a regular file git tracks: release packs a clean checkout, where an
// untracked file is missing.
func (r runner) trackedFile(p string) error {
	fi, err := os.Lstat(filepath.Join(r.root, p))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%s does not exist", p)
	case err != nil:
		return err
	case !fi.Mode().IsRegular():
		return fmt.Errorf("%s is not a regular file", p)
	}
	// literal: a * in a name is no glob.
	tracked, err := gitx.GitZ(r.root, "ls-files", "-z", "--", ":(literal)"+p)
	if err != nil {
		return err
	}
	if len(tracked) == 0 {
		return fmt.Errorf("%s is not tracked by git: release builds from a checkout without it, git add it", p)
	}
	return nil
}
