package release

import (
	"bytes"
	"debug/elf"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/trick77/ship/internal/config"
	"github.com/trick77/ship/internal/freebsdpkg"
	"github.com/trick77/ship/internal/gitx"
	"github.com/trick77/ship/internal/uibuild"
)

// builtAsset is one file to attach: its name on the release and its absolute path.
type builtAsset struct{ name, path string }

// buildAssets builds the assets of repo's release v into dir, a new temp dir the caller removes. Without assets it
// does nothing; on an error nothing is left behind.
func buildAssets(root string, c *config.Config, repo, head string, v Version) (dir string, built []builtAsset, err error) {
	if len(c.Assets) == 0 {
		return "", nil, nil
	}
	// By file name, not by name: an entry without one may resolve to another's. GitHub would refuse the second upload.
	seen := map[string]int{}
	for i, a := range c.Assets {
		file, err := a.FileName(repo)
		if err != nil {
			return "", nil, err
		}
		if first, ok := seen[file]; ok {
			return "", nil, fmt.Errorf("assets[%d] and assets[%d] are both %s: set another name", first, i, file)
		}
		seen[file] = i
	}
	mtime, err := commitTime(root, head)
	if err != nil {
		return "", nil, err
	}
	if c.UI != nil {
		if err := uibuild.CleanEmbed(root, c); err != nil {
			return "", nil, err
		}
		fmt.Printf("+ %s\n", c.UI.Build)
		cmd := uibuild.Command(root, c.UI)
		cmd.Env = uibuild.WithoutCredentials(cmd.Env)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return "", nil, fmt.Errorf("ui build: %w", err)
		}
	}

	tmp, err := os.MkdirTemp("", "ship-assets-")
	if err != nil {
		return "", nil, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(tmp)
		}
	}()
	// Absolute: go build runs in go.dir, a relative TMPDIR would point it elsewhere.
	if dir, err = filepath.Abs(tmp); err != nil {
		return "", nil, err
	}
	if _, in := gitx.Inside(root, dir); in {
		return "", nil, fmt.Errorf("temp dir %s is inside the repo: set TMPDIR outside it", dir)
	}
	bin := filepath.Join(dir, "bin")
	if err = os.Mkdir(bin, 0o750); err != nil {
		return "", nil, err
	}
	for i, a := range c.Assets {
		b, err := buildAsset(root, c, a, repo, dir, v, mtime)
		if err != nil {
			return "", nil, fmt.Errorf("assets[%d]: %w", i, err)
		}
		built = append(built, b)
	}
	if err = os.RemoveAll(bin); err != nil {
		return "", nil, err
	}
	return dir, built, nil
}

// buildAsset builds a's binary into dir/bin and packs it into dir.
func buildAsset(root string, c *config.Config, a config.Asset, repo, dir string, v Version, mtime time.Time) (builtAsset, error) {
	var none builtAsset
	name, err := a.PkgName(repo)
	if err != nil {
		return none, err
	}
	file, err := a.FileName(repo)
	if err != nil {
		return none, err
	}
	bin := filepath.Join(dir, "bin", name)
	args, env := a.GoBuild(v.String(), bin)
	fmt.Printf("+ %s go %s\n", strings.Join(env, " "), strings.Join(args, " "))
	cmd := exec.Command("go", args...) //nolint:gosec // go with ship's own arguments
	cmd.Dir, cmd.Env = filepath.Join(root, c.Go.Dir), uibuild.WithoutCredentials(gitx.CleanEnv(env...))
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return none, fmt.Errorf("go build %s: %w", a.Main, err)
	}

	read := func(p string) ([]byte, error) {
		return os.ReadFile(filepath.Join(root, p)) //nolint:gosec // a repo file ship.yaml names
	}
	content, err := os.ReadFile(bin) //nolint:gosec // ship's own temp file
	if err != nil {
		return none, err
	}
	// check refuses a library as main; a release by hand may have skipped check.
	if !bytes.HasPrefix(content, []byte(elf.ELFMAG)) {
		return none, fmt.Errorf("go build %s wrote no executable (no ELF file): is it a main package?", a.Main)
	}
	owner, _, _ := strings.Cut(repo, "/")
	p := freebsdpkg.Package{
		Name: name, Version: v.String(), Origin: "local/" + name, Comment: a.Comment, Desc: a.Desc,
		Maintainer: owner + "@users.noreply.github.com", WWW: "https://github.com/" + repo,
		Files:   []freebsdpkg.File{{Path: a.Bin, Mode: 0o755, Content: content}},
		Scripts: map[string]string{},
		ModTime: mtime,
	}
	for _, f := range a.Files {
		if content, err = read(f.Src); err != nil {
			return none, err
		}
		p.Files = append(p.Files, freebsdpkg.File{Path: f.Dst, Mode: f.Perm(), Content: content})
	}
	for k, src := range a.Scripts {
		if content, err = read(src); err != nil {
			return none, err
		}
		p.Scripts[k] = string(content)
	}
	if a.Message != "" {
		if content, err = read(a.Message); err != nil {
			return none, err
		}
		p.Message = string(content)
	}

	b := builtAsset{name: file, path: filepath.Join(dir, file)}
	size, err := writePkg(b.path, p)
	if err != nil {
		return none, err
	}
	fmt.Printf("ship: asset %s: %d bytes\n", file, size)
	return b, nil
}

