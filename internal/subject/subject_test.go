package subject

import (
	"slices"
	"strings"
	"testing"
)

func TestCheck(t *testing.T) {
	long := "hook: " + strings.Repeat("x", Max-len("hook: "))
	for _, tc := range []struct {
		s    string
		want string // "" = valid, else part of the error
	}{
		{"hook: pin GIT_DIR before cd", ""},
		{"net/http, net/url: fix parsing", ""},
		{"cmd/go,cmd/link: share flags", ""},
		{"README.md: document the gate", ""},
		{"go/types: Checker reports cycles", ""},
		{"release: build first (#13)", ""},
		{long, ""},
		{long + " (#123)", ""},
		{long + "x", "77 chars"},
		{`Revert "hook: pin GIT_DIR"`, ""},
		{`Revert "pin GIT_DIR"`, "area: what"},
		{`Reapply "hook: pin GIT_DIR"`, ""},
		{`Revert "Reapply "hook: pin GIT_DIR""`, ""},
		{`Reapply "pin GIT_DIR"`, "area: what"},
		{"fixup! hook: pin GIT_DIR", ""},
		{"squash! amend! gate: x", ""},
		{"fixup! pin it", "area: what"},
		{"hook: pin GIT_DIR.", "period"},
		{"fix(hook): pin GIT_DIR", "area: what"},
		{"Merge pull request #13 from trick77/x", "area: what"},
		{"point hints at master", "area: what"},
		{"ship v0: check, hook", "area: what"},
		{"hook:pin", "area: what"},
		{"hook: ", "area: what"},
		{": nothing", "area: what"},
	} {
		err := Check(tc.s)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%q: %v", tc.s, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%q: got %v, want error with %q", tc.s, err, tc.want)
		}
	}
}

func TestRelease(t *testing.T) {
	for _, tc := range []struct {
		name     string
		messages []string
		bump     string
		notes    []string
		err      string
	}{
		{"none", []string{"hook: x\n\nbody\n", "gate: y\n"}, "patch", nil, ""},
		{"minor", []string{"hook: x\n\nRelease: minor\nRelease-note: hooks moved\n"}, "minor", []string{"hooks moved"}, ""},
		{"highest wins, notes in order", []string{
			"a: x\n\nRelease: major\nRelease-note: one\n",
			"b: y\n\nRelease: minor\nRelease-note: two\n",
		}, "major", []string{"one", "two"}, ""},
		{"note alone keeps patch", []string{"a: x\n\nRelease-note: fyi\n"}, "patch", []string{"fyi"}, ""},
		{"inside a line is no trailer", []string{"a: x\n\nsee Release: minor in docs\n"}, "patch", nil, ""},
		{"subject release: is no trailer", []string{"release: build first\n", "Release: minor\n"}, "patch", nil, ""},
		{"loose forms", []string{"a: x\r\n\r\n  Release:\tMinor (drops Old)\r\n\tRelease-note: Old is gone.  \r\n"},
			"minor", []string{"Old is gone."}, ""},
		{"squash body", []string{"a: x (#3)\n\n* a: x\n\n* b: y\n\nRelease: major\nRelease-note: n\n"}, "major", []string{"n"}, ""},
		{"minor without note", []string{"a: x\n\nRelease: minor\n"}, "minor", nil, "without a `Release-note"},
		{"typo, notes still read", []string{"a: x\n\nRelease: minr\nRelease-note: kept\n"}, "patch", []string{"kept"},
			"want `Release: minor`"},
		{"patch spelled out", []string{"a: x\n\nRelease: patch\n"}, "patch", nil, "patch is the default"},
		{"empty", []string{"a: x\n\nRelease:\n"}, "patch", nil, "want `Release: minor`"},
	} {
		bump, notes, err := Release(tc.messages)
		if bump != tc.bump || !slices.Equal(notes, tc.notes) {
			t.Errorf("%s: got %s %q, want %s %q", tc.name, bump, notes, tc.bump, tc.notes)
		}
		switch {
		case tc.err == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
			t.Errorf("%s: got %v, want error with %q", tc.name, err, tc.err)
		}
	}
}

func TestMisspelled(t *testing.T) {
	const bump, note = "want `Release: minor` or `Release: major`", "want `Release-note: …`"
	for _, tc := range []struct {
		name string
		m    string
		want []string // parts of the error, none = valid
	}{
		{"lower case", "a: x\n\nrelease: minor\n", []string{"`release: minor`: " + bump}},
		{"upper case", "a: x\n\nRELEASE: major\n", []string{"`RELEASE: major`: " + bump}},
		{"space before the colon, CRLF", "a: x\r\n\r\n\tRelease : minor\r\n", []string{"`Release : minor`: " + bump}},
		{"note's case", "a: x\n\nRelease-Note: x\n", []string{"`Release-Note: x`: " + note}},
		{"note with a space", "a: x\n\nrelease note: x\n", []string{"`release note: x`: " + note}},
		{"notes", "a: x\n\nRelease-notes: x\n", []string{"`Release-notes: x`: " + note}},
		{"note in one word", "a: x\n\nReleaseNote: x\n", []string{"`ReleaseNote: x`: " + note}},
		{"every line named", "a: x\n\nrelease: minor\nrelease_note: x\n", []string{"`release: minor`", "`release_note: x`"}},
		{"below a release subject", "release: x\n\nrelease: minor\n", []string{"`release: minor`"}},
		{"below an amend's subject", "amend! release: x\n\nrelease: x\n\nrelease: minor\n", []string{"`release: minor`"}},
		{"right spelling", "a: x\n\nRelease: minor\nRelease-note: y\n", nil},
		{"wrong value is Release's to report", "a: x\n\nRelease: minr\n", nil},
		{"subject", "release: cut the tag\n", nil},
		{"subject after log's newline", "\nrelease: cut the tag\n", nil},
		{"amend repeats the subject", "amend! release: cut the tag\n\nrelease: cut the tag\n\nbody\n", nil},
		{"GitHub merge holds the PR title", "Merge pull request #1 from o/b\n\nrelease: cut the tag\n", nil},
		{"prose", "a: x\n\nThis release: fixes y\nreleases: two\n* release: z\n", nil},
	} {
		err := Misspelled([]string{"b: y\n", tc.m})
		if len(tc.want) == 0 && err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		for _, w := range tc.want {
			if err == nil || !strings.Contains(err.Error(), w) {
				t.Errorf("%s: got %v, want error with %q", tc.name, err, w)
			}
		}
	}
}

// A misspelled line on master cannot be reworded: the release goes on as patch.
func TestRelease_whenMisspelled_thenPatchWithoutError(t *testing.T) {
	bump, notes, err := Release([]string{"a: x\n\nrelease: minor\nRelease-Note: y\n"})
	if bump != "patch" || len(notes) != 0 || err != nil {
		t.Errorf("got %s %q %v", bump, notes, err)
	}
}

func TestParse(t *testing.T) {
	areas, text, ok := Parse("net/http, net/url: fix parsing (#7)")
	if !ok || !slices.Equal(areas, []string{"net/http", "net/url"}) || text != "fix parsing (#7)" {
		t.Errorf("got %v %q %v", areas, text, ok)
	}
	if _, _, ok := Parse("no area here"); ok {
		t.Error("parsed a subject without area")
	}
}
