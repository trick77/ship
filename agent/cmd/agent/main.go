// Command agent serves the deploy API of one docker host: its compose services, and pull + up of one of them.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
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
	"github.com/trick77/ship/kit/env"
	"github.com/trick77/ship/kit/httpx"
	"github.com/trick77/ship/kit/logging"
	"github.com/trick77/ship/kit/run"
)

func main() {
	healthcheck := flag.Bool("healthcheck", false, "probe the running agent's /healthz and exit")
	flag.Parse()
	if *healthcheck {
		os.Exit(httpx.Healthcheck(httpx.LocalURL(probeAddr(os.Getenv), "/healthz")))
	}
	if err := serve(); err != nil {
		slog.Error("agent failed", logging.Err(err))
		os.Exit(1)
	}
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
