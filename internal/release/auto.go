package release

import (
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/trick77/ship/internal/config"
	"github.com/trick77/ship/internal/gitx"
)

// Auto is the bump that reads the commits since the previous tag: patch, unless a commit message carries a
// `Release: minor` or `Release: major` line (subject.Release). Nothing shipped since: no release.
const Auto = "auto"

// Shipped reports whether a change to path p reaches consumers, by the path alone: docs, tests and fixtures do not. A
// deny-list, so an unknown file releases rather than ships untagged. A doc may still be build input (shippedSince).
func Shipped(p string) bool {
	return !testOnly(p) && !strings.HasSuffix(p, ".md") && path.Base(p) != "LICENSE"
}

func testOnly(p string) bool {
	return strings.HasSuffix(p, "_test.go") || strings.HasPrefix(p, "testdata/") || strings.Contains(p, "/testdata/")
}

// UIInput reports whether p (repo-relative, as git spells it) lies in ui.dir or ui.embed: build input whatever its
// name, a UI imports its .md and images, the embed is the Go side's.
func UIInput(c *config.Config, p string) bool {
	u := c.UI
	return u != nil && (under(u.Dir, p) || u.Embed != "" && under(u.Embed, p))
}

// under reports whether p lies in dir, both repo-relative and clean; "." holds everything.
func under(dir, p string) bool {
	return dir == "." || p == dir || strings.HasPrefix(p, dir+"/")
}

// assetInput reports whether an asset names a file in dir (or dir itself, a file): it is packed as it is, whatever its
// name or place.
func assetInput(c *config.Config, dir string) bool {
	return slices.ContainsFunc(c.Assets, func(a config.Asset) bool {
		in := func(p string) bool { return p != "" && under(dir, p) }
		return in(a.Message) || slices.ContainsFunc(a.Files, func(f config.AssetFile) bool { return in(f.Src) }) ||
			slices.ContainsFunc(slices.Collect(maps.Values(a.Scripts)), in)
	})
}

// shippedSince reports whether a file consumers get changed between prev and HEAD, within paths (Scope; none: the
// whole repo). --no-renames: a shipped file moved into testdata/ is a deletion of a shipped path, which a rename
// would hide behind its new name. A doc ships as build input: in the UI (not one at the root, whose dir holds every
// README), or embedded by a Go file that ships. A mere mention, which makes check run whole, is none: some comment
// names README.md in every repo, and docs alone must not release. What an asset names ships, a doc or fixture too.
func shippedSince(root string, c *config.Config, prev string, paths []string) (bool, error) {
	files, err := gitx.GitZ(root, append([]string{"diff", "--name-only", "--no-renames", "-z", prev, "HEAD", "--"}, paths...)...)
	if err != nil {
		return false, err
	}
	var docs []string
	for _, f := range files {
		switch {
		case assetInput(c, f):
			return true, nil
		case testOnly(f):
		case Shipped(f), c.UI != nil && c.UI.Dir != "." && UIInput(c, f):
			return true, nil
		default:
			docs = append(docs, f)
		}
	}
	if len(docs) == 0 {
		return false, nil
	}
	by, err := gitx.EmbeddedBy(root, docs)
	return slices.ContainsFunc(by, Shipped), err
}

// shortSHA is a sha cut for messages.
func shortSHA(sha string) string { return sha[:min(12, len(sha))] }

// skipped prints why an auto release does nothing.
func skipped(why string, args ...any) error {
	fmt.Printf("ship: release auto SKIPPED: "+why+"\n", args...)
	return nil
}
