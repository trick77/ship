// Package config reads the agent's settings from the environment.
package config

import (
	"net/netip"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/trick77/ship/kit/env"
	"github.com/trick77/ship/kit/logging"
)

// MinTokenLen is the shortest deploy token accepted, in bytes.
const MinTokenLen = 32

// Config is the agent's settings.
type Config struct {
	Addr        string        // BACKEND_ADDR
	Token       string        // BACKEND_DEPLOY_TOKEN, or the content of BACKEND_DEPLOY_TOKEN_FILE
	StacksDir   string        // BACKEND_STACKS_DIR: absolute host path, cleaned
	Socket      string        // BACKEND_DOCKER_SOCKET: host path of the docker socket
	DockerLogin string        // BACKEND_DOCKER_CONFIG_FILE: host path of a docker config.json; empty → no login
	WaitTimeout time.Duration // BACKEND_WAIT_TIMEOUT
	HelperImage string        // BACKEND_HELPER_IMAGE; empty → the agent's own image
	LogLevel    string        // LOG_LEVEL

	AllowFrom []netip.Prefix // BACKEND_ALLOW_FROM: the callers let in; empty → everyone
}

// DefaultAddr is BACKEND_ADDR's default.
const DefaultAddr = ":8080"

// Load reads the config through lookup (os.Getenv) and readFile (os.ReadFile) and reports every fault at once.
// No error text carries the token.
func Load(lookup func(string) string, readFile func(string) ([]byte, error)) (Config, error) {
	r := env.New(lookup)
	c := Config{
		Addr:        r.String("BACKEND_ADDR", DefaultAddr),
		Token:       token(r, lookup, readFile),
		StacksDir:   r.Required("BACKEND_STACKS_DIR"),
		Socket:      r.String("BACKEND_DOCKER_SOCKET", "/var/run/docker.sock"),
		DockerLogin: r.String("BACKEND_DOCKER_CONFIG_FILE", ""),
		WaitTimeout: r.Duration("BACKEND_WAIT_TIMEOUT", 2*time.Minute),
		HelperImage: r.String("BACKEND_HELPER_IMAGE", ""),
		LogLevel:    r.String("LOG_LEVEL", ""),
		AllowFrom:   allowFrom(r, "BACKEND_ALLOW_FROM"),
	}
	if c.StacksDir != "" {
		if !filepath.IsAbs(c.StacksDir) {
			r.Fail("BACKEND_STACKS_DIR: %q is not an absolute path", c.StacksDir)
		}
		c.StacksDir = filepath.Clean(c.StacksDir)
	}
	if !filepath.IsAbs(c.Socket) {
		r.Fail("BACKEND_DOCKER_SOCKET: %q is not an absolute path", c.Socket)
	}
	if c.DockerLogin != "" && !filepath.IsAbs(c.DockerLogin) {
		r.Fail("BACKEND_DOCKER_CONFIG_FILE: %q is not an absolute path", c.DockerLogin)
	}
	if c.WaitTimeout <= 0 {
		r.Fail("BACKEND_WAIT_TIMEOUT: must be positive")
	}
	if _, err := logging.ParseLevel(c.LogLevel); err != nil {
		r.Fail("LOG_LEVEL: %v", err)
	}
	if err := r.Err(); err != nil {
		return Config{}, err
	}
	return c, nil
}

func token(r *env.Reader, lookup func(string) string, readFile func(string) ([]byte, error)) string {
	const (
		direct = "BACKEND_DEPLOY_TOKEN"
		file   = "BACKEND_DEPLOY_TOKEN_FILE"
	)
	tok := strings.TrimSpace(lookup(direct))
	path := strings.TrimSpace(lookup(file))
	name := direct
	switch {
	case tok != "" && path != "":
		r.Fail("%s and %s are both set; set one", direct, file)
		return ""
	case tok == "" && path == "":
		r.Fail("%s or %s is required", direct, file)
		return ""
	case path != "":
		b, err := readFile(path)
		if err != nil {
			// The read error names the path and the cause, never the content.
			r.Fail("%s: %w", file, err)
			return ""
		}
		tok, name = strings.TrimSpace(string(b)), file
	}
	if len(tok) < MinTokenLen {
		r.Fail("%s: the token is shorter than %d bytes", name, MinTokenLen)
		return ""
	}
	// A bearer token cannot carry whitespace: the agent would start and never authenticate anyone.
	if strings.ContainsFunc(tok, unicode.IsSpace) {
		r.Fail("%s: the token contains whitespace", name)
		return ""
	}
	return tok
}
