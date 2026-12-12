package docker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeDocker writes a shell script standing in for docker: it prints its args and two env vars, then exits with
// $FAKE_EXIT after writing $FAKE_STDERR to stderr.
func fakeDocker(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "docker")
	script := `#!/bin/sh
echo "args=$*"
echo "given=$GIVEN"
echo "parent=$PARENT_ONLY"
printf '%s' "$FAKE_STDERR" >&2
exit "${FAKE_EXIT:-0}"
`
	if err := os.WriteFile(p, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCLIRun(t *testing.T) {
	t.Setenv("PARENT_ONLY", "leaked")
	out, err := CLI{Path: fakeDocker(t)}.Run(context.Background(), []string{"GIVEN=yes"}, "ps", "-a", "--filter", "label=x y")
	if err != nil {
		t.Fatal(err)
	}
	want := "args=ps -a --filter label=x y\ngiven=yes\nparent=\n"
	if string(out.Stdout) != want || len(out.Stderr) != 0 {
		t.Fatalf("out = %q / %q, want %q", out.Stdout, out.Stderr, want)
	}
}

// Compose prints warnings on stderr and exits 0: a successful run must keep them.
func TestCLIRunStderrOnSuccess(t *testing.T) {
	env := []string{"FAKE_STDERR=WARN variable TAG is not set. Defaulting to a blank string.\n"}
	out, err := CLI{Path: fakeDocker(t)}.Run(context.Background(), env, "compose", "up")
	if err != nil {
		t.Fatal(err)
	}
	if want := "WARN variable TAG is not set. Defaulting to a blank string."; string(out.Stderr) != want {
		t.Fatalf("stderr = %q, want %q", out.Stderr, want)
	}
	if !strings.HasPrefix(string(out.Stdout), "args=compose up\n") {
		t.Fatalf("stdout = %q", out.Stdout)
	}
}

func TestCLIRunEmptyEnvInheritsNothing(t *testing.T) {
	t.Setenv("PARENT_ONLY", "leaked")
	out, err := CLI{Path: fakeDocker(t)}.Run(context.Background(), nil, "version")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out.Stdout), "parent=\n") {
		t.Fatalf("parent env inherited: %q", out)
	}
}

func TestCLIRunExitError(t *testing.T) {
	env := []string{"FAKE_EXIT=3", "FAKE_STDERR=" + strings.Repeat("x", 9000) + "no such container"}
	out, err := CLI{Path: fakeDocker(t)}.Run(context.Background(), env, "inspect", "nope")
	var exit *ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("err = %v, want *ExitError", err)
	}
	if exit.Code != 3 {
		t.Errorf("code = %d, want 3", exit.Code)
	}
	if len(exit.Stderr) != 8<<10 || !strings.HasSuffix(exit.Stderr, "no such container") {
		t.Errorf("stderr tail = %d bytes, ends %q", len(exit.Stderr), exit.Stderr[len(exit.Stderr)-20:])
	}
	if string(out.Stderr) != exit.Stderr || !strings.HasPrefix(string(out.Stdout), "args=inspect nope\n") {
		t.Errorf("output on exit = %q / %d bytes of stderr", out.Stdout, len(out.Stderr))
	}
	if !strings.Contains(err.Error(), "exit status 3") || !strings.Contains(err.Error(), "no such container") {
		t.Errorf("Error() = %q", err.Error())
	}
}

func TestCLIRunMissingBinary(t *testing.T) {
	_, err := CLI{Path: filepath.Join(t.TempDir(), "absent")}.Run(context.Background(), nil)
	var exit *ExitError
	if err == nil || errors.As(err, &exit) {
		t.Fatalf("err = %v, want a start error", err)
	}
}

func TestCLIDefaultPath(t *testing.T) {
	dir := t.TempDir()
	if err := os.Rename(fakeDocker(t), filepath.Join(dir, "docker")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	out, err := CLI{}.Run(context.Background(), nil, "info")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(out.Stdout), "args=info\n") {
		t.Fatalf("out = %q", out)
	}
}
