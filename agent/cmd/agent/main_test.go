package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/trick77/ship/agent/internal/config"
	"github.com/trick77/ship/agent/internal/deploy"
	"github.com/trick77/ship/agent/internal/docker"
	"github.com/trick77/ship/agent/internal/stack"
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

func TestComposeRead(t *testing.T) {
	dir := t.TempDir()
	file, link := filepath.Join(dir, "compose.yaml"), filepath.Join(dir, "link.yaml")
	if err := os.WriteFile(file, []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := composeRead([]string{file, link}, &out); err != nil {
		t.Fatal(err)
	}
	var files []map[string]any
	if err := json.Unmarshal(out.Bytes(), &files); err != nil {
		t.Fatal(err)
	}
	const content = "c2VydmljZXM6IHt9Cg=="
	if len(files) != 2 || files[0]["path"] != file || files[0]["symlink"] != false || files[0]["content"] != content ||
		files[1]["path"] != link || files[1]["symlink"] != true || files[1]["content"] != content {
		t.Fatalf("printed %s", out.String())
	}
	out.Reset()
	if err := composeRead([]string{file, filepath.Join(dir, "gone")}, &out); err == nil || out.Len() != 0 {
		t.Fatalf("a missing file: %v, printed %s", err, out.String())
	}
}

func TestComposePaths(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc", filepath.Join(dir, "conf")); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := composePaths([]string{dir, dir + "/data", dir + "/conf/passwd"}, &out); err != nil {
		t.Fatal(err)
	}
	if out.String() != dir+"/conf/passwd\n" {
		t.Fatalf("printed %q", out.String())
	}
	for _, args := range [][]string{nil, {dir, "/etc/passwd"}} {
		if err := composePaths(args, &out); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
}

func TestComposeWrite(t *testing.T) {
	line := func(content string) string {
		sum := sha256.Sum256([]byte(content))
		return hex.EncodeToString(sum[:]) + "\n"
	}
	header := line("old\n") + line("new\nfile\n")
	big := strings.Repeat("x", stack.MaxFile+1)
	for _, tc := range []struct {
		name, stdin, want string
		code              int
		stderr            string
	}{
		{"written", header + "new\nfile\n", "new\nfile\n", 0, ""},
		{"changed since", line("other") + line("new\n") + "new\n", "old\n", deploy.ExitChanged, "compose.yaml changed\n"},
		{"cut off", header + "new\nfi", "old\n", 1, "input cut off\n"},
		{"cut off after the header", header, "old\n", 1, "input cut off\n"},
		{"cut off in the header", header[:100], "old\n", 1, "input cut off\n"},
		{"cut off after the first line", line("old\n"), "old\n", 1, "input cut off\n"},
		{"too large", line("old\n") + line(big) + big, "old\n", 1, "compose-write: more than 1048576 bytes to write\n"},
		{"no hash line", "new\nfile\n", "old\n", 1, "compose-write: stdin does not start with a sha256 line\n"},
		{"nothing", "", "old\n", 1, "compose-write: stdin does not start with a sha256 line\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "compose.yaml")
			if err := os.WriteFile(file, []byte("old\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			if code := exit(composeWrite([]string{file}, strings.NewReader(tc.stdin)), &stderr); code != tc.code {
				t.Fatalf("exit %d, want %d: %s", code, tc.code, stderr.String())
			}
			if stderr.String() != tc.stderr {
				t.Fatalf("stderr %q", stderr.String())
			}
			got, err := os.ReadFile(file) //nolint:gosec // the test's own file
			if err != nil || string(got) != tc.want {
				t.Fatalf("file %q, %v; want %q", got, err, tc.want)
			}
		})
	}
	if code := exit(composeWrite(nil, strings.NewReader("")), &bytes.Buffer{}); code != 1 {
		t.Fatalf("no file named: exit %d", code)
	}
}
