// Command agent serves the deploy API of one docker host: its compose services, and pull + up of one of them.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"time"

	"github.com/trick77/ship/agent/internal/api"
	"github.com/trick77/ship/agent/internal/config"
	"github.com/trick77/ship/agent/internal/deploy"
	"github.com/trick77/ship/agent/internal/docker"
	"github.com/trick77/ship/agent/internal/inventory"
	"github.com/trick77/ship/agent/internal/stack"
	"github.com/trick77/ship/kit/env"
	"github.com/trick77/ship/kit/httpx"
	"github.com/trick77/ship/kit/logging"
	"github.com/trick77/ship/kit/run"
)

func main() {
	healthcheck := flag.Bool("healthcheck", false, "probe the running agent's /healthz and exit")
	read := flag.Bool("compose-read", false, "in a helper container: print the compose files named as JSON and exit")
	paths := flag.Bool("compose-paths", false, "in a helper container: print which paths below a root hold a symlink and exit")
	write := flag.Bool("compose-write", false, "in a helper container: replace a compose file by stdin and exit")
	flag.Parse()
	// The helpers get none of the agent's environment: before any config is loaded.
	switch {
	case *healthcheck:
		os.Exit(httpx.Healthcheck(httpx.LocalURL(probeAddr(os.Getenv), "/healthz")))
	case *read:
		os.Exit(exit(composeRead(flag.Args(), os.Stdout), os.Stderr))
	case *paths:
		os.Exit(exit(composePaths(flag.Args(), os.Stdout), os.Stderr))
	case *write:
		os.Exit(exit(composeWrite(flag.Args(), os.Stdin), os.Stderr))
	}
	if err := serve(); err != nil {
		slog.Error("agent failed", logging.Err(err))
		os.Exit(1)
	}
}

// exit prints a helper command's error and returns its exit code. A changed file has its own: the deploy tells it from
// a failed write.
func exit(err error, stderr io.Writer) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, stack.ErrChanged):
		_, _ = fmt.Fprintln(stderr, "compose.yaml changed")
		return deploy.ExitChanged
	}
	_, _ = fmt.Fprintln(stderr, err)
	return 1
}

// composeRead prints the files at paths as a JSON array of deploy.File.
func composeRead(paths []string, stdout io.Writer) error {
	files := make([]deploy.File, 0, len(paths))
	for _, p := range paths {
		b, symlink, err := stack.ReadFile(p)
		if err != nil {
			return err
		}
		files = append(files, deploy.File{Path: p, Symlink: symlink, Content: b})
	}
	return json.NewEncoder(stdout).Encode(files)
}

// composePaths prints those of the paths after the root, args[0], that have a symlink from the root down.
func composePaths(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("compose-paths: no root")
	}
	links, err := stack.Symlinks(args[0], args[1:])
	if err != nil {
		return err
	}
	for _, l := range links {
		if _, err := fmt.Fprintln(stdout, l); err != nil {
			return err
		}
	}
	return nil
}

// composeWrite replaces the one file named by what follows stdin's first two lines: the hex sha256 of the content the
// caller read before, and that of the new one. A docker client that dies mid-write ends stdin as a complete one does:
// only the hash tells the two apart.
func composeWrite(args []string, stdin io.Reader) error {
	if len(args) != 1 {
		return fmt.Errorf("compose-write: %d files, want 1", len(args))
	}
	const header = 2 * (sha256.Size*2 + 1)
	b, err := io.ReadAll(io.LimitReader(stdin, header+stack.MaxFile+1))
	if err != nil {
		return err
	}
	if len(b) > header+stack.MaxFile {
		return fmt.Errorf("compose-write: more than %d bytes to write", stack.MaxFile)
	}
	prev, rest, ok := bytes.Cut(b, []byte("\n"))
	if !ok || len(prev) != sha256.Size*2 {
		return errors.New("compose-write: stdin does not start with a sha256 line")
	}
	want, next, _ := bytes.Cut(rest, []byte("\n"))
	if sum := sha256.Sum256(next); hex.EncodeToString(sum[:]) != string(want) {
		return errors.New("input cut off")
	}
	return stack.WriteFile(args[0], string(prev), next)
}

// probeAddr is the address the server listens on, read as config.Load does. That alone: another setting's fault must
// not fail the probe.
func probeAddr(getenv func(string) string) string {
	return env.New(getenv).String("BACKEND_ADDR", config.DefaultAddr)
}

func setupLog(level string) (*slog.Logger, error) {
	return logging.Setup(logging.Options{Level: level, Format: logging.ECS, Service: "ship-agent"})
}

