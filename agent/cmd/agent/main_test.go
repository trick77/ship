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
