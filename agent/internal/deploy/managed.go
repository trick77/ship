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

// maxDigests bounds the digests of one image whose signature is looked for.
const maxDigests = 8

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
	version   string             // without a leading v
	siblings  []inventory.Target // the stack's services as they run at the start

	images  map[string]release         // verified own images by name
	pinned  map[string]release         // the refs own images must have in the resolved config
	foreign map[string]bool            // refs that look like own ones and are another repo's
	local   map[string]inventory.Image // third-party images by ref, as the host has them
	pulled  map[string]bool            // third-party refs this run pulled
	helper  int                        // numbers the helpers of the steps that repeat
}

// release is a verified own image: its labels can be trusted.
type release struct {
	signed
	version string
	labels  map[string]string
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
		version: strings.TrimPrefix(req.ExpectVersion, "v"), siblings: siblings,
		images: map[string]release{}, pinned: map[string]release{}, foreign: map[string]bool{},
		local: map[string]inventory.Image{}, pulled: map[string]bool{},
	}
	if m.Version == run.version {
		return run.again()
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
func (m *managedRun) again() (string, Snapshot, error) {
	stdout, err := m.compose("config", nil, nil, "config", "--format", "json")
	if err != nil {
		return m.t.Image, Snapshot{}, fmt.Errorf("config: %w", err)
	}
	_, services, err := decodeConfig(stdout)
	if err != nil {
		return m.t.Image, Snapshot{}, err
	}
	for _, s := range services {
		// As pin writes them; an image of another repo under the same prefix has a version of its own.
		if name, own := stack.Own(s.image, m.marker.Repo); own && strings.HasPrefix(s.image, name+":"+m.version+"@") {
			m.pinned[s.image] = release{}
		}
	}
	containers := map[string]inventory.Target{}
	for _, s := range m.siblings {
		containers[s.Service] = s
	}
	fine := m.r.lastRunDone(m.t.Project)
	for name, s := range services {
		c, ok := containers[name]
		_, own := m.pinned[s.image]
		if !ok || c.State != "running" || c.Health != "" && c.Health != "healthy" || own && !sameVersion(c.Version, m.version) {
			fine = false
		}
	}
	if fine {
		if fine, err = m.current(services, containers); err != nil {
			return m.t.Image, Snapshot{}, err
		}
	}
	if now, ok := containers[m.t.Service]; ok && fine {
		m.out.write("release " + m.version + " already installed\n")
		return now.Image, snapshot(now), nil
	}
	// `up` never pulls, and a prune may have dropped an image. The file is intact and pins digests: nothing unverified
	// can come.
	if err := m.allPresent(services); err != nil {
		return m.t.Image, Snapshot{}, err
	}
	after, err := m.up(m.installed, services)
	return m.t.Image, after, err
}

// current tells whether containers were created from what the installed file resolves to now: an edited .env changes
// that, not the file. A service that shares another's network, ipc or volumes never compares equal, compose hashes it
// with the other's container id: `up` decides there.
func (m *managedRun) current(services map[string]service, containers map[string]inventory.Target) (bool, error) {
	stdout, err := m.compose("config-hash", nil, nil, "config", "--hash", "*")
	if err != nil {
		return false, fmt.Errorf("config: %w", err)
	}
	hashes := map[string]string{}
	for l := range strings.Lines(string(stdout)) {
		if f := strings.Fields(l); len(f) == 2 {
			hashes[f[0]] = f[1]
		}
	}
	for name := range services {
		if h := hashes[name]; h == "" || h != containers[name].ConfigHash {
			return false, nil
		}
	}
	return true, nil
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
	if err := m.guard(draft, resolved, img.revision); err != nil {
		return ref, Snapshot{}, err
	}
	final, err := m.pinThirdParty(draft, resolved)
	if err != nil {
		return ref, Snapshot{}, err
	}
	final = stack.Append(final, m.marker.Repo, m.version)
	services, err := m.config("config-final", final)
	if err != nil {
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
	if err := m.pull(tagged); err != nil {
		return release{}, fmt.Errorf("pull %s: %w", tagged, err)
	}
	local, err := m.inspect(tagged)
	if err != nil {
		return release{}, fmt.Errorf("%s: inspect: %w", tagged, err)
	}
	digests := repoDigests(local, name)
	if len(digests) == 0 {
		return release{}, fmt.Errorf("%s: no registry digest", tagged)
	}
	// A release run again pushes another index over the same image: the host lists both, and only one may be signed.
	var s signed
	var labels map[string]string
	for _, digest := range digests[:min(maxDigests, len(digests))] {
		s, labels, err = m.verifiedDigest(name, digest)
		if err == nil || m.r.ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		return release{}, err
	}
	// The repo's other images and releases are signed by the same workflow: the labels say which one this is.
	if got := labels[imageLabel]; got != name {
		return release{}, fmt.Errorf("%s: image label %q, expected %q", s.ref(), got, name)
	}
	if got := labels[versionLabel]; !sameVersion(got, m.version) {
		return release{}, fmt.Errorf("%s: version label %q, expected %q", s.ref(), got, m.version)
	}
	img := release{signed: s, version: m.version, labels: labels}
	m.images[name] = img
	m.out.write("verified " + m.pin(img) + "\n")
	return img, nil
}

// verifiedDigest checks the signature of image name at digest and returns the labels it vouches for.
func (m *managedRun) verifiedDigest(name, digest string) (signed, map[string]string, error) {
	s := signed{name: name, digest: digest}
	// By digest from here on: the tag may move, and what cosign vouches for is the digest.
	exact, err := m.inspect(s.ref())
	if err != nil {
		return s, nil, fmt.Errorf("%s: inspect: %w", s.ref(), err)
	}
	// Unverified so far: revision and source only tell cosign what to look for.
	labels := exact.Config.Labels
	s.revision = labels[revisionLabel]
	if !commitSHA.MatchString(s.revision) {
		return s, nil, fmt.Errorf("%s: revision label %q is no commit", s.ref(), s.revision)
	}
	repo, ok := strings.CutPrefix(labels[sourceLabel], sourcePrefix)
	if !ok || !ownerRepo.MatchString(repo) || !strings.EqualFold(repo, m.marker.Repo) {
		return s, nil, fmt.Errorf("%s: source label %q is not %s", s.ref(), labels[sourceLabel], m.marker.Repo)
	}
	s.repo = repo
	if err := verifySignature(m.r, m.r.ctx, m.d, m.out, m.step("verify"), s); err != nil {
		return s, nil, fmt.Errorf("%s: signature: %w", s.ref(), err)
	}
	return s, labels, nil
}

// pin is the ref an own image gets in the installed file.
func (m *managedRun) pin(img release) string { return img.name + ":" + img.version + "@" + img.digest }

// step names a helper of a step that repeats within the run.
func (m *managedRun) step(s string) string {
	m.helper++
	return fmt.Sprintf("%s-%d", s, m.helper)
}

func (m *managedRun) pull(ref string) error {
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

// repoDigests are the registry digests of img in repository repo, as docker lists them. Unlike the inventory's digest
// they never fall back to another repository's.
func repoDigests(img inventory.Image, repo string) []string {
	var digests []string
	for _, rd := range img.RepoDigests {
		if name, digest, ok := strings.Cut(rd, "@"); ok && docker.Repo(name) == docker.Repo(repo) {
			digests = append(digests, digest)
		}
	}
	return digests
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
			if err := m.anotherRepos(ref); err != nil {
				return nil, err
			}
			continue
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
		m.pinned[pins[ref]] = other
	}
	return stack.Pin(payload, pins), nil
}

// anotherRepos takes ref, own by its prefix alone, for a third-party image: repo owner/app-tools releases
// <owner>/app-tools too. Not when its source label names this repo.
func (m *managedRun) anotherRepos(ref string) error {
	img, err := m.present(ref)
	if err != nil {
		return err
	}
	if strings.EqualFold(img.Config.Labels[sourceLabel], sourcePrefix+m.marker.Repo) {
		return fmt.Errorf("own image %s: want :latest", ref)
	}
	m.foreign[ref] = true
	return nil
}

func (m *managedRun) payload(img release) ([]byte, error) {
	if img.labels[composeLabel] == "" {
		return nil, fmt.Errorf("image %s:%s carries no compose file (released before ship wrote it)", img.name, img.version)
	}
	b, err := stack.Decode(img.labels[composeLabel])
	if err != nil {
		return nil, fmt.Errorf("image %s:%s: %w", img.name, img.version, err)
	}
	return b, nil
}

// service is what the checks read of a resolved service.
type service struct {
	image  string
	labels map[string]any
	refs   []string // every image it starts something from or mounts: its own, its hooks', its image volumes'
	all    map[string]any
}

// decodeConfig reads the JSON of `compose config`: its services, and the other top-level keys.
func decodeConfig(stdout []byte) (rest map[string]any, services map[string]service, err error) {
	if err := json.Unmarshal(stack.Unescape(stdout), &rest); err != nil {
		return nil, nil, fmt.Errorf("config: compose's config: %w", err)
	}
	services = map[string]service{}
	all, _ := rest["services"].(map[string]any)
	delete(rest, "services")
	for name, v := range all {
		fields, ok := v.(map[string]any)
		if !ok {
			return nil, nil, fmt.Errorf("config: compose's config: service %s is no object", name)
		}
		s := service{all: fields}
		s.image, _ = fields["image"].(string)
		s.labels, _ = fields["labels"].(map[string]any)
		s.refs = append(s.refs, s.image)
		for _, field := range fields {
			list, _ := field.([]any)
			for _, e := range list {
				entry, _ := e.(map[string]any)
				ref, _ := entry["image"].(string)
				if entry["type"] == "image" {
					ref, _ = entry["source"].(string)
				}
				s.refs = append(s.refs, ref)
			}
		}
		s.refs = slices.DeleteFunc(s.refs, func(ref string) bool { return ref == "" })
		services[name] = s
	}
	return rest, services, nil
}

// config resolves file, not yet on disk, as compose will start it, and checks its images. Compose decides here, not
// the text: ${TAG}, an anchor or a line stack.Pin does not know could still name an image nobody verified.
func (m *managedRun) config(step string, file []byte) (map[string]service, error) {
	stdout, err := m.compose(step, file, nil, "config", "--format", "json")
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	rest, services, err := decodeConfig(stdout)
	if err != nil {
		return nil, err
	}
	deployable := false
	for _, name := range slices.Sorted(maps.Keys(services)) {
		if ref := m.unpinned(services[name].all); ref != "" {
			return nil, fmt.Errorf("service %s: own image %s is not pinned to the release", name, ref)
		}
		deployable = deployable || services[name].labels[inventory.DeployLabel] == "true"
	}
	if ref := m.unpinned(rest); ref != "" {
		return nil, fmt.Errorf("own image %s is not pinned to the release", ref)
	}
	if !deployable {
		return nil, errors.New("the release's compose file sets " + inventory.DeployLabel +
			"=true on no service: no later deploy would be possible")
	}
	return services, nil
}

// unpinned is a string anywhere in v that names an own image other than the verified ones, empty without one. Any
// string: compose starts images from more places than a service's image, and adds new ones.
func (m *managedRun) unpinned(v any) string {
	switch t := v.(type) {
	case string:
		_, own := stack.Own(t, m.marker.Repo)
		if _, ok := m.pinned[t]; own && !ok && !m.foreign[t] {
			return t
		}
	case []any:
		for _, e := range t {
			if ref := m.unpinned(e); ref != "" {
				return ref
			}
		}
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(t)) {
			if ref := m.unpinned(t[k]); ref != "" {
				return ref
			}
		}
	}
	return ""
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

// guard refuses a draft, its services resolved, that asks for more than the installed file unless the owner approved
// commit revision. The draft's images are on the host afterwards.
func (m *managedRun) guard(draft []byte, resolved map[string]service, revision string) error {
	old, err := m.rightsInput("old", nil)
	if err != nil {
		return fmt.Errorf("config of the installed compose.yaml: %w", err)
	}
	next, err := m.rightsInput("next", draft)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	report, err := stack.Rights(old, next, stack.Stack{
		Project: m.t.Project, Dir: m.t.WorkingDir, ComposeFile: m.file, EnvFiles: m.t.EnvFiles,
	})
	if err != nil {
		return fmt.Errorf("rights: %w", err)
	}
	if len(report.Refused) > 0 {
		return errors.New("not supported in a managed stack: " + strings.Join(report.Refused, ", "))
	}
	// Before the approval: what an image's labels ask for is known once it is here.
	if err := m.allPresent(resolved); err != nil {
		return err
	}
	baked, err := m.imageLabels(old, resolved)
	if err != nil {
		return err
	}
	needs := slices.Compact(slices.Sorted(slices.Values(append(report.Needs, baked...))))
	if len(needs) > 0 && m.marker.Allow != revision {
		m.out.write(strings.Join(needs, "\n") + "\n")
		return m.approval(needs, revision)
	}
	if len(report.Paths) > 0 {
		args := append([]string{"-compose-paths", m.t.WorkingDir}, report.Paths...)
		links, err := m.r.fileHelper(m.r.ctx, m.d, m.out, "paths", nil, readArgs(m.r.o, m.t, helperName(m.d, "paths"), args))
		if err != nil {
			return fmt.Errorf("paths: %w", err)
		}
		if s := strings.TrimSpace(string(links)); s != "" {
			return errors.New("symlink in a path the new compose.yaml uses: " + strings.ReplaceAll(s, "\n", ", "))
		}
	}
	return nil
}

// imageLabels lists the Traefik labels next's images, the hooks' too, bring along beyond those of the images the
// installed services run: docker merges an image's labels into the container's, Traefik reads them there, and no
// compose file shows them.
func (m *managedRun) imageLabels(old stack.Input, next map[string]service) ([]string, error) {
	_, installed, err := decodeConfig(old.Config)
	if err != nil {
		return nil, err
	}
	var needs []string
	for _, name := range slices.Sorted(maps.Keys(next)) {
		s := next[name]
		var was service
		id := ""
		if slices.Contains(old.Active, name) {
			was = installed[name]
			// The container's image id, not the installed ref: without a digest that names what was pulled just now.
			if i := slices.IndexFunc(m.siblings, func(t inventory.Target) bool { return t.Service == name }); i >= 0 {
				id = m.siblings[i].ImageID
			}
		}
		added, err := m.addedLabels(s.image, s.labels, id)
		if err != nil {
			return nil, err
		}
		for _, k := range added {
			needs = append(needs, fmt.Sprintf("service %s: image label %s", name, k))
		}
		for _, key := range []string{"pre_start", "post_start", "pre_stop"} {
			before := was.hooks(key)
			for i, hook := range s.hooks(key) {
				image, _ := hook["image"].(string)
				if image == "" {
					continue
				}
				// No container of a hook's stays to tell its image: only a ref with a digest does.
				ref := ""
				if i < len(before) {
					ref, _ = before[i]["image"].(string)
				}
				if !strings.Contains(ref, "@") {
					ref = ""
				}
				labels, _ := hook["labels"].(map[string]any)
				added, err := m.addedLabels(image, labels, ref)
				if err != nil {
					return nil, err
				}
				for _, k := range added {
					needs = append(needs, fmt.Sprintf("service %s: %s image label %s", name, key, k))
				}
			}
		}
	}
	return needs, nil
}

// hooks are the entries of the service's hook list key.
func (s service) hooks(key string) []map[string]any {
	list, _ := s.all[key].([]any)
	hooks := make([]map[string]any, len(list))
	for i, e := range list {
		hooks[i], _ = e.(map[string]any)
	}
	return hooks
}

// addedLabels are the Traefik labels image has, set not overriding them, and the image was, an id or ref, has not. was
// empty or gone from the host: nothing to compare with, so all of them count.
func (m *managedRun) addedLabels(image string, set map[string]any, was string) ([]string, error) {
	labels := m.pinned[image].labels
	if labels == nil {
		labels = m.local[image].Config.Labels
	}
	baked := maps.Clone(labels)
	maps.DeleteFunc(baked, func(k, _ string) bool {
		// The same spelling only: docker keeps Traefik.x beside traefik.x.
		_, overridden := set[k]
		return overridden || !strings.HasPrefix(strings.ToLower(k), "traefik.")
	})
	if len(baked) == 0 || was == "" {
		return slices.Collect(maps.Keys(baked)), nil
	}
	img, _, err := m.lookUp(was)
	if err != nil {
		return nil, fmt.Errorf("%s: inspect: %w", was, err)
	}
	maps.DeleteFunc(baked, func(k, v string) bool {
		had, ok := img.Config.Labels[k]
		return ok && had == v
	})
	return slices.Collect(maps.Keys(baked)), nil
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

// refs are the images services need on the host, each once, sorted.
func refs(services map[string]service) []string {
	var all []string
	for _, s := range services {
		all = append(all, s.refs...)
	}
	slices.Sort(all)
	return slices.Compact(all)
}

// allPresent pulls the images of services the host lacks; the verified ones are here.
func (m *managedRun) allPresent(services map[string]service) error {
	for _, ref := range refs(services) {
		if m.pinned[ref].digest != "" {
			continue
		}
		if _, err := m.present(ref); err != nil {
			return err
		}
	}
	return nil
}

// present is the image ref names, pulled when the host lacks it. Not by compose: its pull policy "missing" pulls a
// present :latest all the same, and one built on the host is in no registry.
func (m *managedRun) present(ref string) (inventory.Image, error) {
	if img, ok := m.local[ref]; ok {
		return img, nil
	}
	img, ok, err := m.lookUp(ref)
	if err == nil && !ok {
		if err := m.pull(ref); err != nil {
			return inventory.Image{}, fmt.Errorf("pull %s: %w", ref, err)
		}
		m.pulled[ref] = true
		img, err = m.inspect(ref)
	}
	if err != nil {
		return inventory.Image{}, fmt.Errorf("%s: inspect: %w", ref, err)
	}
	m.local[ref] = img
	return img, nil
}

func (m *managedRun) lookUp(ref string) (inventory.Image, bool, error) {
	ctx, cancel := context.WithTimeout(m.r.ctx, inspectTimeout)
	defer cancel()
	return m.r.localImage(ctx, ref)
}

// pinThirdParty pins what the draft starts beside the own images to the digest the host has, when a registry has it
// too. A ref from a variable is not in the text and stays as it is.
func (m *managedRun) pinThirdParty(draft []byte, resolved map[string]service) ([]byte, error) {
	literal := stack.Images(draft)
	pins := map[string]string{}
	for _, ref := range refs(resolved) {
		if _, own := m.pinned[ref]; own || strings.Contains(ref, "@") || !slices.Contains(literal, ref) {
			continue
		}
		digest, err := m.registryDigest(ref)
		if err != nil {
			return nil, err
		}
		if digest == "" {
			m.out.write(ref + ": not pinned, no registry digest\n")
			continue
		}
		pins[ref] = ref + "@" + digest
		if m.foreign[ref] {
			m.foreign[pins[ref]] = true
		}
	}
	return stack.Pin(draft, pins), nil
}

// registryDigest is the digest the image of ref has on the host, empty when no registry is known to have it: under
// docker's containerd image store one built on the host has a digest as well, and pinned to that a prune would lose it
// for good.
func (m *managedRun) registryDigest(ref string) (string, error) {
	img, err := m.present(ref)
	if err != nil {
		return "", err
	}
	digests := repoDigests(img, ref)
	if len(digests) == 0 {
		return "", nil
	}
	digest := digests[0]
	if m.pulled[ref] || slices.Contains(stack.Images(m.installed), ref+"@"+digest) {
		return digest, nil
	}
	if err := m.pull(docker.Repo(ref) + "@" + digest); err != nil {
		if m.r.ctx.Err() != nil {
			return "", fmt.Errorf("pull %s: %w", ref, err)
		}
		return "", nil
	}
	return digest, nil
}

// write puts final in the installed file's place, unless that is no longer the one read at the start.
func (m *managedRun) write(final []byte) error {
	if bytes.Equal(final, m.installed) {
		return nil
	}
	if err := m.r.ctx.Err(); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	prev, next := sha256.Sum256(m.installed), sha256.Sum256(final)
	stdin := append([]byte(hex.EncodeToString(prev[:])+"\n"+hex.EncodeToString(next[:])+"\n"), final...)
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
func (m *managedRun) up(want []byte, services map[string]service) (Snapshot, error) {
	files, err := m.r.readFiles(m.d, m.t, m.out, "read-again")
	if err != nil {
		return Snapshot{}, fmt.Errorf("compose file: %w", err)
	}
	if files[0].Symlink || !bytes.Equal(files[0].Content, want) {
		return Snapshot{}, errFileChanged
	}
	s, stays := services[m.t.Service]
	expect := m.version
	_, own := m.pinned[s.image]
	if !own {
		expect = "" // a third-party image has a version of its own
	}
	// Without the registry login, all images are here: with the socket and the login in one container a compose file
	// could read the login.
	after, err := m.r.up(m.d, m.t, m.out, composeCall{args: []string{
		"up", "-d", "--wait", "--wait-timeout", m.r.waitSeconds(), "--remove-orphans", "--pull", "never",
	}}, expect, stays)
	switch {
	case err != nil:
	case !stays:
		m.out.write(fmt.Sprintf("service %s is not part of release %s\n", m.t.Service, m.version))
	case !own:
		m.out.write(fmt.Sprintf("service %s runs %s, not an image of release %s\n", m.t.Service, s.image, m.version))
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