func serve() error {
	// At the default level first: a bad config is logged in the same format.
	if _, err := setupLog(""); err != nil {
		return err
	}
	cfg, err := config.Load(os.Getenv, os.ReadFile)
	if err != nil {
		return err
	}
	log, err := setupLog(cfg.LogLevel)
	if err != nil {
		return err
	}
	ctx, stop := run.Context(context.Background())
	defer stop()

	cli := docker.CLI{}
	env := docker.Env()
	host, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("hostname: %w", err)
	}
	helper := cfg.HelperImage
	if helper == "" {
		self := host
		// Unreadable or without an id: the hostname, docker's default for it is the container id.
		mountinfo, _ := os.ReadFile("/proc/self/mountinfo")
		if id := docker.SelfID(string(mountinfo)); id != "" {
			self = id
		}
		if helper, err = ownImage(ctx, cli, env, self, os.Args[0], log); err != nil {
			return fmt.Errorf("read the agent's own image (or set BACKEND_HELPER_IMAGE): %w", err)
		}
	}

	inv := inventory.Reader{Docker: cli, StacksDir: cfg.StacksDir, Hostname: host, Log: log}
	runner := deploy.New(ctx, deploy.Options{
		Docker: cli, Inventory: inv, HelperImage: helper, Socket: cfg.Socket,
		DockerLogin: cfg.DockerLogin, WaitTimeout: cfg.WaitTimeout, Log: log,
	})
	h := api.Handler(api.Options{
		Token: cfg.Token, Host: daemonName(ctx, cli, env, host, log), Inventory: inv, Deploys: runner, Log: log,
		AllowFrom: cfg.AllowFrom,
		Ready: func(ctx context.Context) error {
			_, err := cli.Run(ctx, env, "version", "--format", "{{.Server.Version}}")
			return err
		},
	})
	// Logged: a list that never reached the container (.env alone) would otherwise go unnoticed.
	allow := "everyone"
	if len(cfg.AllowFrom) > 0 {
		allow = fmt.Sprint(cfg.AllowFrom)
	}
	srv := httpx.NewServer(cfg.Addr, h)
	err = httpx.ServeReady(ctx, srv, 30*time.Second, func(net.Addr) {
		log.Info("started", "addr", cfg.Addr, "stacks_dir", cfg.StacksDir, "helper_image", helper, "allow_from", allow)
	})
	runner.Wait()
	if err == nil {
		log.Info("stopped")
	}
	return err
}

// ownImage is the image helpers run: the agent's own, as a ref the daemon can pull again, repo@digest from its
// RepoDigests (the same image exactly). Nothing on the host keeps an image a helper needs: no container runs it
// between deploys, a prune or a newer pull of the agent's tag drops it, and an image id cannot be pulled back (every
// deploy then failed at config with "No such image"). An image no registry knows (built on the host) has no digest:
// its id, never its tag: a tag may name another image by now, or pull a stranger's from Docker Hub, and the helper
// runs as root with the docker socket. For the same reason container must run exe, the agent's own command: in another
// container's network (network_mode: service:x) the id and the hostname found are that container's.
func ownImage(ctx context.Context, cli docker.Runner, env []string, container, exe string, log *slog.Logger) (string, error) {
	out, err := cli.Run(ctx, env, "inspect", "--format", "{{.Path}}\n{{.Image}} {{.Config.Image}}", container)
	if err != nil {
		return "", err
	}
	cmd, images, _ := strings.Cut(string(out.Stdout), "\n")
	f := strings.Fields(images)
	if len(f) == 0 {
		return "", errors.New("docker printed none")
	}
	if cmd != exe {
		return "", fmt.Errorf("container %s runs %q, not the agent (%q)", container, cmd, exe)
	}
	id, repo := f[0], ""
	if len(f) > 1 && f[1] != id && !strings.HasPrefix(f[1], "sha256:") {
		repo = docker.Repo(f[1])
	}
	out, err = cli.Run(ctx, env, "image", "inspect", "--format", "{{json .RepoDigests}}", id)
	var digests []string
	if err == nil {
		err = json.Unmarshal(out.Stdout, &digests)
	}
	if err != nil {
		log.Warn("agent image's digests unread, helpers run it by id: a prune then breaks deploys", "image_id", id,
			logging.Err(err))
		return id, nil
	}
	// Started from an id (a short one too) or a local re-tag, Config.Image names no repo of the image: any digest of
	// it will do, all name the same image.
	ref := id
	for _, d := range digests {
		r, _, ok := strings.Cut(d, "@")
		if ok && docker.Repo(r) == repo {
			return d, nil
		}
		if ok && ref == id {
			ref = d
		}
	}
	return ref, nil
}

// daemonName is the docker host's name for the inventory: inside a container os.Hostname() is the container id.
// When docker cannot tell, fallback (the hostname) stands in and a warning says so.
func daemonName(ctx context.Context, cli docker.Runner, env []string, fallback string, log *slog.Logger) string {
	out, err := cli.Run(ctx, env, "info", "--format", "{{.Name}}")
	if name := strings.TrimSpace(string(out.Stdout)); err == nil && name != "" {
		return name
	}
	log.Warn("docker info printed no host name, the inventory names the container's hostname", logging.Err(err),
		"host", fallback)
	return fallback
}
