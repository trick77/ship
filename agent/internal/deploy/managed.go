package deploy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/trick77/ship/agent/internal/docker"
	"github.com/trick77/ship/agent/internal/inventory"
	"github.com/trick77/ship/agent/internal/stack"
)

// File is one compose file as the read helper (`agent -compose-read`) prints it.
type File struct {
	Path    string `json:"path"`
	Symlink bool   `json:"symlink"` // Path itself is a symlink
	Content []byte `json:"content"`
}

// ExitChanged is the write helper's (`agent -compose-write`) exit code for a file that is not the one read before.
const ExitChanged = 3

// Labels ship's release writes into an image.
const (
	revisionLabel = "org.opencontainers.image.revision"
	sourceLabel   = "org.opencontainers.image.source"
	imageLabel    = "io.github.trick77.ship.image"
	composeLabel  = "io.github.trick77.ship.compose"
)

// sourcePrefix opens an image's source label. A var for the trial build alone (trial.go).
var sourcePrefix = "https://github.com/"

var (
	exactVersion = regexp.MustCompile(`^v?\d+\.\d+\.\d+$`)
	commitSHA    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	ownerRepo    = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)

	errFileChanged = errors.New("compose.yaml changed during deploy")
)

// managedRun is one deploy of a managed stack: the release's own compose file, taken from its signed image, replaces
// the installed one, and the whole project follows.
type managedRun struct {
	r         *Runner
	d         *Deploy
	t         inventory.Target
	out       *tail
	file      string
	installed []byte // the file as read at the start
	marker    stack.Marker
	version   string // without a leading v

	images map[string]release // verified own images by name
	pinned []string           // the refs own images must have in the resolved config
	helper int                // numbers the helpers of the steps that repeat
}

// release is a verified own image: its labels can be trusted.
type release struct {
	signed
	version string
	compose string // the label as it stands
}

// readFiles reads t's compose files in a helper.
func (r *Runner) readFiles(d *Deploy, t inventory.Target, out *tail, step string) ([]File, error) {
	stdout, err := r.fileHelper(r.ctx, d, out, step, nil,
		readArgs(r.o, t, helperName(d, step), append([]string{"-compose-read"}, t.ConfigFiles...)))
	if err != nil {
		return nil, err
	}
	var files []File
	if err := json.Unmarshal(stdout, &files); err != nil {
		return nil, fmt.Errorf("read helper: %w", err)
	}
	if len(files) != len(t.ConfigFiles) {
		return nil, fmt.Errorf("read helper: %d files, want %d", len(files), len(t.ConfigFiles))
	}
	return files, nil
}

// fileHelper runs a helper that runs the agent binary, under ctx and a timeout, and returns its stdout.
func (r *Runner) fileHelper(ctx context.Context, d *Deploy, out *tail, step string, stdin []byte, args []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, configTimeout)
	defer cancel()
	stdout, err := r.runHelper(ctx, out, helperName(d, step), step, stdin, args)
	if e, ok := errors.AsType[*docker.ExitError](err); ok && stdin != nil && e.Code == ExitChanged && ctx.Err() == nil {
		return nil, errFileChanged
	}
	return stdout, short(ctx, err)
}

// isManaged tells whether any of files carries the marker line, a broken one included: that is a fault to report, not
// an unmanaged stack.
func isManaged(files []File) bool {
	return slices.ContainsFunc(files, func(f File) bool {
		_, _, ok, err := stack.Parse(f.Content)
		return ok || err != nil
	})
}

