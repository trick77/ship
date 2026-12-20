package config

import (
	"slices"
	"strings"
	"testing"

	"github.com/trick77/ship/internal/gitx"
)

func TestParse_whenDependabotIgnore_thenListed(t *testing.T) {
	c, err := Parse([]byte("dependabot:\n  ignore:\n" +
		"    - { ecosystem: gomod, dependency: github.com/ncruces/go-sqlite3, why: bindings welded to v0.23 }\n" +
		"    - { ecosystem: npm, dependency: mermaid, versions: [\">=12.1.0\"], why: drops a diagram type }\n"))
	if err != nil {
		t.Fatal(err)
	}
	ig := c.Dependabot.Ignore
	if len(ig) != 2 || ig[0].Ecosystem != "gomod" || ig[0].Versions != nil ||
		!slices.Equal(ig[1].Versions, []string{">=12.1.0"}) || ig[1].Why != "drops a diagram type" {
		t.Errorf("ignore %+v", ig)
	}
}

func TestParse_whenDependabotRelease_thenOptInAndNeverPrivate(t *testing.T) {
	for s, want := range map[string]bool{
		"":                                false,
		"dependabot:\n  release: false\n": false,
		"dependabot:\n  release: true\n":  true,
		"visibility: public\ndependabot:\n  release: true\n":   true,
		"visibility: private\ndependabot:\n  release: false\n": false,
	} {
		c, err := Parse([]byte(s))
		if err != nil {
			t.Fatalf("%q: %v", s, err)
		}
		if c.Dependabot.Release != want {
			t.Errorf("%q: release %v, want %v", s, c.Dependabot.Release, want)
		}
	}
	_, err := Parse([]byte("visibility: private\ndependabot:\n  release: true\n"))
	if err == nil || !strings.Contains(err.Error(), "a private repo releases on the owner's word only") {
		t.Errorf("private: %v", err)
	}
}

func TestParse_whenDependabotDay_thenOneOfWeekdays(t *testing.T) {
	for _, day := range Weekdays {
		c, err := Parse([]byte("dependabot:\n  day: " + day + "\n"))
		if err != nil || c.Dependabot.Day != day {
			t.Errorf("day %q: %q, %v", day, c.Dependabot.Day, err)
		}
	}
	c, err := Parse([]byte("dependabot:\n  release: false\n"))
	if err != nil || c.Dependabot.Day != "" {
		t.Errorf("unset: %q, %v", c.Dependabot.Day, err)
	}
	for _, day := range []string{"Sunday", "sun", "daily", " monday"} {
		_, err := Parse([]byte("dependabot:\n  day: \"" + day + "\"\n"))
		if err == nil || !strings.Contains(err.Error(), "dependabot.day") ||
			!strings.Contains(err.Error(), "monday, tuesday, wednesday, thursday, friday, saturday, sunday") {
			t.Errorf("day %q: %v", day, err)
		}
	}
}

// What Parse cannot see: GitHub's visibility when ship.yaml names none, and a repo of UI alone.
func TestReleaseOnBump_whenPrivateOrNoGo_thenError(t *testing.T) {
	dir := t.TempDir()
	if _, err := gitx.Git(dir, "init", "-q"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		yaml, visibility string
		want             bool
		err              string
	}{
		{"dependabot:\n  release: true\n", "public", true, ""},
		{"dependabot:\n  release: true\n", "private", false, "private repo"},
		{"ui: {}\ndependabot:\n  release: true\n", "public", false, "no Go"},
		{"ui: {}\ngo: {}\ndependabot:\n  release: true\n", "public", true, ""},
		{"ui: {}\n", "private", false, ""},
	} {
		c, err := Parse([]byte(tc.yaml))
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.ReleaseOnBump(dir, tc.visibility)
		if got != tc.want || (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%q %s: %v, %v; want %v, %q", tc.yaml, tc.visibility, got, err, tc.want, tc.err)
		}
	}
}

func TestParse_whenDependabotIgnoreIncomplete_thenError(t *testing.T) {
	for _, s := range []string{
		"dependabot:\n  ignore:\n    - { ecosystem: gomod, dependency: x }\n",
		"dependabot:\n  ignore:\n    - { ecosystem: gomod, why: y }\n",
		"dependabot:\n  ignore:\n    - { ecosystem: pip, dependency: x, why: y }\n",
		"dependabot:\n  ignore:\n    - { dependency: x, why: y }\n",
		"dependabot:\n  ignore:\n    - { ecosystem: gomod, dependency: x, why: \"two\\nlines\" }\n",
		"dependabot:\n  ignore:\n    - { ecosystem: gomod, dependency: x, versions: [\"\"], why: y }\n",
		"dependabot:\n  ignore:\n    - { ecosystem: gomod, dependency: \" \", why: \" \" }\n",
		"dependabot:\n  ignore:\n    - { ecosystem: gomod, dependency: x, why: \"a\\u2028b\" }\n",
		"dependabot:\n  ignore:\n    - { ecosystem: gomod, dependency: x, why: \"a\\x1bb\" }\n",
	} {
		if _, err := Parse([]byte(s)); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}
