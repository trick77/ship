package deploy

import (
	"slices"
	"strings"
	"testing"
)

// The arguments are the trust: whatever loosens them must change this test. Read off a run, so the default verifier is
// what is tested, not a function beside it.
func TestDefaultVerifierRunsCosign(t *testing.T) {
	h := newHost(t)
	got := h.deploy()
	calls := h.d.called("verify")
	if got.State != Done || len(calls) != 2 {
		t.Fatalf("got %+v, verify %v", got, calls)
	}
	if want := []string{
		"run", "--rm", "--name", "ship-deploy-" + got.ID + "-verify-2",
		"--label", "ship.deploy.project=p", "--label", "ship.deploy.step=verify",
		"--user", "0:0", "--cap-drop", "ALL", "--cap-add", "DAC_READ_SEARCH",
		"--read-only", "--security-opt", "no-new-privileges", "--no-healthcheck",
		"--tmpfs", "/tmp", "-e", "HOME=/tmp", "-e", "DOCKER_CONFIG=/tmp/.docker",
		"--mount", "type=bind,source=/root/login.json,target=/tmp/.docker/config.json,readonly",
		"--entrypoint", "/usr/local/bin/cosign", "--pull", "missing", "sha256:agent",
		"verify", "--trusted-root", "/usr/local/share/sigstore/trusted_root.json",
		"--certificate-identity", "https://github.com/trick77/ship/.github/workflows/release.yaml@refs/heads/master",
		"--certificate-oidc-issuer", "https://token.actions.githubusercontent.com",
		// As the source label spells it: cosign compares exactly.
		"--certificate-github-workflow-repository", "Owner/App",
		"--certificate-github-workflow-ref", "refs/heads/master",
		"--certificate-github-workflow-sha", revision,
		appName + "@" + digestOf(appName),
	}; !slices.Equal(calls[0], want) {
		t.Errorf("args =\n%q\nwant\n%q", calls[0], want)
	}
	if last := calls[1][len(calls[1])-1]; last != webName+"@"+digestOf(webName) {
		t.Errorf("second verify is of %s", last)
	}
}

func TestVerifyWithoutLogin(t *testing.T) {
	args := verifyArgs(Options{HelperImage: "sha256:agent"}, "p", "x", signed{name: appName, digest: digestOf(appName)})
	if s := strings.Join(args, " "); strings.Contains(s, "--mount") || strings.Contains(s, "docker.sock") {
		t.Fatalf("args = %v", args)
	}
}
