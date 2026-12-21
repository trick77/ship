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
	return &n, d, nil
}

// scope is the pathspecs a release covers, nil for the whole repo: its module dir minus the go.modules below it, each
// released on its own (kit's release ignores kit/auth/, the root's every one, wherever go.dir is). The root's own
// scope stays the whole repo (ui/, Containerfile, workflows ship too), only the modules' dirs cut out; with images
// of its own nothing is cut out, a build context may copy any dir. A module's images see its dir and their
// Containerfiles only: what else their context copies rebuilds them with the module's next change. go.modules, not
// the go.mod files in the tree: check fails a nested module not listed, and a testdata fixture's go.mod is no module
// of its own.
func scope(c *config.Config, dir string) []string {
	if dir == "" && len(c.Images) > 0 {
		return nil
	}
	paths := []string{"."}
	if dir != "" {
		paths = []string{dir}
		for _, im := range c.Images {
			if f := path.Clean(im.Containerfile); !strings.HasPrefix(f, dir+"/") && !slices.Contains(paths, f) {
				paths = append(paths, f)
			}
		}
	}
	for _, m := range c.Go.Modules {
		if dir == "" || strings.HasPrefix(m, dir+"/") {
			paths = append(paths, ":(exclude)"+m)
		}
	}
	if len(paths) == 1 && dir == "" {
		return nil
	}
	return paths
}
