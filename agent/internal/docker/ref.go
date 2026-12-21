package docker

import (
	"os"
	"strings"
)

// Env is the docker CLI's environment: PATH finds its binary and credential helpers, HOME its config (~/.docker:
// plugins, registry auth). Nothing of the agent's own environment (BACKEND_*, the token) reaches docker.
func Env() []string {
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
}

// Repo is ref's repository without tag or digest, in Docker's familiar form: docker.io/library/x, docker.io/x and x
// are one repo (RepoDigests and a compose file's image: may write it either way). A colon before the last slash is
// a registry port, not a tag.
func Repo(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	if i := strings.LastIndexByte(ref, ':'); i > strings.LastIndexByte(ref, '/') {
		ref = ref[:i]
	}
	for _, p := range []string{"docker.io/", "index.docker.io/"} {
		ref = strings.TrimPrefix(ref, p)
	}
	return strings.TrimPrefix(ref, "library/")
}
