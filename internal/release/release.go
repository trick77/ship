// Package release cuts a version: the next semver tag claimed, images built and pushed (OCI labels, SBOM,
// provenance), scanned (trivy) and signed (cosign, keyless), the GitHub release, then the moving image tags.
//
// Creating the tag is atomic, so it claims the version against a concurrent release; a failed build deletes it
// again, so no orphan tag burns a number (the next version derives from the newest tag on origin). :latest and
// friends move only once the release exists. Tag and release go through the GitHub API (gh): no git push
// credentials needed.
package release

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/trick77/ship/internal/config"
	"github.com/trick77/ship/internal/gitx"
	"github.com/trick77/ship/internal/subject"
)

// Options are the release flags.
type Options struct {
	Bump string // patch, minor, major or Auto
	// Cache is passed to buildx as cache backend type, e.g. "gha" in GitHub Actions; empty = no cache flags.
	Cache  string
	DryRun bool
	// Dir is a nested Go module's repo-relative dir: tags <Dir>/<tag_prefix>X.Y.Z, only its changes count, only
	// the images naming it (images module). Empty: the repo itself.
	Dir string
	// Images asks whether the release of Dir builds images (true or false on stdout) and releases nothing: the
	// Release workflow sets up docker only then.
	Images bool
}

// BuildsImages reports whether the release of dir (Options.Dir) builds any image.
func BuildsImages(c *config.Config, dir string) (bool, error) {
	n, _, err := nested(c, dir)
	if err != nil {
		return false, err
	}
	return len(n.Images) > 0, nil
}

// Version is a semver triple.
type Version struct{ Major, Minor, Patch int }

func (v Version) String() string { return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch) }

