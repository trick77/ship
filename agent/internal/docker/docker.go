// Package docker runs the docker CLI, the agent's only way to the daemon.
package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
)

// stderrTail caps the stderr an ExitError carries: the end holds the error, the rest is progress noise.
const stderrTail = 2048

// Runner runs the docker CLI. The agent never talks to the daemon any other way.
type Runner interface {
	// Run executes `docker <args...>` with exactly env as its environment and returns stdout.
	// A non-zero exit is an *ExitError carrying the exit code and the tail of stderr.
	Run(ctx context.Context, env []string, args ...string) ([]byte, error)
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
func (c CLI) Run(ctx context.Context, env []string, args ...string) ([]byte, error) {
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
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		return stdout.Bytes(), &ExitError{Code: exit.ExitCode(), Stderr: tail(stderr.Bytes())}
	case err != nil:
		return nil, fmt.Errorf("docker: %w", err)
	}
	return stdout.Bytes(), nil
}

func tail(b []byte) string {
	b = bytes.TrimSpace(b)
	if len(b) > stderrTail {
		b = b[len(b)-stderrTail:]
	}
	return string(b)
}
