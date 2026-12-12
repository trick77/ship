// Command agent serves the deploy API of one docker host: its compose services, and pull + up of one of them.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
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
		out, err := cli.Run(ctx, env, "inspect", "--format", "{{.Image}}", host)
		if err != nil {
			return fmt.Errorf("read the agent's own image (or set BACKEND_HELPER_IMAGE): %w", err)
		}
		if helper = strings.TrimSpace(string(out)); helper == "" {
			return errors.New("read the agent's own image (or set BACKEND_HELPER_IMAGE): docker printed none")
		}
	}

	inv := inventory.Reader{Docker: cli, StacksDir: cfg.StacksDir, Hostname: host}
	runner := deploy.New(ctx, deploy.Options{
		Docker: cli, Inventory: inv, HelperImage: helper, Socket: cfg.Socket, WaitTimeout: cfg.WaitTimeout, Log: log,
	})
	h := api.Handler(api.Options{
		Token: cfg.Token, Host: host, Inventory: inv, Deploys: runner, Log: log,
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