var semver = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)$`)

// Latest returns the highest semver tag carrying exactly prefix ("" for the family's plain 1.2.3), 0.0.0 when none.
func Latest(tags []string, prefix string) Version {
	var best Version
	for _, t := range tags {
		rest, ok := strings.CutPrefix(strings.TrimSpace(t), prefix)
		if !ok {
			continue
		}
		m := semver.FindStringSubmatch(rest)
		if m == nil {
			continue
		}
		v := Version{atoi(m[1]), atoi(m[2]), atoi(m[3])}
		if less(best, v) {
			best = v
		}
	}
	return best
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

func less(a, b Version) bool {
	return cmp.Or(cmp.Compare(a.Major, b.Major), cmp.Compare(a.Minor, b.Minor), cmp.Compare(a.Patch, b.Patch)) < 0
}

// Next bumps v.
func Next(v Version, bump string) (Version, error) {
	switch bump {
	case "patch":
		return Version{v.Major, v.Minor, v.Patch + 1}, nil
	case "minor":
		return Version{v.Major, v.Minor + 1, 0}, nil
	case "major":
		return Version{v.Major + 1, 0, 0}, nil
	}
	return v, fmt.Errorf("bump %q: want patch, minor or major", bump)
}

// Fixed returns the tags that name exactly this build: version and short sha. Pushed with the build.
func Fixed(image string, v Version, short string) []string {
	return []string{fmt.Sprintf("%s:%s", image, v), fmt.Sprintf("%s:%s", image, short)}
}

// Moving returns the tags that follow the newest release: major.minor, major, latest. Set only after the git tag and
// the GitHub release exist, so a failed release never leaves :latest pointing at a version that was never released.
func Moving(image string, v Version) []string {
	return []string{
		fmt.Sprintf("%s:%d.%d", image, v.Major, v.Minor),
		fmt.Sprintf("%s:%d", image, v.Major),
		image + ":latest",
	}
}

// Run releases HEAD. HEAD must be origin/<base> and the tree clean: a release is what master holds, nothing local.
func Run(root string, c *config.Config, o Options) (err error) {
	c, dir, err := nested(c, o.Dir)
	if err != nil {
		return err
	}
	// ghcr images are built on GitHub-hosted runners only, never on a laptop or a self-hosted runner. An accident
	// guard, not a security boundary: anyone can export RUNNER_ENVIRONMENT. Checked before anything, the tag claim
	// included.
	if len(c.Images) > 0 && !o.DryRun && os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" {
		return fmt.Errorf("images are built on GitHub-hosted runners only: run the repo's Release workflow (or -dry-run here)")
	}
	// The branch only: tags come from ls-remote, and fetching them would fail on a local tag that differs from origin.
	// The refspec explicit, as check's fetch: a single-branch clone's config would leave origin/<base> stale.
	spec := "+refs/heads/" + c.Base + ":refs/remotes/origin/" + c.Base
	if _, err := gitx.Git(root, "fetch", "-q", "--no-tags", "origin", spec); err != nil {
		return err
	}
	head, err := gitx.Head(root)
	if err != nil {
		return err
	}
	tip, err := gitx.Git(root, "rev-parse", "origin/"+c.Base)
	if err != nil {
		return err
	}
	if head != tip && o.Bump == Auto {
		// Behind: a newer push is on its way, and its own run releases this commit with it. Ahead or diverged is
		// local work, refused below as for any bump.
		if _, err := gitx.Git(root, "merge-base", "--is-ancestor", head, tip); err == nil {
			return skipped("HEAD %s is behind origin/%s %s, whose run releases both", shortSHA(head), c.Base, shortSHA(tip))
		}
	}
	if head != tip {
		return fmt.Errorf("HEAD %s is not origin/%s %s: release only what %s holds", head[:12], c.Base, tip[:12], c.Base)
	}
	if dirty, err := gitx.Dirty(root); err != nil {
		return err
	} else if dirty != "" {
		return fmt.Errorf("uncommitted changes:\n%s", dirty)
	}
	// CI releases every module on each push, one not merged yet included.
	if dir != "" && !fileExists(filepath.Join(root, dir, "go.mod")) {
		if o.Bump == Auto {
			return skipped("no module at %s", dir)
		}
		return fmt.Errorf("-dir %s: no go.mod there", dir)
	}
	paths := Scope(c, dir)
	// Tags as origin has them: a local-only or since-deleted tag must neither burn a number nor block a release.
	tags, atHead, tagCommit, err := remoteTags(root, head)
	if err != nil {
		return err
	}
	// A release that died after its tag (GitHub release or moving tags failed) must be finished, not skipped: a
	// rerun would otherwise move on to the next version and leave this one half done for good.
	if v := Latest(atHead, c.TagPrefix); v != (Version{}) {
		t := c.TagPrefix + v.String()
		// Two dispatches for one commit (dependabot.release, two bumps landing together): the second has nothing left
		// to do. With images the GitHub release alone proves nothing, the moving tags come after it: they must be on
		// this version too. A newer release cannot have moved them on: HEAD is origin/<base>'s tip here (auto behind it
		// ended above), so its tag is the highest of this prefix.
		if o.Bump == Auto {
			// A failed lookup is a no: the error below stands.
			if ok, err := complete(root, c, v); err != nil {
				fmt.Fprintln(os.Stderr, "ship:", err)
			} else if ok {
				return skipped("HEAD %s is already released as %s", shortSHA(head), t)
			}
		}
		return fmt.Errorf("HEAD is already tagged %s on origin: nothing new to release. If that release is "+
			"incomplete: %s", t, recovery(t, c.TagPrefix, dir, len(c.Images) > 0, len(c.Assets) > 0))
	}
	prev := Latest(tags, c.TagPrefix)
	prevCommit := tagCommit[c.TagPrefix+prev.String()]
	bump, releaseNotes := o.Bump, []string(nil)
	if o.Bump == Auto && prevCommit == "" {
		// The repo's first tag is cut by hand: without one, auto cannot tell a first release from tags it does not
		// see (another prefix, history from before ship). A nested module's prefix is its dir, no such doubt; it
		// arrives by a merge and no go get resolves it until tagged, so its first auto run cuts 0.1.0.
		if dir == "" {
			return fmt.Errorf("release auto needs a previous tag on origin: cut the first one by hand")
		}
		bump = "minor"
	}
	if o.Bump == Auto && prevCommit != "" {
		if shipped, err := shippedSince(root, c, prevCommit, paths); err != nil {
			return err
		} else if !shipped {
			return skipped("only docs, tests or fixtures changed since %s", shortSHA(prevCommit))
		}
	}
	// A run killed after its tag (a timeout, a cancel) gives no number back: counting on from that tag would drop its
	// version, commits and Release-note lines unseen. By hand is the way past it, for a last tag from before ship too.
	if prevCommit != "" {
		t := c.TagPrefix + prev.String()
		ok, err := published(root, t)
		switch {
		case err != nil && o.Bump == Auto:
			return fmt.Errorf("release auto (nothing tagged): cannot tell whether %s was released: %w", t, err)
		case err != nil:
			fmt.Printf("ship: warning: cannot tell whether %s was released: %v\n", t, err)
		case !ok && o.Bump == Auto:
			return fmt.Errorf("release auto (nothing tagged): the last tag %s has no published GitHub release, its "+
				"run died or it is a draft: %s. Or count on from it with a bump by hand (patch, minor, major)", t,
				recovery(t, c.TagPrefix, dir, len(c.Images) > 0, len(c.Assets) > 0))
		case !ok:
			fmt.Printf("ship: warning: the last tag %s has no published GitHub release, its commits are in no notes\n", t)
		}
	}
	// The Release-note lines go into every release, a bump by hand included: the fallback for a failed auto run
	// must not drop the breaking change's note. Their errors stop auto only; a bump by hand is the way past them.
	if prevCommit != "" {
		messages, err := gitx.Messages(root, prevCommit+"..HEAD", paths...)
		if err != nil && o.Bump == Auto {
			return err
		}
		asked, n, err := subject.Release(messages)
		if err != nil && o.Bump == Auto {
			// The root by its Release workflow: with images, nowhere else releases it.
			how := "the repo's Release workflow with bump minor or major"
			if dir != "" {
				how = "ship release minor|major -dir " + dir
			}
			return fmt.Errorf("release auto (nothing tagged; release by hand: %s): %w", how, err)
		}
		releaseNotes = n
		if o.Bump == Auto {
			bump = asked
		}
	}
	next, err := Next(prev, bump)
	if err != nil {
		return err
	}
	tag := c.TagPrefix + next.String()
	repo, err := repoSlug(root)
	if err != nil {
		return err
	}
	short := head[:7]
	label := bump
	if o.Bump == Auto {
		label = Auto + ": " + bump
	}
	fmt.Printf("ship: release %s -> %s (%s) at %s\n", prev, next, label, short)

	// Without images nothing below compiles the code, and a Go module tag is permanent once the proxy has it: build
	// before the tag, in a dry run too (no side effects, -o: no binary left in the tree). With images the build is
	// the image's. With a UI it is skipped: a go:embed of the UI's build output needs node, which the Release
	// workflow sets up only for an asset.
	if len(c.Images) == 0 && c.UI == nil {
		if err := run(filepath.Join(root, c.Go.Dir), false, "go", "build", "-o", os.DevNull, "./..."); err != nil {
			return fmt.Errorf("go build (nothing tagged): %w", err)
		}
	}

	// Before the tag too, so a broken one costs no number; in a dry run it is what there is to look at.
	assetDir, assets, err := buildAssets(root, c, repo, head, next)
	if err != nil {
		return fmt.Errorf("release assets (nothing tagged): %w", err)
	}
	keepAssets := false
	defer func() {
		if assetDir != "" && !keepAssets {
			_ = os.RemoveAll(assetDir)
		}
	}()

	// The tag first: creating a ref is atomic, so it claims the version. A second release racing for the same
	// number fails here, before it could push its build over this version's image. A failed build gives the
	// number back by deleting the tag again.
	tagAPI := "repos/" + repo + "/git/refs"
	if err := run(root, o.DryRun, "gh", "api", tagAPI, "-f", "ref=refs/tags/"+tag, "-f", "sha="+head); err != nil {
		return fmt.Errorf("claim tag %s (taken by a concurrent release?): %w", tag, err)
	}
	unclaim := func(cause error) error {
		if err := run(root, o.DryRun, "gh", "api", "-X", "DELETE", tagAPI+"/tags/"+tag); err != nil {
			return fmt.Errorf("%w; deleting tag %s failed too, delete it by hand: %w", cause, tag, err)
		}
		return cause
	}

	var images, names, refs, labels []string
	var platforms [][]string // per ref: the platforms its index holds
	var meta string          // buildx metadata files, outside the tree
	var payload string       // composeLabel's value, "" for no such label
	if len(c.Images) > 0 {
		if labels, err = ociLabels(root, head, repo, next); err != nil {
			return unclaim(err)
		}
		if payload, err = composePayload(root, head, repo); err != nil {
			return unclaim(err)
		}
		if meta, err = os.MkdirTemp("", "ship-release-"); err != nil {
			return unclaim(err)
		}
		defer func() { _ = os.RemoveAll(meta) }()
		// Absolute: a relative TMPDIR would point docker (run in root) elsewhere, and a relative -v source is a
		// named volume to it.
		if meta, err = filepath.Abs(meta); err != nil {
			return unclaim(err)
		}
	}
	// On every exit from here on: after a red scan or signature the fix's build starts warm too.
	var exports []cacheExport
	defer func() {
		// The step's timeout or a cancel may cut the export: the error, with its command to finish by hand, must be in
		// the log by then. main prints it again as the last line.
		if err != nil && len(exports) > 0 {
			fmt.Fprintln(os.Stderr, "ship: release failed, exporting the build cache first:", err)
		}
		exportCaches(root, o.DryRun, exports)
	}()
	for i, im := range c.Images {
		name := imageName(repo, im)
		// SBOM and max provenance go into the pushed index as attestations; the metadata file yields the digest the
		// scan and the signature pin, never a tag someone could move in between.
		metaFile := filepath.Join(meta, strconv.Itoa(i)+".json")
		args := []string{"buildx", "build", "--push",
			"--platform", strings.Join(im.Platforms, ","),
			"--build-arg", "VERSION=" + next.String(),
			"--sbom=true", "--provenance=mode=max",
			"--metadata-file", metaFile,
			"-f", im.Containerfile}
		for _, l := range labels {
			args = append(args, "--label", l)
		}
		args = append(args, "--label", imageLabel+"="+name)
		if payload != "" {
			args = append(args, "--label", composeLabel+"="+payload)
		}
		if im.Target != "" {
			args = append(args, "--target", im.Target)
		}
		if o.Cache != "" {
			// No --cache-to: scan, signature and release would wait for the export, exportCaches does it after them.
			args = append(args, "--cache-from", cacheRef(name, o.Cache))
		}
		for _, t := range Fixed(name, next, short) {
			args = append(args, "-t", t)
		}
		args = append(args, im.Context)
		if err := run(root, o.DryRun, "docker", args...); err != nil {
			return unclaim(fmt.Errorf("image %s: %w", name, err))
		}
		if o.Cache != "" {
			exports = append(exports, cacheExport{name, cacheExportArgs(im, name, o.Cache, next)})
		}
		ref, err := digestRef(name, metaFile, o.DryRun)
		if err != nil {
			return unclaim(err)
		}
		images = append(images, fmt.Sprintf("`%s:%s`", name, next))
		names, refs, platforms = append(names, name), append(refs, ref), append(platforms, im.Platforms)
	}
	// Every image scanned before any is signed: a signature vouches for a version that is released. A failed scan
	// or signature gives the number back; the pushed fixed tags stay until the rerun overwrites them, the moving
	// ones never point there. trivy scans one platform of an index: every one built is scanned.
	var accepted []string // release notes lines: the job log expires, the release stays
	for i, ref := range refs {
		ignoreFile := ""
		if accept := c.Images[i].Accept; len(accept) > 0 {
			ignoreFile = filepath.Join(meta, strconv.Itoa(i)+".trivyignore.yaml") // absolute, as meta
			for _, a := range accept {
				finding := a.ID
				if a.Path != "" {
					finding += " (" + a.Path + ")"
				}
				why := strings.TrimSpace(a.Why)
				fmt.Printf("ship: %s: scan accepts %s: %s\n", names[i], finding, why)
				accepted = append(accepted, fmt.Sprintf("Accepted scan finding in %s: %s: %s", names[i], finding, why))
			}
			if !o.DryRun {
				if err := os.WriteFile(ignoreFile, trivyIgnore(accept), 0o644); err != nil { //nolint:gosec // trivy reads it
					return unclaim(err)
				}
			}
		}
		var vendored []string
		for _, v := range c.Images[i].Vendored {
			vendored = append(vendored, v.Path)
			why := strings.TrimSpace(v.Why)
			fmt.Printf("ship: %s: scan findings only warn in vendored %s: %s\n", names[i], v.Path, why)
			accepted = append(accepted, fmt.Sprintf("Vendored in %s, scan findings only warn: %s: %s", names[i], v.Path, why))
		}
		for _, p := range platforms[i] {
			if err := run(root, o.DryRun, "docker", trivyArgs(ref, p, trivyScan{ignoreFile: ignoreFile, skip: vendored})...); err != nil {
				return unclaim(fmt.Errorf("trivy %s %s failed (a HIGH/CRITICAL with a fix listed above: bump the base "+
					"image or dependency, or accept it in ship.yaml with a why): %w", ref, p, err))
			}
			if len(vendored) == 0 {
				continue
			}
			// The rest of the image just passed: what this scan lists sits in the vendored files.
			fmt.Printf("ship: %s %s: findings in vendored files, warnings only:\n", names[i], p)
			if err := run(root, o.DryRun, "docker", trivyArgs(ref, p, trivyScan{ignoreFile: ignoreFile, warn: true})...); err != nil {
				fmt.Printf("ship: warning: vendored files of %s %s not scanned: %v\n", names[i], p, err)
			}
		}
	}
	// Keyless: cosign takes the workflow's OIDC token (id-token: write) and pushes the signature next to the image.
	for _, ref := range refs {
		if err := run(root, o.DryRun, "cosign", "sign", "--yes", ref); err != nil {
			return unclaim(fmt.Errorf("cosign sign %s: %w", ref, err))
		}
	}

	notes := changes(root, prevCommit, paths)
	if notes == "" {
		notes = "Release " + next.String()
	}
	if len(releaseNotes) > 0 {
		notes = strings.Join(releaseNotes, "\n\n") + "\n\n" + notes
	}
	if len(images) > 0 {
		notes += "\n\nContainer images: " + strings.Join(images, ", ")
	}
	if len(assets) > 0 {
		notes += "\n\n" + assetNotes(assets)
	}
	if len(accepted) > 0 {
		notes += "\n\n" + strings.Join(accepted, "\n")
	}
	relArgs := []string{"release", "create", tag, "--repo", repo, "--title", tag, "--notes", notes}
	if dir != "" {
		// The repo page's Latest badge stays on the repo's own release, not a library's inside it.
		relArgs = append(relArgs, "--latest=false")
	}
	if len(assets) > 0 {
		if err := publishAssets(root, o.DryRun, tag, c.TagPrefix, repo, relArgs, assets, len(names) > 0); err != nil {
			return err
		}
	} else if err := run(root, o.DryRun, "gh", relArgs...); err != nil {
		then := ""
		if len(names) > 0 {
			then = ", then the moving tags"
		}
		return fmt.Errorf("github release (tag %s exists; finish by hand: gh %s%s): %w", tag, shellLine(relArgs), then, err)
	}
	// Retag the pushed manifest (all platforms) in the registry, no rebuild.
	for _, name := range names {
		args := []string{"buildx", "imagetools", "create"}
		for _, t := range Moving(name, next) {
			args = append(args, "-t", t)
		}
		args = append(args, fmt.Sprintf("%s:%s", name, next))
		if err := run(root, o.DryRun, "docker", args...); err != nil {
			return fmt.Errorf("moving tags of %s (released; rerun: docker %s): %w", name, strings.Join(args, " "), err)
		}
	}
	fmt.Printf("ship: released %s\n", tag)
	if o.DryRun {
		keepAssets = true
		for _, a := range assets {
			fmt.Printf("ship: dry run: asset kept at %s\n", a.path)
		}
	}
	return nil
}

// plainArg is an argument no shell reads anything into.
var plainArg = regexp.MustCompile(`^[A-Za-z0-9_@%+:,./-][A-Za-z0-9_@%+:,./=-]*$`)

// shellLine is args as a shell takes them back, for a command the operator pastes: the notes hold newlines, * and
// backticks.
func shellLine(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		if !plainArg.MatchString(a) {
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		quoted[i] = a
	}
	return strings.Join(quoted, " ")
}

// recovery says how to finish the release of tag, or, with images alone, give its number back: without them it may be
// a Go module's version the proxy already holds, which the same number at another commit would break for good. dir is
// the nested module's, "" the repo's. With assets see assetRecovery, which prefix (the tag's) is for.
func recovery(tag, prefix, dir string, images, assets bool) string {
	if assets {
		return assetRecovery(tag, prefix, "<owner>/<repo>", images)
	}
	if !images {
		return "publish it (gh release create " + createArgs(tag, dir) + ")"
	}
	return fmt.Sprintf("with its images pushed, finish it (gh release create %s, then docker buildx imagetools "+
		"create the moving tags); without them (a killed build), give the number back and rerun: "+
		"gh api -X DELETE repos/<owner>/<repo>/git/refs/tags/%s", createArgs(tag, dir), tag)
}

// createArgs is what gh release create needs for tag by hand: a nested module's release is never the repo's Latest.
func createArgs(tag, dir string) string {
	if dir != "" {
		return tag + " --latest=false" // as Run's own release
	}
	return tag
}

// complete reports whether nothing of v's release is left to do: its GitHub release published, the moving tags of every
// image on it. An error is a failed lookup, neither yes nor no.
func complete(root string, c *config.Config, v Version) (bool, error) {
	ok, err := published(root, c.TagPrefix+v.String())
	if err != nil || !ok || len(c.Images) == 0 {
		return ok, err
	}
	repo, err := repoSlug(root)
	if err != nil {
		return false, err
	}
	var names []string
	for _, im := range c.Images {
		names = append(names, imageName(repo, im))
	}
	return movingTagsSet(root, names, v)
}

// published reports whether tag has its GitHub release, no draft. An error is a failed lookup, neither yes nor no.
func published(root, tag string) (bool, error) {
	repo, err := repoSlug(root)
	if err != nil {
		return false, err
	}
	var stderr strings.Builder
	cmd := exec.Command("gh", "release", "view", tag, "--repo", repo, "--json", "isDraft", "--jq", ".isDraft") //nolint:gosec // gh with ship's own arguments
	cmd.Dir, cmd.Stderr = root, &stderr
	out, err := cmd.Output()
	if err != nil {
		// gh's words for a 404 on the tag; every failure exits 1.
		if strings.TrimSpace(stderr.String()) == "release not found" {
			return false, nil
		}
		return false, fmt.Errorf("gh release view %s: %w: %s", tag, err, strings.TrimSpace(stderr.String()))
	}
	switch s := strings.TrimSpace(string(out)); s {
	case "false":
		return true, nil
	case "true":
		return false, nil
	default:
		return false, fmt.Errorf("gh release view %s: isDraft %q", tag, s)
	}
}

// remoteTags lists origin's tag names, those pointing at head and each tag's commit (an annotated tag via its
// peeled ^{} line).
func remoteTags(root, head string) (all, atHead []string, commit map[string]string, err error) {
	out, err := gitx.Git(root, "ls-remote", "--tags", "origin")
	if err != nil {
		return nil, nil, nil, err
	}
	commit = map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		sha, ref, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		name := strings.TrimPrefix(ref, "refs/tags/")
		peeled := strings.HasSuffix(name, "^{}")
		name = strings.TrimSuffix(name, "^{}")
		if !peeled {
			all = append(all, name)
		}
		if _, seen := commit[name]; peeled || !seen {
			commit[name] = sha
		}
		if sha == head {
			atHead = append(atHead, name)
		}
	}
	return all, atHead, commit, nil
}

// changes is Notes of the commits since prev, the previous release's commit. Empty without one (a first release)
// or when its commit is not here (a shallow clone): the notes then fall back to the version alone.
func changes(root, prev string, paths []string) string {
	if prev == "" {
		return ""
	}
	cs, err := gitx.Commits(root, prev+"..HEAD", paths...)
	if err != nil {
		fmt.Printf("ship: no notes, commits since %s unreadable: %v\n", shortSHA(prev), err)
		return ""
	}
	return Notes(cs)
}

// MaxNotes caps the release notes' entries: a first release after years lists its newest only.
const MaxNotes = 50

// Notes lists the subjects of cs grouped by their first area, areas sorted, newest first in each; subjects that
// are not Go style (bots, old history) go last under "other". Empty when cs is.
func Notes(cs []gitx.Commit) string {
	more := 0
	if len(cs) > MaxNotes {
		cs, more = cs[:MaxNotes], len(cs)-MaxNotes
	}
	groups := map[string][]string{}
	for _, c := range cs {
		key, line := "other", c.Subject
		if areas, text, ok := subject.Parse(c.Subject); ok {
			key = areas[0]
			if len(areas) > 1 {
				line = strings.Join(areas, ", ") + ": " + text
			} else {
				line = text
			}
		}
		groups[key] = append(groups[key], line)
	}
	keys := slices.Sorted(maps.Keys(groups))
	if i := slices.Index(keys, "other"); i >= 0 {
		keys = append(slices.Delete(keys, i, i+1), "other")
	}
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "**%s**\n", k)
		for _, l := range groups[k] {
			fmt.Fprintf(&b, "- %s\n", l)
		}
		b.WriteString("\n")
	}
	if more > 0 {
		fmt.Fprintf(&b, "… and %d more\n", more)
	}
	return strings.TrimSpace(b.String())
}

// repoSlug is owner/name: GITHUB_REPOSITORY in Actions, else from gh.
func repoSlug(root string) (string, error) {
	if s := os.Getenv("GITHUB_REPOSITORY"); s != "" {
		return s, nil
	}
	var stderr strings.Builder
	cmd := exec.Command("gh", "repo", "view", "--json", "nameWithOwner", "-q", ".nameWithOwner")
	cmd.Dir, cmd.Stderr = root, &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("gh repo view: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

func run(dir string, dry bool, name string, args ...string) error {
	return runContext(context.Background(), dir, dry, name, args...)
}

func runContext(ctx context.Context, dir string, dry bool, name string, args ...string) error {
	fmt.Printf("+ %s %s\n", name, strings.Join(args, " "))
	if dry {
		return nil
	}
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // docker and gh with ship's own arguments
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}
