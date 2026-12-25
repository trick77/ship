package check

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/trick77/ship/internal/config"
)

func TestCleanEmbed(t *testing.T) {
	dir, c := fixture(t, "ui:\n  embed: web/dist\n", "mode: set\n", "")
	r := runner{root: dir, c: c}
	dist := filepath.Join(dir, "web", "dist")
	if err := r.cleanEmbed(); err != nil {
		t.Fatalf("missing dir: %v", err)
	}
	for _, p := range []string{".gitkeep", "index.html", "assets/a.js"} {
		writeFile(t, dist, p, "x")
	}
	docGit(t, dir, "add", "web/dist/.gitkeep")
	if err := r.cleanEmbed(); err != nil {
		t.Fatal(err)
	}
	left, err := os.ReadDir(dist)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0].Name() != ".gitkeep" {
		t.Fatalf("left: %v", left)
	}

	// Only the top one survives the emptying: a tracked one below is refused, not deleted.
	writeFile(t, dist, "assets/.gitkeep", "")
	docGit(t, dir, "add", "web/dist/assets/.gitkeep")
	if err := r.cleanEmbed(); err == nil || !strings.Contains(err.Error(), "[web/dist/assets/.gitkeep]") {
		t.Fatalf("nested .gitkeep: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dist, "assets", ".gitkeep")); err != nil {
		t.Fatal("nested tracked .gitkeep deleted")
	}
	docGit(t, dir, "rm", "-q", "-f", "web/dist/assets/.gitkeep")

	writeFile(t, dist, "keep.go", "x")
	docGit(t, dir, "add", "web/dist/keep.go")
	if err := r.cleanEmbed(); err == nil || !strings.Contains(err.Error(), "tracked files") {
		t.Fatalf("tracked file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dist, "keep.go")); err != nil {
		t.Fatal("tracked file deleted")
	}

	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "out")); err != nil {
		t.Fatal(err)
	}
	for embed, want := range map[string]string{".": "not a directory inside", "out": "not a directory inside",
		"ui": "holds sources", "../x": "not a directory inside"} {
		r.c.UI = &config.UI{Dir: "ui", Embed: embed}
		if err := r.cleanEmbed(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", embed, err)
		}
	}
	r.c.UI = nil
	if err := r.cleanEmbed(); err != nil {
		t.Fatal(err)
	}
}
