// Package uibuild is the UI build check and release share: the gated build and the shipped one start from the same
// emptied ui.embed and run the same command.
package uibuild

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/trick77/ship/internal/config"
	"github.com/trick77/ship/internal/gitx"
)

// CleanEmbed empties ui.embed but for .gitkeep (which keeps the dir, and go:embed's pattern, in a fresh clone):
// a file an older build left there would otherwise ship in the binary. Refused: a dir outside the repo (symlinks
// resolved), the root, one holding the UI or Go sources, or tracked files other than .gitkeep.
func CleanEmbed(root string, c *config.Config) error {
	if c.UI == nil || c.UI.Embed == "" {
		fmt.Println("(none)")
		return nil
	}
	e := c.UI.Embed
	dir := filepath.Join(root, e)
	rel, ok := gitx.Inside(root, dir)
	if !ok || rel == "." {
		return fmt.Errorf("ui.embed %s: not a directory inside the repo", e)
	}
	for _, src := range []string{c.UI.Dir, c.Go.Dir} {
		if _, in := gitx.Inside(dir, filepath.Join(root, src)); in {
			return fmt.Errorf("ui.embed %s holds sources (%s): it would be emptied", e, src)
		}
	}
	tracked, err := gitx.GitZ(root, "ls-files", "-z", "--", rel)
	if err != nil {
		return err
	}
	// Its own alone: the emptying below takes a subdirectory whole.
	tracked = slices.DeleteFunc(tracked, func(f string) bool { return f == path.Join(rel, ".gitkeep") })
	if len(tracked) > 0 {
		return fmt.Errorf("ui.embed %s holds tracked files, only %s/.gitkeep may be: %v", e, e, tracked)
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, en := range entries {
		if en.Name() == ".gitkeep" {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, en.Name())); err != nil {
			return err
		}
	}
	fmt.Printf("ship: emptied %s\n", e)
	return nil
}

// Command is ui.build in ui.dir, its output left to the caller to wire. -e: a multi-line one fails at its first
// failing line, not only at the last.
func Command(root string, u *config.UI) *exec.Cmd {
	cmd := exec.Command("sh", "-e", "-c", u.Build) //nolint:gosec // runs the repo's own ship.yaml command, by design
	cmd.Dir = filepath.Join(root, u.Dir)
	cmd.Stdin = nil
	cmd.Env = gitx.CleanEnv()
	return cmd
}

// ghTokens are the variables gh takes a token from.
var ghTokens = []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}

// WithoutCredentials is env without the release job's credentials: gh's tokens and every ACTIONS_ variable (the OIDC
// request token cosign signs with, the runtime and cache tokens). For the builds a release runs: npm ci runs every
// dependency's lifecycle scripts, and none of them may tag, release or sign.
func WithoutCredentials(env []string) []string {
	var out []string
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); !slices.Contains(ghTokens, k) && !strings.HasPrefix(k, "ACTIONS_") {
			out = append(out, kv)
		}
	}
	return out
}
