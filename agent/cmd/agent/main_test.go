package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/trick77/ship/agent/internal/config"
	"github.com/trick77/ship/agent/internal/docker"
)

type fakeDocker struct {
	out  string
	err  error
	args []string
}

func (f *fakeDocker) Run(_ context.Context, _ []string, args ...string) (docker.Output, error) {
	f.args = args
	return docker.Output{Stdout: []byte(f.out)}, f.err
}

// scripted answers each docker call by its first two args.
type scripted map[string]docker.Output

func (s scripted) Run(_ context.Context, _ []string, args ...string) (docker.Output, error) {
	o, ok := s[args[0]+" "+args[1]]
	if !ok {
		return docker.Output{}, &docker.ExitError{Code: 1, Stderr: "No such image"}
	}
	return o, nil
}

// A taken port is a failed start: serve returns the error, no line claims the agent came up.
func TestServePortTakenLogsNoStart(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	dir := t.TempDir()
	t.Setenv("PATH", dir) // no docker
	t.Setenv("BACKEND_ADDR", ln.Addr().String())
	t.Setenv("BACKEND_DEPLOY_TOKEN", strings.Repeat("t", 32))
	t.Setenv("BACKEND_DEPLOY_TOKEN_FILE", "")
	t.Setenv("BACKEND_STACKS_DIR", dir)
	t.Setenv("BACKEND_HELPER_IMAGE", "agent:test")
	t.Setenv("LOG_LEVEL", "info")
	f, err := os.Create(filepath.Join(dir, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	stderr, logger := os.Stderr, slog.Default()
	os.Stderr = f
	defer func() {
		os.Stderr = stderr
		slog.SetDefault(logger)
	}()

	if err := serve(); err == nil {
		t.Error("serve on a taken port = nil")
	}
	out, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	// The docker warning proves the log is captured.
	if !bytes.Contains(out, []byte("docker info printed no host name")) || bytes.Contains(out, []byte(`"started"`)) {
		t.Errorf("want the docker warning and no started, got %s", out)
	}
}

// The probe asks where the server listens: config.Load trims the value and takes a blank one as unset.
func TestProbeAddr(t *testing.T) {
	for in, want := range map[string]string{
		"": config.DefaultAddr, " ": config.DefaultAddr, ":9090 ": ":9090", "127.0.0.1:9090": "127.0.0.1:9090",
	} {
		getenv := func(name string) string { return map[string]string{"BACKEND_ADDR": in}[name] }
		if got := probeAddr(getenv); got != want {
			t.Errorf("probeAddr with BACKEND_ADDR=%q = %q, want %q", in, got, want)
		}
	}
}

func TestOwnImage(t *testing.T) {
	out := func(s string) docker.Output { return docker.Output{Stdout: []byte(s)} }
	const id = "sha256:6a586b8d"
	cases := []struct {
		name string
		d    scripted
		want string
	}{
		{"its repo's digest", scripted{
			"inspect --format": out("/agent\n" + id + " ghcr.io/trick77/ship-agent:latest\n"),
			"image inspect":    out(`["mirror.local/ship-agent@sha256:aa","ghcr.io/trick77/ship-agent@sha256:bb"]`),
		}, "ghcr.io/trick77/ship-agent@sha256:bb"},
		{"registry with a port", scripted{
			"inspect --format": out("/agent\n" + id + " reg.local:5000/agent\n"),
			"image inspect":    out(`["reg.local:5000/agent@sha256:cc"]`),
		}, "reg.local:5000/agent@sha256:cc"},
		{"docker.io written out", scripted{
			"inspect --format": out("/agent\n" + id + " docker.io/library/agent:latest\n"),
			"image inspect":    out(`["agent@sha256:dd"]`),
		}, "agent@sha256:dd"},
		// A tag may name another image by now: never the tag.
		{"built on the host: its id", scripted{
			"inspect --format": out("/agent\n" + id + " agent:dev\n"),
			"image inspect":    out(`[]`),
		}, id},
		{"started from the id: any digest", scripted{
			"inspect --format": out("/agent\n" + id + " " + id + "\n"),
			"image inspect":    out(`["ghcr.io/trick77/ship-agent@sha256:bb"]`),
		}, "ghcr.io/trick77/ship-agent@sha256:bb"},
		{"started from a short id: any digest", scripted{
			"inspect --format": out("/agent\n" + id + " 6a586b8d\n"),
			"image inspect":    out(`["bogus-entry","ghcr.io/trick77/ship-agent@sha256:bb"]`),
		}, "ghcr.io/trick77/ship-agent@sha256:bb"},
		{"re-tagged on the host: any digest", scripted{
			"inspect --format": out("/agent\n" + id + " agent:prod\n"),
			"image inspect":    out(`["ghcr.io/trick77/ship-agent@sha256:bb","mirror.local/ship-agent@sha256:aa"]`),
		}, "ghcr.io/trick77/ship-agent@sha256:bb"},
		{"digests unread: its id", scripted{"inspect --format": out("/agent\n" + id + " ghcr.io/x/agent:1\n")}, id},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			got, err := ownImage(context.Background(), tc.d, nil, "host", "/agent", slog.New(slog.NewTextHandler(&buf, nil)))
			if err != nil || got != tc.want {
				t.Fatalf("ownImage = %q, %v; want %q", got, err, tc.want)
			}
			if warned := strings.Contains(buf.String(), "level=WARN"); warned != (tc.name == "digests unread: its id") {
				t.Fatalf("log %q", buf.String())
			}
		})
	}
	if _, err := ownImage(context.Background(), scripted{}, nil, "host", "/agent", slog.Default()); err == nil {
		t.Fatal("no container: no error")
	}
	sidecar := scripted{"inspect --format": out("/vpn\n" + id + " vpn:1\n"), "image inspect": out(`["vpn@sha256:ee"]`)}
	if got, err := ownImage(context.Background(), sidecar, nil, "host", "/agent", slog.Default()); err == nil {
		t.Fatalf("another container's image %q taken for the agent's", got)
	}
}

func TestDaemonName(t *testing.T) {
	const id = "3f2a9c1b7d4e" // what os.Hostname() is inside a container
	cases := []struct {
		name, out string
		err       error
		want      string
		warn      bool
	}{
		{"daemon name", "web-01\n", nil, "web-01", false},
		{"docker fails", "", &docker.ExitError{Code: 1, Stderr: "Cannot connect"}, id, true},
		{"start error", "", errors.New("docker: exec: not found"), id, true},
		{"printed nothing", " \n", nil, id, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			d := &fakeDocker{out: tc.out, err: tc.err}
			got := daemonName(context.Background(), d, nil, id, slog.New(slog.NewTextHandler(&buf, nil)))
			if got != tc.want {
				t.Fatalf("host = %q, want %q", got, tc.want)
			}
			if !slices.Equal(d.args, []string{"info", "--format", "{{.Name}}"}) {
				t.Fatalf("args = %v", d.args)
			}
			if warned := strings.Contains(buf.String(), "level=WARN"); warned != tc.warn {
				t.Fatalf("log = %q, want a warning: %v", buf.String(), tc.warn)
			}
		})
	}
}
