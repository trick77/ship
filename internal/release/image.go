package release

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/trick77/ship/internal/config"
	"github.com/trick77/ship/internal/gitx"
	"github.com/trick77/ship/internal/pins"
)

// ociLabels are the image's org.opencontainers.image.* labels. created is HEAD's commit time, not the clock: a
// rebuild of the same commit gets the same labels.
func ociLabels(root, head, repo string, v Version) ([]string, error) {
	ct, err := gitx.Git(root, "log", "-1", "--format=%ct", head)
	if err != nil {
		return nil, err
	}
	sec, err := strconv.ParseInt(ct, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("commit time %q: %w", ct, err)
	}
	const p = "org.opencontainers.image."
	return []string{
		p + "version=" + v.String(),
		p + "revision=" + head,
		p + "source=https://github.com/" + repo,
		p + "created=" + time.Unix(sec, 0).UTC().Format(time.RFC3339),
	}, nil
}

// digestRef is name@digest of the index buildx pushed, read from its --metadata-file. A dry run pushed nothing:
// a placeholder stands in.
func digestRef(name, metaFile string, dry bool) (string, error) {
	if dry {
		return name + "@<digest>", nil
	}
	b, err := os.ReadFile(metaFile) //nolint:gosec // ship's own temp file
	if err != nil {
		return "", fmt.Errorf("image %s: buildx metadata: %w", name, err)
	}
	var m struct {
		Digest string `json:"containerimage.digest"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return "", fmt.Errorf("image %s: buildx metadata: %w", name, err)
	}
	if !strings.HasPrefix(m.Digest, "sha256:") {
		return "", fmt.Errorf("image %s: no digest in buildx metadata %s", name, b)
	}
	return name + "@" + m.Digest, nil
}

// trivyScan is how one scan of an image runs.
type trivyScan struct {
	// ignoreFile (absolute host path, "" for none) is trivyIgnore of the image's ship.yaml accept; its scan lists
	// what it suppressed, so a stale entry shows.
	ignoreFile string
	skip       []string // files left out: the image's vendored ones
	warn       bool     // list findings, never fail on them
}

// trivyArgs is the docker run of the pinned trivy image scanning ref's platform (an index holds several, trivy
// scans one): HIGH and CRITICAL with a fix available fail, unless the scan only warns.
// The image comes from ghcr, which the runner is logged in to already (no anonymous Docker Hub pull limit). The
// runner's docker login (ghcr, a private package) is mounted read-only: the container has none of its own.
// A named volume keeps the vulnerability DB across the images of one release.
func trivyArgs(ref, platform string, s trivyScan) []string {
	exit := "1"
	if s.warn {
		exit = "0"
	}
	args := []string{"run", "--rm", "-v", "ship-trivy-cache:/root/.cache/trivy"}
	if home, err := os.UserHomeDir(); err == nil {
		if cfg := filepath.Join(home, ".docker", "config.json"); fileExists(cfg) {
			args = append(args, "-v", cfg+":/root/.docker/config.json:ro")
		}
	}
	if s.ignoreFile != "" {
		args = append(args, "-v", s.ignoreFile+":"+trivyIgnorePath+":ro")
	}
	args = append(args, "ghcr.io/aquasecurity/trivy:"+pins.Trivy, "image", "--scanners", "vuln", "--no-progress", "--exit-code", exit,
		"--severity", "HIGH,CRITICAL", "--ignore-unfixed")
	if s.ignoreFile != "" {
		args = append(args, "--ignorefile", trivyIgnorePath, "--show-suppressed")
	}
	for _, f := range s.skip {
		args = append(args, "--skip-files", f)
	}
	return append(args, "--platform", platform, ref)
}

// trivyIgnorePath is where the ignore file is mounted; trivy reads the YAML format (paths, statement) only from a
// file ending in .yaml.
const trivyIgnorePath = "/ship/trivyignore.yaml"

// trivyIgnore is trivy's YAML ignore file for accept: each id, scoped to its path when it has one, with its why as
// the statement. ids are validated tokens; paths and whys are double-quoted (config keeps them free of control
// characters, strconv's escapes are YAML's).
func trivyIgnore(accept []config.Accept) []byte {
	var b strings.Builder
	b.WriteString("vulnerabilities:\n")
	for _, a := range accept {
		b.WriteString("  - id: " + a.ID + "\n")
		if a.Path != "" {
			b.WriteString("    paths:\n      - " + strconv.Quote(a.Path) + "\n")
		}
		b.WriteString("    statement: " + strconv.Quote(strings.TrimSpace(a.Why)) + "\n")
	}
	return []byte(b.String())
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}