// managed is steps for a managed stack. Until the write a failure leaves file and containers as they were, and nothing
// needs a re-tag: own images are pulled by exact version.
func (r *Runner) managed(d *Deploy, t inventory.Target, req Request, out *tail, files []File) (string, Snapshot, error) {
	if len(files) != 1 {
		return t.Image, Snapshot{}, fmt.Errorf("a managed stack has one compose file, this one has %d", len(files))
	}
	if files[0].Symlink {
		return t.Image, Snapshot{}, errors.New("compose.yaml is a symlink, a managed stack's must be a file")
	}
	body, m, _, err := stack.Parse(files[0].Content)
	if err != nil {
		return t.Image, Snapshot{}, fmt.Errorf("compose.yaml: %s", strings.TrimPrefix(err.Error(), "stack: "))
	}
	if !m.Intact(body) {
		return t.Image, Snapshot{}, errors.New("compose.yaml has local changes")
	}
	if !exactVersion.MatchString(req.ExpectVersion) {
		return t.Image, Snapshot{}, errors.New("a managed stack deploys an exact version (expect_version)")
	}
	name, ok := stack.Own(t.Image, m.Repo)
	if !ok {
		return t.Image, Snapshot{}, fmt.Errorf("service %s runs %s, not an image of %s", t.Service, t.Image, m.Repo)
	}
	siblings, err := r.siblings(t.Project)
	if err != nil {
		return t.Image, Snapshot{}, err
	}
	if slices.ContainsFunc(siblings, func(s inventory.Target) bool { return s.Reason == inventory.ReasonSelf }) {
		return t.Image, Snapshot{}, errors.New("the agent does not deploy its own stack")
	}
	run := &managedRun{
		r: r, d: d, t: t, out: out, file: files[0].Path, installed: files[0].Content, marker: m,
		version: strings.TrimPrefix(req.ExpectVersion, "v"), images: map[string]release{},
	}
	if m.Version == run.version {
		return run.again(siblings)
	}
	return run.install(name)
}

// siblings are the services of project, t's own included.
func (r *Runner) siblings(project string) ([]inventory.Target, error) {
	ctx, cancel := context.WithTimeout(r.ctx, listTimeout)
	defer cancel()
	all, err := r.o.Inventory.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the stack's services: %w", err)
	}
	return slices.DeleteFunc(slices.Clone(all), func(t inventory.Target) bool { return t.Project != project }), nil
}

// lastRunDone tells whether the newest finished run of project the ring holds ended well. None there (the agent
// restarted) is no: an `up` too many does no harm.
func (r *Runner) lastRunDone(project string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, d := range slices.Backward(r.ring) {
		if d.Project == project && d.State.terminal() {
			return d.State == Done
		}
	}
	return false
}

// again is the deploy of the version the file holds already: nothing to do when it runs, else (an earlier `up`
// failed) the installed file is brought up once more.
func (m *managedRun) again(siblings []inventory.Target) (string, Snapshot, error) {
	var now *inventory.Target
	fine := m.r.lastRunDone(m.t.Project)
	for i, s := range siblings {
		if s.Service == m.t.Service {
			now = &siblings[i]
		}
		if _, own := stack.Own(s.Image, m.marker.Repo); own &&
			(!sameVersion(s.Version, m.version) || s.State != "running" || s.Health != "" && s.Health != "healthy") {
			fine = false
		}
	}
	if fine && now != nil {
		m.out.write("release " + m.version + " already installed\n")
		return now.Image, snapshot(*now), nil
	}
	// `up` never pulls, and a prune may have dropped an image. The file is intact and pins digests: nothing unverified
	// can come.
	if err := m.pullMissing(m.installed); err != nil {
		return m.t.Image, Snapshot{}, err
	}
	services, err := m.services("services", nil)
	if err != nil {
		return m.t.Image, Snapshot{}, fmt.Errorf("config: %w", err)
	}
	after, err := m.up(m.installed, services)
	return m.t.Image, after, err
}

