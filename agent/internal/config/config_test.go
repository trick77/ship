package config

import (
	"errors"
	"io/fs"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	tok      = "0123456789abcdef0123456789abcdef"
	fileTok  = "fedcba9876543210fedcba9876543210"
	tokPath  = "/run/secrets/token"
	badPath  = "/run/secrets/missing"
	shortTok = "too-short-secret"
	spaceTok = "0123456789abcdef 0123456789abcdef"
	tabTok   = "fedcba9876543210\tfedcba9876543210"
)

func readFile(name string) ([]byte, error) {
	switch name {
	case tokPath:
		return []byte("  " + fileTok + "\n"), nil
	case "/run/secrets/tab":
		return []byte(tabTok + "\n"), nil
	case "/run/secrets/short":
		return []byte(shortTok + "\n"), nil
	}
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}

func load(vars map[string]string) (Config, error) {
	return Load(func(k string) string { return vars[k] }, readFile)
}

func TestDefaults(t *testing.T) {
	got, err := load(map[string]string{"BACKEND_DEPLOY_TOKEN": tok, "BACKEND_STACKS_DIR": "/srv/stacks/"})
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		Addr: ":8080", Token: tok, StacksDir: "/srv/stacks", Socket: "/var/run/docker.sock",
		WaitTimeout: 2 * time.Minute,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestAllSet(t *testing.T) {
	got, err := load(map[string]string{
		"BACKEND_ADDR": "127.0.0.1:9000", "BACKEND_DEPLOY_TOKEN_FILE": tokPath,
		"BACKEND_STACKS_DIR": "/srv//stacks/../stacks", "BACKEND_DOCKER_SOCKET": "/run/docker.sock",
		"BACKEND_WAIT_TIMEOUT": "90s", "BACKEND_HELPER_IMAGE": "ghcr.io/x/agent:1", "LOG_LEVEL": "debug",
		"BACKEND_DOCKER_CONFIG_FILE": "/root/.docker/config.json",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		Addr: "127.0.0.1:9000", Token: fileTok, StacksDir: "/srv/stacks", Socket: "/run/docker.sock",
		WaitTimeout: 90 * time.Second, HelperImage: "ghcr.io/x/agent:1", LogLevel: "debug",
		DockerLogin: "/root/.docker/config.json",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestFaults(t *testing.T) {
	base := func(extra map[string]string) map[string]string {
		m := map[string]string{"BACKEND_DEPLOY_TOKEN": tok, "BACKEND_STACKS_DIR": "/srv/stacks"}
		for k, v := range extra {
			if v == "" {
				delete(m, k)
			} else {
				m[k] = v
			}
		}
		return m
	}
	for _, tc := range []struct {
		name string
		vars map[string]string
		want []string
	}{
		{"no token", base(map[string]string{"BACKEND_DEPLOY_TOKEN": ""}),
			[]string{"BACKEND_DEPLOY_TOKEN or BACKEND_DEPLOY_TOKEN_FILE is required"}},
		{"both tokens", base(map[string]string{"BACKEND_DEPLOY_TOKEN_FILE": tokPath}),
			[]string{"BACKEND_DEPLOY_TOKEN and BACKEND_DEPLOY_TOKEN_FILE are both set"}},
		{"short token", base(map[string]string{"BACKEND_DEPLOY_TOKEN": shortTok}),
			[]string{"BACKEND_DEPLOY_TOKEN: the token is shorter than 32 bytes"}},
		{"short token file", base(map[string]string{"BACKEND_DEPLOY_TOKEN": "", "BACKEND_DEPLOY_TOKEN_FILE": "/run/secrets/short"}),
			[]string{"BACKEND_DEPLOY_TOKEN_FILE: the token is shorter than 32 bytes"}},
		{"token with a space", base(map[string]string{"BACKEND_DEPLOY_TOKEN": spaceTok}),
			[]string{"BACKEND_DEPLOY_TOKEN: the token contains whitespace"}},
		{"token file with a tab", base(map[string]string{"BACKEND_DEPLOY_TOKEN": "", "BACKEND_DEPLOY_TOKEN_FILE": "/run/secrets/tab"}),
			[]string{"BACKEND_DEPLOY_TOKEN_FILE: the token contains whitespace"}},
		{"unreadable token file", base(map[string]string{"BACKEND_DEPLOY_TOKEN": "", "BACKEND_DEPLOY_TOKEN_FILE": badPath}),
			[]string{"BACKEND_DEPLOY_TOKEN_FILE: open " + badPath}},
		{"no stacks dir", base(map[string]string{"BACKEND_STACKS_DIR": ""}),
			[]string{"BACKEND_STACKS_DIR is required"}},
		{"relative stacks dir", base(map[string]string{"BACKEND_STACKS_DIR": "stacks"}),
			[]string{`BACKEND_STACKS_DIR: "stacks" is not an absolute path`}},
		{"relative socket", base(map[string]string{"BACKEND_DOCKER_SOCKET": "docker.sock"}),
			[]string{`BACKEND_DOCKER_SOCKET: "docker.sock" is not an absolute path`}},
		{"relative docker config", base(map[string]string{"BACKEND_DOCKER_CONFIG_FILE": ".docker/config.json"}),
			[]string{`BACKEND_DOCKER_CONFIG_FILE: ".docker/config.json" is not an absolute path`}},
		{"bad wait timeout", base(map[string]string{"BACKEND_WAIT_TIMEOUT": "soon"}),
			[]string{"BACKEND_WAIT_TIMEOUT: \"soon\" is not a duration"}},
		{"zero wait timeout", base(map[string]string{"BACKEND_WAIT_TIMEOUT": "0s"}),
			[]string{"BACKEND_WAIT_TIMEOUT: must be positive"}},
		{"bad log level", base(map[string]string{"LOG_LEVEL": "loud"}),
			[]string{"LOG_LEVEL: \"loud\" is not one of"}},
		{"all at once", map[string]string{"BACKEND_DEPLOY_TOKEN": shortTok, "LOG_LEVEL": "loud"},
			[]string{"BACKEND_DEPLOY_TOKEN: the token", "BACKEND_STACKS_DIR is required", "LOG_LEVEL:"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := load(tc.vars)
			if err == nil {
				t.Fatalf("no error, got %+v", got)
			}
			if !reflect.DeepEqual(got, Config{}) {
				t.Fatalf("config on error = %+v", got)
			}
			msg := err.Error()
			for _, w := range tc.want {
				if !strings.Contains(msg, w) {
					t.Errorf("error %q lacks %q", msg, w)
				}
			}
			if n := len(strings.Split(msg, "\n")); n != len(tc.want) {
				t.Errorf("error has %d lines, want %d: %q", n, len(tc.want), msg)
			}
			for _, secret := range []string{tok, fileTok, shortTok, spaceTok, tabTok, "0123456789abcdef", "fedcba9876543210"} {
				if strings.Contains(msg, secret) {
					t.Errorf("error %q carries a token", msg)
				}
			}
		})
	}
}

func TestReadFileErrorWrapped(t *testing.T) {
	_, err := load(map[string]string{"BACKEND_DEPLOY_TOKEN_FILE": badPath, "BACKEND_STACKS_DIR": "/srv/stacks"})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v", err)
	}
}
