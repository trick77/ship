package config

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// Dependabot is what ship's dependabot.yaml cannot know of the repo: versions it must never be offered, and whether a
// landed bump releases.
type Dependabot struct {
	Ignore []Ignore `yaml:"ignore"`
	// Release dispatches the repo's Release workflow (bump auto) after an auto-merged bump, when go.dir's go.mod or
	// go.sum changed since the last release: that merge (GITHUB_TOKEN) starts no push run. Public Go repos only, see
	// ReleaseOnBump.
	Release bool `yaml:"release"`
	// Day is the weekday of the weekly run; empty = derived from the repo name.
	Day string `yaml:"day"`
}

const errPrivateRelease = "dependabot.release: a private repo releases on the owner's word only"

// ReleaseOnBump is dependabot.release against what ship.yaml alone does not say: the visibility GitHub answered when
// visibility: is unset, and whether the repo has Go (the job keys on go.mod and go.sum, without Go it never fires).
func (c *Config) ReleaseOnBump(root, visibility string) (bool, error) {
	switch {
	case !c.Dependabot.Release:
		return false, nil
	case visibility == "private":
		return false, fmt.Errorf("%s: %s", File, errPrivateRelease)
	case !c.HasGo(root):
		return false, fmt.Errorf("%s: dependabot.release: no Go, it releases on go.mod and go.sum bumps only", File)
	}
	return true, nil
}

// Ignore keeps one dependency out of an ecosystem's updates, every directory of it. Why is required and lands in
// dependabot.yaml beside the entry: an ignore nobody can explain is a pin nobody revisits.
type Ignore struct {
	Ecosystem  string `yaml:"ecosystem"`
	Dependency string `yaml:"dependency"`
	// Versions are Dependabot's version requirements (">=0.32.0"); empty = every version.
	Versions []string `yaml:"versions"`
	Why      string   `yaml:"why"`
}

// Ecosystems are the package ecosystems ship's dependabot.yaml writes.
var Ecosystems = []string{"gomod", "npm", "docker", "docker-compose", "github-actions"}

// Weekdays are dependabot.day's accepted values, Monday first: scaffold indexes into it.
var Weekdays = []string{"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"}

func (c *Config) validateDependabot() error {
	if c.Dependabot.Release && c.Visibility == "private" {
		return fmt.Errorf("%s: %s", File, errPrivateRelease)
	}
	if c.Dependabot.Day != "" && !slices.Contains(Weekdays, c.Dependabot.Day) {
		return fmt.Errorf("%s: dependabot.day: %q, want one of %s", File, c.Dependabot.Day, strings.Join(Weekdays, ", "))
	}
	for i, ig := range c.Dependabot.Ignore {
		if !slices.Contains(Ecosystems, ig.Ecosystem) {
			return fmt.Errorf("%s: dependabot.ignore[%d]: ecosystem %q, want one of %s", File, i, ig.Ecosystem,
				strings.Join(Ecosystems, ", "))
		}
		if strings.TrimSpace(ig.Dependency) == "" || strings.TrimSpace(ig.Why) == "" {
			return fmt.Errorf("%s: dependabot.ignore[%d] needs dependency and why", File, i)
		}
		// Rendered as one comment line and quoted strings: a line break (YAML counts U+2028 and NEL too) would break
		// out of either, a control character makes the file unparseable.
		for _, s := range append([]string{ig.Dependency, ig.Why}, ig.Versions...) {
			if strings.TrimSpace(s) == "" || strings.IndexFunc(s, func(r rune) bool { return !unicode.IsPrint(r) && r != ' ' }) >= 0 {
				return fmt.Errorf("%s: dependabot.ignore[%d]: printable text on one line, no empty version", File, i)
			}
		}
	}
	return nil
}