// install brings the stack to the release whose image name (the target's own) carries the compose file.
func (m *managedRun) install(name string) (string, Snapshot, error) {
	img, err := m.verified(name)
	if err != nil {
		return m.t.Image, Snapshot{}, err
	}
	ref := m.pin(img)
	draft, err := m.draft(img)
	if err != nil {
		return ref, Snapshot{}, err
	}
	resolved, err := m.config("config-draft", draft)
	if err != nil {
		return ref, Snapshot{}, err
	}
	services, err := m.guard(draft, img.revision)
	if err != nil {
		return ref, Snapshot{}, err
	}
	final, err := m.pinThirdParty(draft, resolved)
	if err != nil {
		return ref, Snapshot{}, err
	}
	final = stack.Append(final, m.marker.Repo, m.version)
	if _, err := m.config("config-final", final); err != nil {
		return ref, Snapshot{}, err
	}
	if err := m.write(final); err != nil {
		return ref, Snapshot{}, err
	}
	after, err := m.up(final, services)
	return ref, after, err
}

// verified pulls the release's image name and checks its signature and labels.
func (m *managedRun) verified(name string) (release, error) {
	if img, ok := m.images[name]; ok {
		return img, nil
	}
	tagged := name + ":" + m.version
	if err := m.pullOwn(tagged); err != nil {
		return release{}, fmt.Errorf("pull %s: %w", tagged, err)
	}
	local, err := m.inspect(tagged)
	if err != nil {
		return release{}, fmt.Errorf("%s: inspect: %w", tagged, err)
	}
	s := signed{name: name, digest: repoDigest(local, name)}
	if s.digest == "" {
		return release{}, fmt.Errorf("%s: no registry digest", tagged)
	}
	// By digest from here on: the tag may move, and what cosign vouches for is the digest.
	exact, err := m.inspect(s.ref())
	if err != nil {
		return release{}, fmt.Errorf("%s: inspect: %w", s.ref(), err)
	}
	// Unverified so far: revision and source only tell cosign what to look for.
	labels := exact.Config.Labels
	s.revision = labels[revisionLabel]
	if !commitSHA.MatchString(s.revision) {
		return release{}, fmt.Errorf("%s: revision label %q is no commit", s.ref(), s.revision)
	}
	repo, ok := strings.CutPrefix(labels[sourceLabel], sourcePrefix)
	if !ok || !ownerRepo.MatchString(repo) || !strings.EqualFold(repo, m.marker.Repo) {
		return release{}, fmt.Errorf("%s: source label %q is not %s", s.ref(), labels[sourceLabel], m.marker.Repo)
	}
	s.repo = repo
	if err := verifySignature(m.r, m.r.ctx, m.d, m.out, m.step("verify"), s); err != nil {
		return release{}, fmt.Errorf("%s: signature: %w", s.ref(), err)
	}
	// The repo's other images and releases are signed by the same workflow: the labels say which one this is.
	if got := labels[imageLabel]; got != name {
		return release{}, fmt.Errorf("%s: image label %q, expected %q", s.ref(), got, name)
	}
	if got := labels[versionLabel]; !sameVersion(got, m.version) {
		return release{}, fmt.Errorf("%s: version label %q, expected %q", s.ref(), got, m.version)
	}
	img := release{signed: s, version: m.version, compose: labels[composeLabel]}
	m.images[name] = img
	m.out.write("verified " + m.pin(img) + "\n")
	return img, nil
}

// pin is the ref an own image gets in the installed file.
func (m *managedRun) pin(img release) string { return img.name + ":" + img.version + "@" + img.digest }

// step names a helper of a step that repeats within the run.
func (m *managedRun) step(s string) string {
	m.helper++
	return fmt.Sprintf("%s-%d", s, m.helper)
}

func (m *managedRun) pullOwn(ref string) error {
	ctx, cancel := context.WithTimeout(m.r.ctx, m.r.o.PullTimeout)
	defer cancel()
	name := helperName(m.d, m.step("pull"))
	stdout, err := m.r.runHelper(ctx, m.out, name, "pull", nil, pullArgs(m.r.o, m.t.Project, name, ref))
	m.out.write(string(stdout))
	return short(ctx, err)
}

func (m *managedRun) inspect(ref string) (inventory.Image, error) {
	ctx, cancel := context.WithTimeout(m.r.ctx, inspectTimeout)
	defer cancel()
	return m.r.image(ctx, ref)
}

