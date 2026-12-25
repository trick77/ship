// Command ship is the gate, hook and release tool shared by the trick77 and ipverse Go repos. Each repo runs the
// newest one its CI passed, branch stable's head (go run github.com/trick77/ship@<stable's sha> <command>), and
// describes itself in ship.yaml.
//
//	ship check                     everything CI checks, locally
//	ship check -cache-key          print the token the workflows' Go cache key ends in, check nothing
//	ship lint                      golangci-lint alone, at the version check runs
//	ship lint -version             golangci-lint's version, built as lint builds it, lint nothing
//	ship vuln                      govulncheck alone, at the version check runs
//	ship conform [-fix]            the repo against ship's canon
//	ship init [-diff]              write the files ship owns
//	ship hooks                     install the pre-push hook
//	ship pre-push                  the hook's gate (git runs it)
//	ship release [patch|minor|major|auto] [-cache gha] [-dry-run] [-dir kit] [-images]
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/trick77/ship/internal/check"
	"github.com/trick77/ship/internal/config"
	"github.com/trick77/ship/internal/conform"
	"github.com/trick77/ship/internal/gitx"
	"github.com/trick77/ship/internal/hook"
	"github.com/trick77/ship/internal/release"
)

const usage = `usage: ship <command>

  check [-cache-key]                          run the gate: everything CI checks, locally; -cache-key: print the token
                                              the workflows' Go cache key ends in, check nothing
  lint [-version]                             golangci-lint alone, at the version check runs; -version: build it and
                                              print its version, lint nothing
  vuln                                        govulncheck alone, at the version check runs
  conform [-fix]                              the repo against ship's canon (check's first step); -fix: init first
  init [-diff]                                write the files ship owns; -diff: print, write nothing, exit 1 if any
                                              (kept files listed by name, never counted)
  hooks                                       install the pre-push hook running the gate
  pre-push                                    the hook's gate (git runs it)
  release [patch|minor|major|auto] [flags]    tag, build and push images, GitHub release; auto: patch, or what
                                              the commits since the last tag ask for (Release: minor|major)
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "ship:", err)
		os.Exit(1)
	}
}

func run(args []string) (err error) {
	// <command> -h: the flag set has printed its flags, asked for is no failure.
	defer func() {
		if errors.Is(err, flag.ErrHelp) {
			err = nil
		}
	}()
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return fmt.Errorf("no command")
	}
	if h := args[0]; h == "-h" || h == "-help" || h == "--help" || h == "help" {
		fmt.Print(usage)
		return nil
	}
	cacheKey := slices.Equal(args, []string{"check", "-cache-key"})
	lintVersion := slices.Equal(args, []string{"lint", "-version"})
	// Before any repo lookup: a typo outside a repo reads as one, never as git's error.
	switch args[0] {
	case "check", "lint", "vuln", "hooks":
		if len(args) > 1 && !cacheKey && !lintVersion {
			fmt.Fprint(os.Stderr, usage)
			return fmt.Errorf("%s: unexpected arguments %v", args[0], args[1:])
		}
	case "conform", "init", "pre-push", "release": // pre-push: git passes the remote's name and URL
	default:
		fmt.Fprint(os.Stderr, usage)
		return fmt.Errorf("unknown command %q", args[0])
	}
	// git gives a linked worktree's hooks GIT_DIR without GIT_WORK_TREE; a hook from ship v0.2.0 or one wired by
	// hand then runs ship from the module dir, where git would take that dir as the top of the tree.
	if err := gitx.PinWorkTree(); err != nil {
		return err
	}
	wd, err := os.Getwd()
	if err != nil {
		return err
	}
	root, err := gitx.Root(wd)
	if err != nil {
		return err
	}
	if cacheKey { // before ensureHook: a question, it changes nothing
		c, err := config.Load(root)
		if err != nil {
			return err
		}
		fmt.Println(cacheToken(c.Lint))
		return nil
	}
	switch args[0] {
	case "check":
		ensureHook(root)
		c, err := config.Load(root)
		if err != nil {
			return err
		}
		return check.Run(root, c)
	case "lint":
		c, err := config.Load(root)
		if err != nil {
			return err
		}
		if lintVersion {
			return check.LintVersion(root, c)
		}
		return check.Lint(root, c)
	case "vuln":
		c, err := config.Load(root)
		if err != nil {
			return err
		}
		return check.Vuln(root, c)
	case "conform", "init":
		return conformCmd(root, args[0], args[1:])
	case "hooks":
		// Its hook would gate ship's pushes with stable's ship, not the branch's own (AGENTS.md).
		if config.Self(root) {
			return fmt.Errorf("hooks: not in ship itself, whose hook must run the branch's own ship: " +
				"run .flow/setup.sh to install that one, or go run . check before every push")
		}
		p, err := hook.Install(root)
		if err != nil {
			return err
		}
		fmt.Println("ship: pre-push hook installed at", p)
		return nil
	case "pre-push":
		refs, err := hook.ParseRefs(os.Stdin)
		if err != nil {
			return err
		}
		gated := hook.Gated(refs)
		if len(gated) == 0 {
			return nil
		}
		// ship runs unpinned, the hook is a copy: bring it up to this ship's script, the next push runs that.
		if p, ok, err := hook.Refresh(root); err != nil {
			fmt.Fprintln(os.Stderr, "ship: this clone's pre-push hook is not this ship's script and could not be refreshed:", err)
		} else if ok {
			fmt.Fprintf(os.Stderr, "ship: pre-push hook refreshed to this ship's script: %s (previous kept as %s)\n", p,
				p+hook.Backup)
		}
		if err := hook.Ready(root, gated); err != nil {
			return fmt.Errorf("pre-push: %w", err)
		}
		c, err := config.Load(root)
		if err != nil {
			return err
		}
		// The refs pushed tell check whether this push creates the base on an origin that has none yet.
		var pushing []string
		for _, r := range gated {
			pushing = append(pushing, r.Remote)
		}
		return check.Run(root, c, pushing...)
	default: // release: the commands are checked above
		o, err := releaseOptions(args[1:])
		if err != nil {
			return err
		}
		c, err := config.Load(root)
		if err != nil {
			return err
		}
		if o.Images {
			ok, err := release.BuildsImages(c, o.Dir)
			if err != nil {
				return err
			}
			fmt.Println(ok)
			return nil
		}
		return release.Run(root, c, o)
	}
}

// cacheToken stands for the tools the workflows' Go cache holds, 16 hex digits: a new golangci-lint is a new key, else
// the old cache would match and never be saved again. golangci-lint alone: the release's warm run (ship lint) builds
// nothing else, a govulncheck bump would only save the same cache twice.
func cacheToken(lint string) string {
	sum := sha256.Sum256([]byte(lint))
	return hex.EncodeToString(sum[:8])
}

// ensureHook gives a ship repo's clone its pre-push hook when check, conform or init runs there by hand: a clone
// without one pushes ungated, and `ship hooks` once per clone is the step that gets skipped. Never in CI (no pushes
// from there), never in ship itself (gated by hand, its own branch's ship, AGENTS.md), never without ship.yaml. A
// hook it cannot install is a warning: the command still runs.
func ensureHook(root string) {
	if os.Getenv("CI") != "" {
		return
	}
	if _, err := os.Stat(filepath.Join(root, config.File)); err != nil {
		return
	}
	if config.Self(root) {
		return
	}
	switch p, ok, err := hook.Ensure(root); {
	case err != nil:
		fmt.Fprintln(os.Stderr, "ship: warning: no ship pre-push hook in this clone, pushes skip the gate:", err)
	case ok:
		fmt.Fprintln(os.Stderr, "ship: pre-push hook installed at", p, "(this clone had none: pushes now run the gate)")
	}
}

// conformCmd runs `conform [-fix]` or `init [-diff]`.
func conformCmd(root, name string, args []string) error {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fix := fs.Bool("fix", false, "write the files ship owns, then conform: what is left is by hand")
	diff := fs.Bool("diff", false, "print what init would write, write nothing; exit 1 when anything differs; "+
		"kept files are listed by name and never count")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 || name == "conform" && *diff || name == "init" && *fix {
		return fmt.Errorf("%s: unexpected arguments %v", name, args)
	}
	if !*diff { // -diff writes nothing
		ensureHook(root)
	}
	c, err := config.Load(root)
	if err != nil {
		return err
	}
	switch {
	case name == "init":
		return conform.Init(root, c, conform.Options{}, *diff)
	case *fix:
		err = conform.Fix(root, c, conform.Options{})
	default:
		err = conform.Run(root, c, conform.Options{})
	}
	if err != nil {
		return fmt.Errorf("conform: %w", err)
	}
	return nil
}

// releaseOptions parses `release [bump] [flags] [bump]`: the bump may come before or after the flags (default
// patch). A second bump or any other argument is an error, never silently a patch.
func releaseOptions(args []string) (release.Options, error) {
	fs := flag.NewFlagSet("release", flag.ContinueOnError)
	cache := fs.String("cache", "", "buildx cache backend type, e.g. gha")
	dry := fs.Bool("dry-run", false, "print the commands, run none")
	dir := fs.String("dir", "", "release the nested Go module at this repo-relative dir (tags <dir>/vX.Y.Z)")
	images := fs.Bool("images", false, "print whether this release builds images (true|false), release nothing")
	bump := ""
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		bump, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return release.Options{}, err
	}
	switch {
	case fs.NArg() == 1 && bump == "":
		bump = fs.Arg(0)
	case fs.NArg() > 0:
		return release.Options{}, fmt.Errorf("release: unexpected arguments %v", fs.Args())
	case bump == "":
		bump = "patch"
	}
	return release.Options{Bump: bump, Cache: *cache, DryRun: *dry, Dir: *dir, Images: *images}, nil
}
