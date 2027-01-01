package release

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/trick77/ship/internal/compose"
	"github.com/trick77/ship/internal/config"
	"github.com/trick77/ship/internal/gitx"
	"github.com/trick77/ship/internal/pins"
)

// A deploy agent reads these from the signed image: which image it is, and the compose file of its release.
const (
	imageLabel   = "io.github.trick77.ship.image"
	composeLabel = "io.github.trick77.ship.compose"
	// composeLabelMax bounds the encoded value: the label is one argument of docker, and Linux takes at most
	// 128 KiB in one.
	composeLabelMax = 96 << 10
)

// composeImg matches an image: line, or the key inside a flow mapping, as conform's pattern does.
var composeImg = regexp.MustCompile(`(?m)^\s*(?:[^#\n]*[{,]\s*)?image:\s+["']?([^\s"'#,}]+)`)

// ociLabels are the image's org.opencontainers.image.* labels. created is HEAD's commit time, not the clock: a
// rebuild of the same commit gets the same labels.
func ociLabels(root, head, repo string, v Version) ([]string, error) {
	created, err := commitTime(root, head)
	if err != nil {
		return nil, err
	}
	const p = "org.opencontainers.image."
	return []string{
		p + "version=" + v.String(),
		p + "revision=" + head,
		p + "source=https://github.com/" + repo,
		p + "created=" + created.Format(time.RFC3339),
	}, nil
}

// composePayload is composeLabel's value: compose.yaml at the repo's top in commit head, gzip + base64. "" without
// such a file, or when it names none of repo's own images. The same commit gives the same value.
func composePayload(root, head, repo string) (string, error) {
	// ls-tree, not a failing read: a missing file is an empty list, an error is git's.
	listed, err := gitx.Git(root, "ls-tree", "--full-tree", "--name-only", head, "--", "compose.yaml")
	if err != nil || listed == "" {
		return "", err
	}
	// Not gitx.Git, it trims: the payload is the file byte for byte.
	cmd := exec.Command("git", "cat-file", "blob", head+":compose.yaml") //nolint:gosec // git with ship's own arguments
	cmd.Dir = root
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("compose.yaml of %s: %w: %s", head, err, strings.TrimSpace(errb.String()))
	}
	if !namesOwnImage(out.Bytes(), repo) {
		return "", nil
	}
	var packed bytes.Buffer
	zw, err := gzip.NewWriterLevel(&packed, gzip.BestCompression) // its header has no name or time unless set
	if err != nil {
		return "", err
	}
	if _, err := zw.Write(out.Bytes()); err != nil {
		return "", err
	}
	if err := zw.Close(); err != nil {
		return "", err
	}
	payload := base64.StdEncoding.EncodeToString(packed.Bytes())
	if len(payload) > composeLabelMax {
		return "", fmt.Errorf("compose.yaml is %d bytes packed, the image label holds at most %d", len(payload), composeLabelMax)
	}
	return payload, nil
}

// namesOwnImage reports whether an image: line of compose file b names ghcr.io/<repo> or ghcr.io/<repo>-<suffix>.
func namesOwnImage(b []byte, repo string) bool {
	own := "ghcr.io/" + strings.ToLower(repo)
	for _, m := range composeImg.FindAllSubmatch(b, -1) {
		// A variable's default holds a colon of its own (:${TAG:-latest}), Repository would cut there.
		ref, _, _ := strings.Cut(string(m[1]), "$")
		name := strings.ToLower(compose.Repository(ref))
		if name == own || strings.HasPrefix(name, own+"-") {
			return true
		}
	}
	return false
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

// imageName is im's name in the registry, without a tag.
func imageName(repo string, im config.Image) string {
	return "ghcr.io/" + strings.ToLower(repo) + im.Suffix
}

// movingTagsSet reports whether every moving tag of names is on v's digest. An error is a failed lookup, neither yes
// nor no.
func movingTagsSet(root string, names []string, v Version) (bool, error) {
	for _, name := range names {
		want, err := remoteDigest(root, fmt.Sprintf("%s:%s", name, v))
		if err != nil {
			return false, err
		}
		for _, ref := range Moving(name, v) {
			got, err := remoteDigest(root, ref)
			if err != nil {
				return false, err
			}
			if got != want {
				return false, nil
			}
		}
	}
	return true, nil
}

// remoteDigest is the digest of the index (or manifest) ref names in the registry.
func remoteDigest(root, ref string) (string, error) {
	var stderr strings.Builder
	cmd := exec.Command("docker", "buildx", "imagetools", "inspect", ref, "--format", "{{.Manifest.Digest}}") //nolint:gosec // docker with ship's own arguments
	cmd.Dir, cmd.Stderr = root, &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("docker buildx imagetools inspect %s: %w: %s", ref, err, strings.TrimSpace(stderr.String()))
	}
	digest := strings.TrimSpace(string(out))
	if !strings.HasPrefix(digest, "sha256:") {
		return "", fmt.Errorf("docker buildx imagetools inspect %s: digest %q", ref, digest)
	}
	return digest, nil
}

// cacheBudget bounds all cache exports of a release together: those of several images must not add up to the Release
// workflow's 30 min step timeout. A release already close to it can still be hit during an export: it is out by then,
// the run red. A var for the tests.
var cacheBudget = 10 * time.Minute

// cacheExport is an image whose build cache is to be exported, and the docker call doing it.
type cacheExport struct {
	name string
	args []string
}

// cacheRef is name's place in the buildx cache backend. One scope per image: with the default scope the second
// image's export replaces the first's.
func cacheRef(name, cache string) string { return "type=" + cache + ",scope=" + name }

// cacheExportArgs is im's build once more, its only output the build cache. The job's builder still holds every layer,
// so nothing is built again; what decides a step's cache key (platforms, build args, target, context) must stay as in
// the release's build. Labels and attestations do not.
func cacheExportArgs(im config.Image, name, cache string, v Version) []string {
	args := []string{"buildx", "build", "--output", "type=cacheonly",
		"--platform", strings.Join(im.Platforms, ","),
		"--build-arg", "VERSION=" + v.String(),
		"-f", im.Containerfile}
	if im.Target != "" {
		args = append(args, "--target", im.Target)
	}
	ref := cacheRef(name, cache)
	return append(args, "--cache-from", ref, "--cache-to", ref+",mode=max", im.Context)
}

// exportCaches runs the exports within cacheBudget. A failed one only warns: it costs the next build time, the
// release's outcome stands.
func exportCaches(root string, dry bool, exports []cacheExport) {
	ctx, cancel := context.WithTimeout(context.Background(), cacheBudget)
	defer cancel()
	for _, e := range exports {
		err := runContext(ctx, root, dry, "docker", e.args...)
		if err != nil && ctx.Err() != nil {
			err = fmt.Errorf("the exports' %s are spent: %w", cacheBudget, err) // else only "signal: killed"
		}
		if err != nil {
			fmt.Printf("ship: warning: build cache of %s not exported: %v\n", e.name, err)
		}
	}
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