// repoDigest is the registry digest of img in repository repo, empty when it has none there. Unlike the inventory's
// it never falls back to another repository's.
func repoDigest(img inventory.Image, repo string) string {
	for _, rd := range img.RepoDigests {
		if name, digest, ok := strings.Cut(rd, "@"); ok && docker.Repo(name) == docker.Repo(repo) {
			return digest
		}
	}
	return ""
}

// draft is the compose file img carries, every own image pinned to the verified one.
func (m *managedRun) draft(img release) ([]byte, error) {
	payload, err := m.payload(img)
	if err != nil {
		return nil, err
	}
	if _, _, ok, err := stack.Parse(payload); ok || err != nil {
		return nil, fmt.Errorf("compose file of %s: carries a ship-agent line itself", m.pin(img))
	}
	if bad := stack.Unsupported(payload); len(bad) > 0 {
		return nil, fmt.Errorf("compose file of %s: not supported in a managed stack: %s", m.pin(img), strings.Join(bad, ", "))
	}
	pins := map[string]string{}
	for _, ref := range stack.Images(payload) {
		name, own := stack.Own(ref, m.marker.Repo)
		if !own || pins[ref] != "" {
			continue
		}
		if ref != name+":latest" {
			return nil, fmt.Errorf("own image %s: want :latest", ref)
		}
		other, err := m.verified(name)
		if err != nil {
			return nil, err
		}
		if other.revision != img.revision {
			return nil, fmt.Errorf("%s was built from %s, %s from %s", m.pin(other), other.revision, m.pin(img), img.revision)
		}
		theirs, err := m.payload(other)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(theirs, payload) {
			return nil, fmt.Errorf("%s carries another compose file than %s", m.pin(other), m.pin(img))
		}
		pins[ref] = m.pin(other)
	}
	m.pinned = slices.Collect(maps.Values(pins))
	return stack.Pin(payload, pins), nil
}

func (m *managedRun) payload(img release) ([]byte, error) {
	if img.compose == "" {
		return nil, fmt.Errorf("image %s:%s carries no compose file (released before ship wrote it)", img.name, img.version)
	}
	b, err := stack.Decode(img.compose)
	if err != nil {
		return nil, fmt.Errorf("image %s:%s: %w", img.name, img.version, err)
	}
	return b, nil
}

// serviceConfig is what the checks read of a resolved service.
type serviceConfig struct {
	Image  string            `json:"image"`
	Labels map[string]string `json:"labels"`
}

// config resolves file, not yet on disk, as compose will start it, and checks its images. Compose decides here, not
// the text: ${TAG}, an anchor or a line stack.Pin does not know could still name an image nobody verified.
func (m *managedRun) config(step string, file []byte) (map[string]serviceConfig, error) {
	stdout, err := m.compose(step, file, nil, "config", "--format", "json")
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	var c struct {
		Services map[string]serviceConfig `json:"services"`
	}
	if err := json.Unmarshal(stdout, &c); err != nil {
		return nil, fmt.Errorf("config: compose's config: %w", err)
	}
	deployable := false
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		s := c.Services[name]
		if _, own := stack.Own(s.Image, m.marker.Repo); own && !slices.Contains(m.pinned, s.Image) {
			return nil, fmt.Errorf("service %s: own image %s is not pinned to the release", name, s.Image)
		}
		deployable = deployable || s.Labels[inventory.DeployLabel] == "true"
	}
	if !deployable {
		return nil, errors.New("the release's compose file sets " + inventory.DeployLabel +
			"=true on no service: no later deploy would be possible")
	}
	return c.Services, nil
}

// compose runs compose on file, nil for the one on disk. Its stdout is never logged: config's holds the stack's
// environment values.
func (m *managedRun) compose(step string, file []byte, global []string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(m.r.ctx, configTimeout)
	defer cancel()
	return m.r.composeRun(ctx, m.t, m.out, helperName(m.d, step), composeCall{global: global, args: args, file: file})
}

