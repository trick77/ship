// Package docker runs the docker CLI, the agent's only way to the daemon.
package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
)

// stderrTail caps the stderr a run keeps: the end holds the error, the rest is progress noise.
const stderrTail = 8 << 10

// Runner runs the docker CLI. The agent never talks to the daemon any other way.
type Runner interface {
	// Run executes `docker <args...>` with exactly env as its environment and returns its output, on success too:
	// compose writes progress and warnings to stderr and exits 0.
	// A non-zero exit is an *ExitError carrying the exit code and the tail of stderr; Output is filled then as well.
	Run(ctx context.Context, env []string, args ...string) (Output, error)
}

// Output is what a docker run printed. Stderr is trimmed and holds at most its last 8 KiB.
type Output struct {
	Stdout, Stderr []byte
}

// ExitError is a docker run that exited non-zero.
type ExitError struct {
	Code   int
	Stderr string
}

func (e *ExitError) Error() string {
	return fmt.Sprintf("docker: exit status %d: %s", e.Code, e.Stderr)
}

// CLI runs the docker binary at Path ("docker" from PATH when empty).
type CLI struct {
	Path string
}

// Run implements Runner.
func (c CLI) Run(ctx context.Context, env []string, args ...string) (Output, error) {
	path := c.Path
	if path == "" {
		path = "docker"
	}
	cmd := exec.CommandContext(ctx, path, args...) //nolint:gosec // the docker CLI, by design
	// A nil Env would inherit the agent's environment; the caller's env is all docker gets.
	cmd.Env = append([]string{}, env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	out := Output{Stdout: stdout.Bytes(), Stderr: tail(stderr.Bytes())}
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		return out, &ExitError{Code: exit.ExitCode(), Stderr: string(out.Stderr)}
	case err != nil:
		return Output{}, fmt.Errorf("docker: %w", err)
	}
	return out, nil
}

func tail(b []byte) []byte {
	b = bytes.TrimSpace(b)
	if len(b) > stderrTail {
		b = b[len(b)-stderrTail:]
	}
	return b
}
