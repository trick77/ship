package release

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/trick77/ship/internal/config"
)

// nested is c narrowed to the Go module at dir (-dir): tags <dir>/<tag_prefix>X.Y.Z, go build in dir, only the
// images naming it (images module), no UI (the repo's). dir is repo-relative, cleaned; empty or "." is the repo
// itself, its own images only.
func nested(c *config.Config, dir string) (*config.Config, string, error) {
	d, escapes := config.CleanDir(dir)
	if dir == "" || d == "." {
		n := *c
		n.Images = c.ImagesOf("")
		return &n, "", nil
	}
	if escapes {
		return nil, "", fmt.Errorf("-dir %s: want a dir inside the repo", dir)
	}
	// Go resolves a nested module's version only from <dir>/vX.Y.Z: any other prefix tags a version go get never sees.
	if c.TagPrefix != "v" {
		return nil, "", fmt.Errorf("-dir %s: a nested Go module's tags are %s/vX.Y.Z, set tag_prefix: v", dir, d)
	}
	n := *c
	n.TagPrefix, n.Images, n.UI, n.Go.Dir = d+"/"+c.TagPrefix, c.ImagesOf(d), nil, d
	n.Assets = nil // the repo's own release attaches them
	return &n, d, nil
}

// Scope is the pathspecs the release of dir ("" the repo's own, else one of go.modules) covers, nil for the whole
// repo; check reads the branch's `Release:` lines by it too, so both judge the same commits. A module's: its dir
// minus the go.modules below it, each released on its own (kit's release ignores kit/auth/, the root's every one,
// wherever go.dir is). The root's own scope stays the whole repo (ui/, Containerfile, workflows ship too), only the modules' dirs cut out; with images
// of its own nothing is cut out, a build context may copy any dir. A module's images see its dir and their
// Containerfiles only: what else their context copies rebuilds them with the module's next change. go.modules, not
// the go.mod files in the tree: check fails a nested module not listed, and a testdata fixture's go.mod is no module
// of its own. A module holding a file an asset names is not cut out of the root's scope, all of it: git applies
// excludes last, no pathspec brings one file back.
func Scope(c *config.Config, dir string) []string {
	images := c.ImagesOf(dir)
	if dir == "" && len(images) > 0 {
		return nil
	}
	paths := []string{"."}
	if dir != "" {
		paths = []string{dir}
		for _, im := range images {
			if f := path.Clean(im.Containerfile); !strings.HasPrefix(f, dir+"/") && !slices.Contains(paths, f) {
				paths = append(paths, f)
			}
		}
	}
	for _, m := range c.Go.Modules {
		if dir == "" && !assetInput(c, m) || dir != "" && strings.HasPrefix(m, dir+"/") {
			paths = append(paths, ":(exclude)"+m)
		}
	}
	if len(paths) == 1 && dir == "" {
		return nil
	}
	return paths
}