// services names the services compose starts from file, nil for the one on disk.
func (m *managedRun) services(step string, file []byte) ([]string, error) {
	stdout, err := m.compose(step, file, nil, "config", "--services")
	return strings.Fields(string(stdout)), err
}

// guard refuses a draft that asks for more than the installed file unless the owner approved commit revision. It
// returns the services the draft starts.
func (m *managedRun) guard(draft []byte, revision string) ([]string, error) {
	old, err := m.rightsInput("old", nil)
	if err != nil {
		return nil, fmt.Errorf("config of the installed compose.yaml: %w", err)
	}
	next, err := m.rightsInput("next", draft)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	report, err := stack.Rights(old, next, m.t.Project, m.t.WorkingDir, m.file)
	if err != nil {
		return nil, fmt.Errorf("rights: %w", err)
	}
	if len(report.Refused) > 0 {
		return nil, errors.New("not supported in a managed stack: " + strings.Join(report.Refused, ", "))
	}
	if len(report.Needs) > 0 && m.marker.Allow != revision {
		m.out.write(strings.Join(report.Needs, "\n") + "\n")
		return nil, m.approval(report.Needs, revision)
	}
	if len(report.Paths) > 0 {
		args := append([]string{"-compose-paths", m.t.WorkingDir}, report.Paths...)
		links, err := m.r.fileHelper(m.r.ctx, m.d, m.out, "paths", nil, readArgs(m.r.o, m.t, helperName(m.d, "paths"), args))
		if err != nil {
			return nil, fmt.Errorf("paths: %w", err)
		}
		if s := strings.TrimSpace(string(links)); s != "" {
			return nil, errors.New("symlink in a path the new compose.yaml uses: " + strings.ReplaceAll(s, "\n", ", "))
		}
	}
	return next.Active, nil
}

func (m *managedRun) rightsInput(step string, file []byte) (stack.Input, error) {
	// All profiles: the guard counts a mount of a service that is off as well. Env files unresolved: it compares which
	// ones are read, not what stands in them.
	config, err := m.compose("config-"+step, file, []string{"--profile", "*"}, "config", "--no-env-resolution", "--format", "json")
	if err != nil {
		return stack.Input{}, err
	}
	active, err := m.services("services-"+step, file)
	return stack.Input{Config: config, Active: active}, err
}

// approval tells the owner how to approve needs. An approval names the commit: one for a version would cover whatever
// that version is rebuilt to.
func (m *managedRun) approval(needs []string, revision string) error {
	const named = 3
	first := strings.Join(needs[:min(named, len(needs))], ", ")
	if more := len(needs) - named; more > 0 {
		first += fmt.Sprintf(", %d more in the log", more)
	}
	how := fmt.Sprintf(`append " allow %s" to`, revision)
	if m.marker.Allow != "" {
		// Two are a malformed line.
		how = fmt.Sprintf(`replace " allow %s" by " allow %s" in`, m.marker.Allow, revision)
	}
	return fmt.Errorf("new rights need approval on the host: %s the last line of %s (%s)", how, m.file, first)
}

// pullMissing pulls the images file starts that the host lacks.
func (m *managedRun) pullMissing(file []byte) error {
	ctx, cancel := context.WithTimeout(m.r.ctx, m.r.o.PullTimeout)
	defer cancel()
	stdout, err := m.r.composeRun(ctx, m.t, m.out, helperName(m.d, "pull"), composeCall{
		args: []string{"pull", "--policy", "missing", "--ignore-buildable"}, file: file, login: true,
	})
	m.out.write(string(stdout))
	if err != nil {
		return fmt.Errorf("pull: %w", err)
	}
	return nil
}

