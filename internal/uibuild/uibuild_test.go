package uibuild_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/trick77/ship/internal/config"
	"github.com/trick77/ship/internal/gitx"
	"github.com/trick77/ship/internal/uibuild"
)

// embedRepo is a repo with UI sources in ui and ui.embed web/dist, which does not exist yet.
func embedRepo(t *testing.T) (root, dist string, c *config.Config) {
	t.Helper()
	root = t.TempDir()
	git(t, root, "init", "-q", "-b", "master")
	write(t, root, "ui/src/a.ts", "export const a = 1\n")
	c, err := config.Parse([]byte("ui:\n  embed: web/dist\n"))
	if err != nil {
		t.Fatal(err)
	}
	return root, filepath.Join(root, "web", "dist"), c
}

func TestCleanEmbed_whenNoUIOrDirMissing_thenNothingToDo(t *testing.T) {
	root, _, c := embedRepo(t)
	if err := uibuild.CleanEmbed(root, c); err != nil {
		t.Fatalf("missing dir: %v", err)
	}
	c.UI = nil
	if err := uibuild.CleanEmbed(root, c); err != nil {
		t.Fatalf("no ui: %v", err)
	}
}

func TestCleanEmbed_whenOldBuildLeft_thenOnlyGitkeepStays(t *testing.T) {
	root, dist, c := embedRepo(t)
	for _, p := range []string{".gitkeep", "index.html", "assets/a.js"} {
		write(t, dist, p, "x")
	}
	git(t, root, "add", "web/dist/.gitkeep")
	if err := uibuild.CleanEmbed(root, c); err != nil {
		t.Fatal(err)
	}
	left, err := os.ReadDir(dist)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0].Name() != ".gitkeep" {
		t.Fatalf("left: %v", left)
	}
}

// Only the top .gitkeep survives the emptying: a tracked one below is refused, not deleted.
func TestCleanEmbed_whenTrackedFile_thenRefusedAndKept(t *testing.T) {
	for _, p := range []string{"assets/.gitkeep", "keep.go"} {
		t.Run(p, func(t *testing.T) {
			root, dist, c := embedRepo(t)
			write(t, dist, p, "x")
			git(t, root, "add", "web/dist/"+p)
			err := uibuild.CleanEmbed(root, c)
			if err == nil || !strings.Contains(err.Error(), "tracked files") ||
				!strings.Contains(err.Error(), "[web/dist/"+p+"]") {
				t.Fatalf("tracked file: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dist, p)); err != nil {
				t.Fatal("tracked file deleted")
			}
		})
	}
}

func TestCleanEmbed_whenUnsafeDir_thenRefused(t *testing.T) {
	root, _, c := embedRepo(t)
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "out")); err != nil {
		t.Fatal(err)
	}
	for embed, want := range map[string]string{".": "not a directory inside", "out": "not a directory inside",
		"ui": "holds sources", "../x": "not a directory inside"} {
		c.UI = &config.UI{Dir: "ui", Embed: embed}
		if err := uibuild.CleanEmbed(root, c); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", embed, err)
		}
	}
}

func TestCommand_whenRun_thenBuildsInUIDir(t *testing.T) {
	root := t.TempDir()
	write(t, root, "ui/src/a.ts", "")
	t.Setenv("GIT_DIR", "/real/repo/.git")
	const build = "test -z \"$GIT_DIR\"\necho x > out"
	cmd := uibuild.Command(root, &config.UI{Dir: "ui", Build: build})
	if want := []string{"sh", "-e", "-c", build}; !slices.Equal(cmd.Args, want) {
		t.Errorf("args %q, want %q", cmd.Args, want)
	}
	if want := filepath.Join(root, "ui"); cmd.Dir != want {
		t.Errorf("dir %s, want %s", cmd.Dir, want)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if b, err := os.ReadFile(filepath.Join(root, "ui", "out")); err != nil || string(b) != "x\n" {
		t.Fatalf("ui/out: %q, %v", b, err)
	}
}

func TestWithoutCredentials_whenTokensSet_thenOnlyTheyGo(t *testing.T) {
	got := uibuild.WithoutCredentials([]string{"PATH=/bin", "GH_TOKEN=a", "GITHUB_TOKEN=b", "GH_ENTERPRISE_TOKEN=c",
		"GITHUB_ENTERPRISE_TOKEN=d", "ACTIONS_ID_TOKEN_REQUEST_TOKEN=e", "ACTIONS_RUNTIME_TOKEN=f", "GITHUB_ACTIONS=true",
		"HOME=/h=x"})
	if want := []string{"PATH=/bin", "GITHUB_ACTIONS=true", "HOME=/h=x"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	if _, err := gitx.Git(dir, args...); err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, dir, p, s string) {
	t.Helper()
	full := filepath.Join(dir, p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}
