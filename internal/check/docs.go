package check

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/trick77/ship/internal/gitx"
	"github.com/trick77/ship/internal/release"
)

// images are docs only outside ui.dir: anything inside is build input.
var images = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".svg": true, ".webp": true}

// docsOnly reports whether every path the branch changes against origin/<base> is a doc (isDoc) that no code reads
// (readByCode). Nothing changed is not docs only: CI's run on master itself diffs HEAD against HEAD and must stay the
// whole gate.
func (r runner) docsOnly() (bool, error) {
	base, err := r.fork()
	if err != nil {
		return false, err
	}
	files, err := gitx.ChangedFiles(r.root, base)
	if err != nil || len(files) == 0 {
		return false, err
	}
	if slices.ContainsFunc(files, func(f string) bool { return !r.isDoc(f) }) {
		return false, nil
	}
	if by, err := r.readByCode(files); err != nil || by != "" {
		if by != "" {
			fmt.Printf("ship: only docs changed, but %s reads one: whole gate\n", by)
		}
		return false, err
	}
	fmt.Printf("ship: docs only (%d files): build, lint, tests and coverage skipped\n", len(files))
	return true, nil
}

// isDoc reports whether p (repo-relative, as git spells it) is a doc by its path: LICENSE, Markdown or an image, no
// input of the UI (release.UIInput) and outside testdata/ (tests read it: kit/schemadoc's fixture.md).
func (r runner) isDoc(p string) bool {
	if strings.HasPrefix(p, "testdata/") || strings.Contains(p, "/testdata/") {
		return false
	}
	if release.UIInput(r.c, p) {
		return false
	}
	ext := strings.ToLower(path.Ext(p))
	return path.Base(p) == "LICENSE" || ext == ".md" || images[ext]
}

// readByCode names a file that reads one of docs, "" for none: a file other than Markdown or LICENSE naming a doc
// (a test reading README.md, schemadoc's golden docs/schema.md, a ?raw import, //go:embed by name), or a //go:embed
// pattern matching one (a dir or glob). Tracked and untracked, non-ignored files; a name may match too much, which
// only costs a whole gate.
func (r runner) readByCode(docs []string) (string, error) {
	args := []string{"grep", "--no-color", "-l", "-z", "-I", "-F", "--untracked"}
	for _, d := range docs {
		args = append(args, "-e", path.Base(d))
	}
	named, err := gitx.GitZ(r.root, append(args, "--", ".", ":(exclude,icase)*.md", ":(exclude)LICENSE")...)
	switch err = gitx.NilIfNoMatch(err); {
	case err != nil:
		return "", err
	case len(named) == 1:
		return named[0], nil
	case len(named) > 1:
		return fmt.Sprintf("%s (and %d more)", named[0], len(named)-1), nil
	}
	by, err := gitx.EmbeddedBy(r.root, docs)
	if err != nil || len(by) == 0 {
		return "", err
	}
	return by[0] + " (//go:embed)", nil
}