// pinThirdParty pulls what the draft starts beside the own images and pins it to the digest the host then has. An image
// built on the host has none, a ref from a variable is not in the text: both stay as they are.
func (m *managedRun) pinThirdParty(draft []byte, resolved map[string]serviceConfig) ([]byte, error) {
	if err := m.pullMissing(draft); err != nil {
		return nil, err
	}
	literal := stack.Images(draft)
	pins := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(resolved)) {
		ref := resolved[name].Image
		_, own := stack.Own(ref, m.marker.Repo)
		if own || strings.Contains(ref, "@") || pins[ref] != "" || !slices.Contains(literal, ref) {
			continue
		}
		img, err := m.inspect(ref)
		if err != nil {
			return nil, fmt.Errorf("%s: inspect: %w", ref, err)
		}
		if digest := repoDigest(img, ref); digest != "" {
			pins[ref] = ref + "@" + digest
		}
	}
	return stack.Pin(draft, pins), nil
}

// write puts final in the installed file's place, unless that is no longer the one read at the start.
func (m *managedRun) write(final []byte) error {
	if bytes.Equal(final, m.installed) {
		return nil
	}
	if err := m.r.ctx.Err(); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	sum := sha256.Sum256(m.installed)
	stdin := append([]byte(hex.EncodeToString(sum[:])+"\n"), final...)
	// Outlives a cancelled runner (shutdown): the file is written in place, a helper killed halfway leaves it cut off.
	_, err := m.r.fileHelper(context.WithoutCancel(m.r.ctx), m.d, m.out, "write", stdin,
		writeArgs(m.r.o, m.t.Project, helperName(m.d, "write"), m.file))
	if errors.Is(err, errFileChanged) {
		return err
	}
	if err != nil {
		return fmt.Errorf("write: %w", err)
	}
	return nil
}

// up starts the whole project from the file on disk, which must be want; services are the ones it starts.
func (m *managedRun) up(want []byte, services []string) (Snapshot, error) {
	files, err := m.r.readFiles(m.d, m.t, m.out, "read-again")
	if err != nil {
		return Snapshot{}, fmt.Errorf("compose file: %w", err)
	}
	if files[0].Symlink || !bytes.Equal(files[0].Content, want) {
		return Snapshot{}, errFileChanged
	}
	stays := slices.Contains(services, m.t.Service)
	// Without the registry login, all images are here: with the socket and the login in one container a compose file
	// could read the login.
	after, err := m.r.up(m.d, m.t, m.out, composeCall{args: []string{
		"up", "-d", "--wait", "--wait-timeout", m.r.waitSeconds(), "--remove-orphans", "--pull", "never",
	}}, m.version, stays)
	if err == nil && !stays {
		m.out.write(fmt.Sprintf("service %s is not part of release %s\n", m.t.Service, m.version))
	}
	return after, err
}

// readArgs builds `docker run` for a helper that runs the agent binary with command on t's stack dir, read-only.
func readArgs(o Options, t inventory.Target, name string, command []string) []string {
	args := agentArgs(t.Project, name, strings.TrimPrefix(command[0], "-compose-"), "DAC_READ_SEARCH")
	args = append(args, "-v", t.WorkingDir+":"+t.WorkingDir+":ro", "--entrypoint", "/agent", "--pull", "missing", o.HelperImage)
	return append(args, command...)
}

// writeArgs builds `docker run` for the helper that replaces file's content. That one file is all it sees of the
// stack: not the directory, which holds .env too.
func writeArgs(o Options, project, name, file string) []string {
	return append(agentArgs(project, name, "write", "DAC_OVERRIDE"),
		"-i", "--mount", "type=bind,source="+file+",target="+file,
		"--entrypoint", "/agent", "--pull", "missing", o.HelperImage, "-compose-write", file)
}

// agentArgs opens `docker run` for a helper that runs the agent binary: no socket, no network.
func agentArgs(project, name, step, capability string) []string {
	return []string{
		"run", "--rm", "--name", name,
		"--label", helperProjectLabel + "=" + project, "--label", helperStepLabel + "=" + step,
		"--user", "0:0", "--cap-drop", "ALL", "--cap-add", capability,
		"--read-only", "--security-opt", "no-new-privileges", "--network", "none", "--no-healthcheck",
		// The files' content passes through stdout.
		"--log-driver", "none",
	}
}
