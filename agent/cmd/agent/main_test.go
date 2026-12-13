package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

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

func TestOwnImage(t *testing.T) {
	out := func(s string) docker.Output { return docker.Output{Stdout: []byte(s)} }
	const id = "sha256:6a586b8d"
	cases := []struct {
		name string
		d    scripted
		want string
	}{
		{"its repo's digest", scripted{
			"inspect --format": out(id + " ghcr.io/trick77/ship-agent:latest\n"),
			"image inspect":    out(`["mirror.local/ship-agent@sha256:aa","ghcr.io/trick77/ship-agent@sha256:bb"]`),
		}, "ghcr.io/trick77/ship-agent@sha256:bb"},
		{"registry with a port", scripted{
			"inspect --format": out(id + " reg.local:5000/agent\n"),
			"image inspect":    out(`["reg.local:5000/agent@sha256:cc"]`),
		}, "reg.local:5000/agent@sha256:cc"},
		{"docker.io written out", scripted{
			"inspect --format": out(id + " docker.io/library/agent:latest\n"),
			"image inspect":    out(`["agent@sha256:dd"]`),
		}, "agent@sha256:dd"},
		// A tag may name another image by now: never the tag.
		{"built on the host: its id", scripted{
			"inspect --format": out(id + " agent:dev\n"),
			"image inspect":    out(`[]`),
		}, id},
		{"started from the id: any digest", scripted{
			"inspect --format": out(id + " " + id + "\n"),
			"image inspect":    out(`["ghcr.io/trick77/ship-agent@sha256:bb"]`),
		}, "ghcr.io/trick77/ship-agent@sha256:bb"},
		{"digests unread: its id", scripted{"inspect --format": out(id + " ghcr.io/x/agent:1\n")}, id},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			got, err := ownImage(context.Background(), tc.d, nil, "host", slog.New(slog.NewTextHandler(&buf, nil)))
			if err != nil || got != tc.want {
				t.Fatalf("ownImage = %q, %v; want %q", got, err, tc.want)
			}
			if warned := strings.Contains(buf.String(), "level=WARN"); warned != (tc.name == "digests unread: its id") {
				t.Fatalf("log %q", buf.String())
			}
		})
	}
	if _, err := ownImage(context.Background(), scripted{}, nil, "host", slog.Default()); err == nil {
		t.Fatal("no container: no error")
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
