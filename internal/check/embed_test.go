package check

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCleanEmbed_whenOldBuildLeft_thenEmptied(t *testing.T) {
	dir, c := fixture(t, "ui:\n  embed: web/dist\n", "mode: set\n", "")
	writeFile(t, dir, "web/dist/index.html", "x")
	if err := (runner{root: dir, c: c}).cleanEmbed(); err != nil {
		t.Fatal(err)
	}
	left, err := os.ReadDir(filepath.Join(dir, "web", "dist"))
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("left: %v", left)
	}
}