// writePkg writes p to path and returns its size.
func writePkg(path string, p freebsdpkg.Package) (int64, error) {
	f, err := os.Create(path) //nolint:gosec // ship's own temp file
	if err != nil {
		return 0, err
	}
	if err := freebsdpkg.Write(f, p); err != nil {
		_ = f.Close()
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// assetNotes is the release notes' line on the attached files.
func assetNotes(assets []builtAsset) string {
	files := make([]string, len(assets))
	for i, a := range assets {
		files[i] = a.name + " (FreeBSD: pkg add)"
	}
	return "Release assets: " + strings.Join(files, ", ")
}

// publishAssets creates tag's GitHub release with the assets attached: a draft first, so nobody sees a release
// without its files (releases/latest/download would answer 404). relArgs is the gh release create without them, prefix
// the tag's (assetRecovery).
func publishAssets(root string, dry bool, tag, prefix, repo string, relArgs []string, assets []builtAsset, images bool) error {
	relArgs = append(relArgs, "--draft")
	for _, a := range assets {
		relArgs = append(relArgs, a.path)
	}
	err := run(root, dry, "gh", relArgs...)
	if err == nil {
		err = run(root, dry, "gh", publishArgs(tag, repo)...)
	}
	if err != nil {
		return fmt.Errorf("github release (tag %s exists, nothing published): %s: %w", tag,
			assetRecovery(tag, prefix, repo, images), err)
	}
	return nil
}

func publishArgs(tag, repo string) []string {
	return []string{"release", "edit", tag, "--repo", repo, "--draft=false", "--latest"}
}

// assetRecovery says how to finish the release of tag, one with assets. Never by a new gh release create: the files
// were in a temp dir of the run that died, only its draft may still hold them. The number is given back only without a
// tag prefix: vX.Y.Z may be a Go module's version the proxy already holds (recovery), a plain 1.2.3 never is one.
func assetRecovery(tag, prefix, repo string, images bool) string {
	then := ""
	if images {
		then = ", then the moving tags"
	}
	// After the next commit: Run refuses a HEAD that is tagged.
	otherwise := fmt.Sprintf("and, once a commit follows it, count on with a bump by hand (ship release "+
		"patch|minor|major, or the Release workflow): %s stays a tag without a release", tag)
	if prefix == "" {
		otherwise = fmt.Sprintf("give the number back (gh api -X DELETE repos/%s/git/refs/tags/%s) and rerun", repo, tag)
	}
	return fmt.Sprintf("if its draft holds the assets, publish it: gh %s%s; otherwise delete the draft "+
		"(gh release delete %s --repo %s --yes), %s",
		strings.Join(publishArgs(tag, repo), " "), then, tag, repo, otherwise)
}

// commitTime is head's commit time: what is built from the same commit gets the same dates, never the clock's.
func commitTime(root, head string) (time.Time, error) {
	ct, err := gitx.Git(root, "log", "-1", "--format=%ct", head)
	if err != nil {
		return time.Time{}, err
	}
	sec, err := strconv.ParseInt(ct, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("commit time %q: %w", ct, err)
	}
	return time.Unix(sec, 0).UTC(), nil
}
