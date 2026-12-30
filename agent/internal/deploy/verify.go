package deploy

import (
	"context"
	"time"
)

// What a release's signature must say. ship's reusable release workflow signs every consumer's images, so the identity
// is its, not the consumer's: the consumer shows in the workflow-repository claim (seen on ghcr.io/trick77/loom:0.19.7).
// Consts, on purpose: nothing an operator or a request sets loosens the check.
const (
	signIdentity = "https://github.com/trick77/ship/.github/workflows/release.yaml@refs/heads/master"
	signIssuer   = "https://token.actions.githubusercontent.com"
	signRef      = "refs/heads/master"
	trustedRoot  = "/usr/local/share/sigstore/trusted_root.json"

	verifyTimeout = 2 * time.Minute
)

// signed is an image and what its signature must vouch for.
type signed struct {
	name, digest string
	repo         string // Owner/Repo as GitHub spells it: cosign compares exactly
	revision     string
}

func (s signed) ref() string { return s.name + "@" + s.digest }

// verifySignature proves s was built and signed by a release of s.repo; step names the helper. A var for the trial
// build alone (trial.go).
var verifySignature = (*Runner).cosignVerify

func (r *Runner) cosignVerify(ctx context.Context, d *Deploy, out *tail, step string, s signed) error {
	ctx, cancel := context.WithTimeout(ctx, verifyTimeout)
	defer cancel()
	name := helperName(d, step)
	_, err := r.runHelper(ctx, out, name, "verify", nil, verifyArgs(r.o, d.Project, name, s))
	return short(ctx, err)
}

// verifyArgs builds `docker run` for cosign. On the default network, to read the signature from the registry: so
// neither the docker socket nor the stack's files are in there.
func verifyArgs(o Options, project, name string, s signed) []string {
	args := []string{
		"run", "--rm", "--name", name,
		"--label", helperProjectLabel + "=" + project, "--label", helperStepLabel + "=verify",
		"--user", "0:0", "--cap-drop", "ALL", "--cap-add", "DAC_READ_SEARCH",
		"--read-only", "--security-opt", "no-new-privileges", "--no-healthcheck",
		"--tmpfs", "/tmp", "-e", "HOME=/tmp", "-e", "DOCKER_CONFIG=/tmp/.docker",
	}
	args = append(args, loginMount(o)...)
	return append(args,
		"--entrypoint", "/usr/local/bin/cosign", "--pull", "missing", o.HelperImage,
		"verify", "--trusted-root", trustedRoot,
		"--certificate-identity", signIdentity,
		"--certificate-oidc-issuer", signIssuer,
		"--certificate-github-workflow-repository", s.repo,
		"--certificate-github-workflow-ref", signRef,
		"--certificate-github-workflow-sha", s.revision,
		s.ref())
}
