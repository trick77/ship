// Command agent serves the deploy API of one docker host: its compose services, and pull + up of one of them.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/trick77/ship/agent/internal/api"
	"github.com/trick77/ship/agent/internal/config"
	"github.com/trick77/ship/agent/internal/deploy"
	"github.com/trick77/ship/agent/internal/docker"
	"github.com/trick77/ship/agent/internal/inventory"
	"github.com/trick77/ship/kit/httpx"
	"github.com/trick77/ship/kit/logging"
	"github.com/trick77/ship/kit/run"
	"github.com/trick77/ship/kit/version"
)

func main() {
	healthcheck := flag.Bool("healthcheck", false, "probe the running agent's /healthz and exit")
	flag.Parse()
	if *healthcheck {
		addr := os.Getenv("BACKEND_ADDR")
		if addr == "" {
			addr = config.DefaultAddr
		}
		os.Exit(httpx.Healthcheck(httpx.LocalURL(addr, "/healthz")))
	}
	if err := serve(); err != nil {
		fmt.Fprintln(os.Stderr, "agent:", err)
		os.Exit(1)
	}
}

func serve() error {
	cfg, err := config.Load(os.Getenv, os.ReadFile)
	if err != nil {
		return err
	}
	log, err := logging.Setup(logging.Options{Level: cfg.LogLevel})
	if err != nil {
		return err
	}
	ctx, stop := run.Context(context.Background())
	defer stop()

	cli := docker.CLI{}
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	host, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("hostname: %w", err)
	}
	helper := cfg.HelperImage
	if helper == "" {
		if helper, err = ownImage(ctx, cli, env, host, log); err != nil {
			return fmt.Errorf("read the agent's own image (or set BACKEND_HELPER_IMAGE): %w", err)
		}
	}

	inv := inventory.Reader{Docker: cli, StacksDir: cfg.StacksDir, Hostname: host}
	runner := deploy.New(ctx, deploy.Options{
		Docker: cli, Inventory: inv, HelperImage: helper, Socket: cfg.Socket, WaitTimeout: cfg.WaitTimeout, Log: log,
	})
	h := api.Handler(api.Options{
		Token: cfg.Token, Host: daemonName(ctx, cli, env, host, log), Inventory: inv, Deploys: runner, Log: log,
		Ready: func(ctx context.Context) error {
			_, err := cli.Run(ctx, env, "version", "--format", "{{.Server.Version}}")
			return err
		},
	})
	log.Info("agent starting", "version", version.String(), "addr", cfg.Addr, "stacks_dir", cfg.StacksDir,
		"helper_image", helper)
	err = httpx.Serve(ctx, httpx.NewServer(cfg.Addr, h), 30*time.Second)
	runner.Wait()
	return err
}

// ownImage is the image helpers run: the agent's own, as a ref the daemon can pull again, repo@digest from its
// RepoDigests (the same image exactly). Nothing on the host keeps an image a helper needs: no container runs it
// between deploys, a prune or a newer pull of the agent's tag drops it, and an image id cannot be pulled back (every
// deploy then failed at config with "No such image"). An image no registry knows (built on the host) has no digest:
// its id, never its tag: a tag may name another image by now, or pull a stranger's from Docker Hub, and the helper
// runs as root with the docker socket.
func ownImage(ctx context.Context, cli docker.Runner, env []string, container string, log *slog.Logger) (string, error) {
	out, err := cli.Run(ctx, env, "inspect", "--format", "{{.Image}} {{.Config.Image}}", container)
	if err != nil {
		return "", err
	}
	f := strings.Fields(string(out.Stdout))
	if len(f) == 0 {
		return "", errors.New("docker printed none")
	}
	id, repo := f[0], ""
	// Started from an id: Config.Image names no repo, any digest of the image will do.
	if len(f) > 1 && f[1] != id && !strings.HasPrefix(f[1], "sha256:") {
		repo = repoOf(f[1])
	}
	out, err = cli.Run(ctx, env, "image", "inspect", "--format", "{{json .RepoDigests}}", id)
	var digests []string
	if err == nil {
		err = json.Unmarshal(out.Stdout, &digests)
	}
	if err != nil {
		log.Warn("agent image's digests unread, helpers run it by id: a prune then breaks deploys", "image", id,
			"error", err)
		return id, nil
	}
	for _, d := range digests {
		if r, _, ok := strings.Cut(d, "@"); ok && (repo == "" || repoOf(r) == repo) {
			return d, nil
		}
	}
	return id, nil
}

// repoOf is ref's repository without tag or digest, in Docker's familiar form: docker.io/library/x and x are one
// repo (RepoDigests and a compose file's image: may write it either way).
func repoOf(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	if i := strings.LastIndexByte(ref, ':'); i > strings.LastIndexByte(ref, '/') {
		ref = ref[:i]
	}
	for _, p := range []string{"docker.io/", "index.docker.io/"} {
		ref = strings.TrimPrefix(ref, p)
	}
	return strings.TrimPrefix(ref, "library/")
}

// daemonName is the docker host's name for the inventory: inside a container os.Hostname() is the container id.
// When docker cannot tell, fallback (the hostname) stands in and a warning says so.
func daemonName(ctx context.Context, cli docker.Runner, env []string, fallback string, log *slog.Logger) string {
	out, err := cli.Run(ctx, env, "info", "--format", "{{.Name}}")
	if name := strings.TrimSpace(string(out.Stdout)); err == nil && name != "" {
		return name
	}
	log.Warn("docker info printed no host name, the inventory names the container's hostname", "error", err,
		"host", fallback)
	return fallback
}
