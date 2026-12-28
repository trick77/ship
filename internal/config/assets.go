package config

import (
	"fmt"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// KindFreeBSDPkg is the one asset kind so far.
const KindFreeBSDPkg = "freebsd-pkg"

// Asset is one file release builds and attaches to the GitHub release: a FreeBSD package around one Go binary.
type Asset struct {
	// Kind says what is built; required, so a later kind never changes what an existing entry means.
	Kind string `yaml:"kind"`
	// Name is the package's name; empty = the repo's, which Parse does not know (PkgName).
	Name string `yaml:"name"`
	// Comment is pkg's one-line summary.
	Comment string `yaml:"comment"`
	// Desc is pkg's longer description, lines allowed; default Comment.
	Desc string `yaml:"desc"`
	// Main is the Go main package, relative to go.dir and spelled as go build takes it (./cmd/x).
	Main string `yaml:"main"`
	// Bin is the absolute path the binary is installed at, mode 0755.
	Bin string `yaml:"bin"`
	// Files are installed beside the binary.
	Files []AssetFile `yaml:"files"`
	// Scripts maps pkg's install hooks (pre-install, post-install, pre-deinstall, post-deinstall) to repo-relative
	// shell scripts, cleaned.
	Scripts map[string]string `yaml:"scripts"`
	// Message is the repo-relative file with the text pkg shows after the install, cleaned; empty = none.
	Message string `yaml:"message"`
}

// AssetFile is one file of the repo an asset installs.
type AssetFile struct {
	// Src is relative to the repo root, cleaned.
	Src string `yaml:"src"`
	// Dst is the absolute path on the target.
	Dst string `yaml:"dst"`
	// Mode is octal with its leading 0, default "0644". A string: yaml reads a number as written, 755 must not pass
	// for 0755.
	Mode string `yaml:"mode"`
}

var (
	pkgName   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	assetMode = regexp.MustCompile(`^0[0-7]{3}$`)
	// assetScripts are the hooks an asset may name, in the order pkg runs them.
	assetScripts = []string{"pre-install", "post-install", "pre-deinstall", "post-deinstall"}
)

// Perm is Mode as file permission bits (validated by Parse).
func (f AssetFile) Perm() fs.FileMode {
	m, _ := strconv.ParseUint(f.Mode, 8, 32)
	return fs.FileMode(m) & fs.ModePerm
}

// PkgName is the package's name: Name, else the lower-cased last element of repo ("owner/Name"); an error when that
// default is not a valid name, name: must be set then.
func (a Asset) PkgName(repo string) (string, error) {
	if a.Name != "" {
		return a.Name, nil
	}
	n := strings.ToLower(repo[strings.LastIndex(repo, "/")+1:])
	if !pkgName.MatchString(n) {
		return "", fmt.Errorf("%s: assets: no package name from repo %q, set name", File, repo)
	}
	return n, nil
}

// FileName is the release asset's file name, without the version: releases/latest/download/<it> stays stable.
func (a Asset) FileName(repo string) (string, error) {
	n, err := a.PkgName(repo)
	if err != nil {
		return "", err
	}
	return n + "-freebsd-amd64.pkg", nil
}

// VersionPkg is the package whose Version the build stamps.
const VersionPkg = "github.com/trick77/ship/kit/version"

// GoBuild is the go build of the asset's binary into out, run in go.dir: args after "go", and the environment to add.
// version lands in kit's version.Version, as the family's images set it. check runs the same build (version 0.0.0),
// so a push that breaks it fails before the release.
func (a Asset) GoBuild(version, out string) (args, env []string) {
	return []string{"build", "-trimpath", "-ldflags", "-s -w -X " + VersionPkg + ".Version=" + version, "-o", out, a.Main},
		[]string{"GOOS=freebsd", "GOARCH=amd64", "CGO_ENABLED=0"}
}

// defaultAssets fills the assets' defaults and cleans their repo paths like allow.path; one outside the repo fails
// here, quoted as written.
func (c *Config) defaultAssets() error {
	for i := range c.Assets {
		a := &c.Assets[i]
		if a.Desc == "" {
			a.Desc = a.Comment
		}
		for j := range a.Files {
			f := &a.Files[j]
			if f.Mode == "" {
				f.Mode = "0644"
			}
			if !inRepo(f.Src) {
				return fmt.Errorf("%s: assets[%d].files[%d]: src %q is not a path inside the repo", File, i, j, f.Src)
			}
			f.Src, _ = CleanDir(f.Src)
		}
		// Sorted: the same entry is named on every run.
		for _, k := range slices.Sorted(maps.Keys(a.Scripts)) {
			if !inRepo(a.Scripts[k]) {
				return fmt.Errorf("%s: assets[%d].scripts: %s %q is not a path inside the repo", File, i, k, a.Scripts[k])
			}
			a.Scripts[k], _ = CleanDir(a.Scripts[k])
		}
		if a.Message != "" {
			if !inRepo(a.Message) {
				return fmt.Errorf("%s: assets[%d]: message %q is not a path inside the repo", File, i, a.Message)
			}
			a.Message, _ = CleanDir(a.Message)
		}
	}
	return nil
}

// validateAssets checks what ship.yaml alone can tell; whether the files exist and the repo has Go is check's. The
// repo paths are checked by defaultAssets, before they are cleaned.
func (c *Config) validateAssets() error {
	seen := map[[2]string]bool{}
	for i, a := range c.Assets {
		if err := a.validate(); err != nil {
			return fmt.Errorf("%s: assets[%d]%w", File, i, err)
		}
		k := [2]string{a.Kind, a.Name}
		if seen[k] {
			return fmt.Errorf("%s: assets[%d]: %s with name %q listed twice", File, i, a.Kind, a.Name)
		}
		seen[k] = true
	}
	return nil
}

// validate checks one asset. Its errors continue "assets[i]": they start with ": " or the list they are about.
func (a Asset) validate() error {
	switch {
	case a.Kind != KindFreeBSDPkg:
		return fmt.Errorf(": kind %q, want %s", a.Kind, KindFreeBSDPkg)
	case a.Name != "" && !pkgName.MatchString(a.Name):
		return fmt.Errorf(": name %q, want lower-case letters, digits, . _ or -, a letter or digit first", a.Name)
	// plainLine trims: a block scalar's trailing newline would land in the manifest.
	case a.Comment == "" || a.Comment != strings.TrimSpace(a.Comment) || !plainLine(a.Comment):
		return fmt.Errorf(": comment %q, want one plain line, no space around it", a.Comment)
	case strings.ContainsFunc(a.Desc, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }):
		return fmt.Errorf(": desc %q, want no control characters but newline and tab", a.Desc)
	case !mainPackage(a.Main):
		return fmt.Errorf(": main %q, want a Go package below go.dir like ./cmd/x", a.Main)
	case !installPath(a.Bin):
		return fmt.Errorf(": bin %q, want a clean absolute path like /usr/local/sbin/x", a.Bin)
	}
	dsts := map[string]bool{a.Bin: true}
	for j, f := range a.Files {
		switch {
		case !installPath(f.Dst):
			return fmt.Errorf(".files[%d]: dst %q, want a clean absolute path like /usr/local/etc/x", j, f.Dst)
		case dsts[f.Dst]:
			return fmt.Errorf(".files[%d]: dst %q listed twice (bin counts)", j, f.Dst)
		case !assetMode.MatchString(f.Mode):
			return fmt.Errorf(".files[%d]: mode %q, want four octal digits like \"0644\"", j, f.Mode)
		}
		dsts[f.Dst] = true
	}
	for _, k := range slices.Sorted(maps.Keys(a.Scripts)) {
		if !slices.Contains(assetScripts, k) {
			return fmt.Errorf(".scripts: %q, want one of %s", k, strings.Join(assetScripts, ", "))
		}
	}
	return nil
}

// mainPackage reports whether p names a package at or below go.dir, with the ./ go build needs to not take it for an
// import path.
func mainPackage(p string) bool {
	_, out := CleanDir(p)
	return strings.HasPrefix(p, "./") && !out &&
		!strings.ContainsFunc(p, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
}

// installPath reports whether p is an absolute path in its one clean spelling: two spellings of a path would pass
// as two destinations. A clean absolute path has no .. element.
func installPath(p string) bool {
	return path.IsAbs(p) && p != "/" && path.Clean(p) == p && !strings.ContainsFunc(p, unicode.IsControl)
}
