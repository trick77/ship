// Package deploy updates one running compose service to the image its compose file names. Every compose call runs
// in a short-lived helper container: the agent itself cannot read the stack directory.
package deploy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/trick77/ship/agent/internal/docker"
	"github.com/trick77/ship/agent/internal/inventory"
	"github.com/trick77/ship/kit/logging"
)

// State is where a run stands.
type State string

// States of a run, in the order a successful run passes them.
const (
	Queued   State = "queued"
	Pulling  State = "pulling"
	Starting State = "starting"
	Done     State = "done"
	Failed   State = "failed"
)

func (s State) terminal() bool { return s == Done || s == Failed }

// Snapshot is the image a service runs at one point of a run.
type Snapshot struct {
	ImageID string `json:"image_id,omitempty"`
	Digest  string `json:"digest,omitempty"`
	Version string `json:"version,omitempty"`
}

// Deploy is one run.
type Deploy struct {
	ID            string     `json:"id"`
	RequestID     string     `json:"request_id,omitempty"`
	Project       string     `json:"project"`
	Service       string     `json:"service"`
	ExpectVersion string     `json:"expect_version,omitempty"`
	State         State      `json:"state"`
	Error         string     `json:"error,omitempty"`
	Before        Snapshot   `json:"before"`
	After         Snapshot   `json:"after"`
	Log           string     `json:"log,omitempty"` // tail of the helper output, at most 8 KiB
	QueuedAt      time.Time  `json:"queued_at"`
	EndedAt       *time.Time `json:"ended_at,omitempty"`
	// Replayed marks a Start answered with the run an earlier request with the same RequestID started.
	Replayed bool `json:"-"`
}

// Request asks for a run.
type Request struct {
	Project, Service, ExpectVersion string
	// RequestID, when set, makes Start idempotent: a repeat while the ring holds the run gets that run back.
	RequestID string
	By        string // the caller's IP, for the audit line only
}

// ErrUnknown is a request for a service the host does not run.
var ErrUnknown = errors.New("deploy: no such service")

// ErrBusy is a request for a project that has a run in progress.
var ErrBusy = errors.New("deploy: a run for this project is in progress")

// ErrRequestReused is a request whose RequestID names a run of another project or service.
var ErrRequestReused = errors.New("deploy: request id was used for another target")

// NotDeployableError is a request for a service the agent may not deploy.
type NotDeployableError struct{ Reason string } // Reason is an inventory.Reason* value

func (e *NotDeployableError) Error() string { return "deploy: service not deployable: " + e.Reason }

// Finder looks up one compose service; inventory.Reader implements it.
type Finder interface {
	Find(ctx context.Context, project, service string) (inventory.Target, bool, error)
}

// Options configure a Runner.
type Options struct {
	Docker      docker.Runner
	Inventory   Finder
	HelperImage string        // a pullable ref of the agent's own image (repo@digest); pulled when gone
	Socket      string        // host path of the docker socket, default /var/run/docker.sock
	DockerLogin string        // host path of a docker config.json with registry logins, for pull and up; empty → none
	WaitTimeout time.Duration // for `up --wait`, default 2m
	PullTimeout time.Duration // default 10m
	Log         *slog.Logger  // nil → slog.Default()
}

const (
	ringSize       = 50
	logTail        = 8 << 10
	configTimeout  = 2 * time.Minute
	retagTimeout   = 10 * time.Second
	listTimeout    = 30 * time.Second
	inspectTimeout = 30 * time.Second
	removeTimeout  = 30 * time.Second
	versionLabel   = "org.opencontainers.image.version"
)

// Labels of every helper container. A helper outlives the agent that started it: they are how the next one finds it.
const (
	helperProjectLabel = "ship.deploy.project"
	helperStepLabel    = "ship.deploy.step"
)

// Runner runs deploys, one per compose project at a time, and keeps the last ones.
type Runner struct {
	o   Options
	ctx context.Context
	wg  sync.WaitGroup
	// upGrace is what `up` gets on top of WaitTimeout, which covers its health wait alone: pull, stop, create.
	upGrace time.Duration

	mu   sync.Mutex
	ring []*Deploy // oldest first
}

// New returns a Runner. Cancelling ctx fails every run before its `up` and stops its config and pull helpers; an
// `up` already running ends only on its own; at its timeout the run fails without it.
func New(ctx context.Context, o Options) *Runner {
	if o.Socket == "" {
		o.Socket = "/var/run/docker.sock"
	}
	if o.WaitTimeout <= 0 {
		o.WaitTimeout = 2 * time.Minute
	}
	if o.PullTimeout <= 0 {
		o.PullTimeout = 10 * time.Minute
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	return &Runner{o: o, ctx: ctx, upGrace: time.Minute}
}

// Start validates req, registers a queued run and starts it in its own goroutine. A req whose RequestID names a run
// still in the ring gets that run back, Replayed set, and starts nothing.
func (r *Runner) Start(ctx context.Context, req Request) (Deploy, error) {
	r.mu.Lock()
	prev, ok, err := r.replay(req)
	busy := r.busy(req.Project)
	r.mu.Unlock()
	if ok || err != nil {
		return prev, err
	}
	// Before Find: compose recreating the container leaves the service not running, or gone, for a moment.
	if busy {
		return Deploy{}, ErrBusy
	}
	t, ok, err := r.o.Inventory.Find(ctx, req.Project, req.Service)
	if err != nil {
		return Deploy{}, fmt.Errorf("deploy: find %s/%s: %w", req.Project, req.Service, err)
	}
	if !ok {
		return Deploy{}, ErrUnknown
	}
	if !t.Deployable {
		return Deploy{}, &NotDeployableError{Reason: t.Reason}
	}
	id, err := newID()
	if err != nil {
		return Deploy{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Again under the lock that registers: a twin request may have registered while Find ran.
	if prev, ok, err := r.replay(req); ok || err != nil {
		return prev, err
	}
	if r.busy(t.Project) {
		return Deploy{}, ErrBusy
	}
	d := &Deploy{
		ID:            id,
		RequestID:     req.RequestID,
		Project:       t.Project,
		Service:       t.Service,
		ExpectVersion: req.ExpectVersion,
		State:         Queued,
		Before:        snapshot(t),
		QueuedAt:      time.Now(),
	}
	r.add(d)
	r.wg.Add(1)
	go r.run(d, t, req)
	return copyOf(d), nil
}

// busy tells whether project has a run in progress. r.mu is held.
func (r *Runner) busy(project string) bool {
	return slices.ContainsFunc(r.ring, func(d *Deploy) bool { return d.Project == project && !d.State.terminal() })
}

// replay finds the run req.RequestID started, if the ring still holds it. r.mu is held.
func (r *Runner) replay(req Request) (Deploy, bool, error) {
	if req.RequestID == "" {
		return Deploy{}, false, nil
	}
	for _, d := range r.ring {
		if d.RequestID != req.RequestID {
			continue
		}
		if d.Project != req.Project || d.Service != req.Service {
			return Deploy{}, false, ErrRequestReused
		}
		c := copyOf(d)
		c.Replayed = true
		return c, true, nil
	}
	return Deploy{}, false, nil
}

// Get returns the run with id, if the ring still holds it.
func (r *Runner) Get(id string) (Deploy, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, d := range r.ring {
		if d.ID == id {
			return copyOf(d), true
		}
	}
	return Deploy{}, false
}

// Last returns the newest run for project/service still in the ring.
func (r *Runner) Last(project, service string) (Deploy, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.ring) - 1; i >= 0; i-- {
		if d := r.ring[i]; d.Project == project && d.Service == service {
			return copyOf(d), true
		}
	}
	return Deploy{}, false
}

// Wait returns when no run is in flight.
func (r *Runner) Wait() { r.wg.Wait() }

// add appends d, dropping the oldest finished run when the ring is full. Running ones stay even past ringSize.
func (r *Runner) add(d *Deploy) {
	if len(r.ring) >= ringSize {
		for i, old := range r.ring {
			if old.State.terminal() {
				r.ring = append(r.ring[:i], r.ring[i+1:]...)
				break
			}
		}
	}
	r.ring = append(r.ring, d)
}

func (r *Runner) set(d *Deploy, f func(*Deploy)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(d)
}

func (r *Runner) run(d *Deploy, t inventory.Target, req Request) {
	defer r.wg.Done()
	var out tail
	ref, after, err := r.steps(d, t, req, &out)
	now := time.Now()
	var final Deploy
	r.set(d, func(d *Deploy) {
		d.EndedAt = &now
		d.Log = out.String()
		if err != nil {
			d.State, d.Error = Failed, err.Error()
		} else {
			d.State, d.After = Done, after
		}
		final = copyOf(d)
	})
	r.o.Log.Info("deploy", "run_id", final.ID, "ip", req.By, "project", final.Project, "service", final.Service,
		"image", ref, "before", final.Before.ImageID, "after", final.After.ImageID, "version", final.After.Version,
		"state", final.State, logging.Err(err))
}

// steps runs the deploy and returns the image ref compose resolved for the service (empty when that failed).
func (r *Runner) steps(d *Deploy, t inventory.Target, req Request, out *tail) (string, Snapshot, error) {
	r.set(d, func(d *Deploy) { d.State = Pulling })
	if err := r.earlierUp(d.Project); err != nil {
		return "", Snapshot{}, err
	}
	if err := r.helperPresent(out); err != nil {
		return "", Snapshot{}, fmt.Errorf("helper image: %w", err)
	}
	// The ref compose pulls and starts is what the compose file names now, not what the running container was
	// created from: `image: app:${TAG}` follows a changed .env.
	ref, err := r.resolve(d, t, out)
	if err != nil {
		return "", Snapshot{}, fmt.Errorf("config: %w", err)
	}
	prev, err := r.imageID(ref)
	// Taken for absent, a rejected pull would keep the tag: retag has nothing to go back to.
	if err != nil && req.ExpectVersion != "" {
		return ref, Snapshot{}, fmt.Errorf("image before pull: %w", err)
	}
	pullCtx, pullCancel := context.WithTimeout(r.ctx, r.o.PullTimeout)
	err = r.helper(pullCtx, t, out, helperName(d, "pull"), "pull", t.Service)
	pullCancel()
	if err != nil {
		err = fmt.Errorf("pull: %w", err)
		// A pull that failed or was cancelled late has moved the tag already.
		if req.ExpectVersion != "" && r.movedElsewhere(ref, prev, req.ExpectVersion) {
			if tagErr := r.retag(ref, prev); tagErr != nil {
				err = fmt.Errorf("%w; re-tag: %w", err, tagErr)
			}
		}
		return ref, Snapshot{}, err
	}
	inspectCtx, inspectCancel := context.WithTimeout(r.ctx, inspectTimeout)
	got, err := r.imageVersion(inspectCtx, ref)
	inspectCancel()
	if err != nil {
		err = fmt.Errorf("inspect: %w", err)
		if req.ExpectVersion != "" {
			if tagErr := r.retag(ref, prev); tagErr != nil {
				err = fmt.Errorf("%w; re-tag: %w", err, tagErr)
			}
		}
		return ref, Snapshot{}, err
	}
	if req.ExpectVersion != "" {
		if !sameVersion(got, req.ExpectVersion) {
			msg := fmt.Sprintf("pulled version %q, expected %q", got, req.ExpectVersion)
			if err := r.retag(ref, prev); err != nil {
				msg += "; re-tag: " + err.Error()
			}
			return ref, Snapshot{}, errors.New(msg)
		}
	}
	if err := r.ctx.Err(); err != nil {
		return ref, Snapshot{}, fmt.Errorf("up: %w", err)
	}
	r.set(d, func(d *Deploy) { d.State = Starting })
	// Outlives a cancelled runner (shutdown): compose killed mid-recreate can leave the service stopped.
	upTimeout := r.o.WaitTimeout + r.upGrace
	upCtx, upCancel := context.WithTimeout(context.WithoutCancel(r.ctx), upTimeout)
	defer upCancel()
	wait := fmt.Sprint(max(int(r.o.WaitTimeout/time.Second), 1))
	if err := r.helper(upCtx, t, out, helperName(d, "up"),
		"up", "-d", "--no-deps", "--wait", "--wait-timeout", wait, t.Service); err != nil {
		if upCtx.Err() != nil {
			return ref, Snapshot{}, fmt.Errorf("up: still running after %s, left to finish: %w", upTimeout, err)
		}
		return ref, Snapshot{}, fmt.Errorf("up: %w", err)
	}
	now, ok, err := r.o.Inventory.Find(upCtx, t.Project, t.Service)
	switch {
	case err != nil:
		return ref, Snapshot{}, fmt.Errorf("after: %w", err)
	case !ok:
		return ref, Snapshot{}, errors.New("after: service gone")
	}
	after := snapshot(now)
	if req.ExpectVersion != "" {
		// The inventory leaves the version empty both for an image without the label and for a failed inspect.
		if after.Version == "" {
			if after.Version, err = r.imageVersion(upCtx, after.ImageID); err != nil {
				return ref, Snapshot{}, fmt.Errorf("after: inspect: %w", err)
			}
		}
		// Under `pull_policy: always` up pulled again: the tag may have moved since the check above.
		if !sameVersion(after.Version, req.ExpectVersion) {
			return ref, Snapshot{}, fmt.Errorf("started version %q, expected %q", after.Version, req.ExpectVersion)
		}
	}
	return ref, after, nil
}

// sameVersion compares ignoring a leading v; an image without a version label (got empty) never matches.
func sameVersion(got, want string) bool {
	return got != "" && strings.TrimPrefix(got, "v") == strings.TrimPrefix(want, "v")
}

// earlierUp waits, as long as an up may take, for an `up` helper an earlier run of project left running, under an
// earlier agent too: a second up would fight it over the containers, a pull would swap the image it is about to start.
func (r *Runner) earlierUp(project string) error {
	names, err := r.runningUps(project)
	if err != nil {
		return fmt.Errorf("earlier up: %w", err)
	}
	// One budget for all: they run side by side.
	budget := r.o.WaitTimeout + r.upGrace
	ctx, cancel := context.WithTimeout(r.ctx, budget)
	defer cancel()
	for _, name := range names {
		_, err := r.o.Docker.Run(ctx, docker.Env(), "wait", name)
		if err == nil {
			continue
		}
		if r.ctx.Err() != nil {
			return fmt.Errorf("earlier up %s: %w", name, r.ctx.Err())
		}
		timedOut := ctx.Err() != nil
		err = short(ctx, err)
		// Gone by now is as good as waited for: --rm removes it when it exits.
		still, psErr := r.runningUps(project)
		switch {
		case psErr != nil:
			return fmt.Errorf("earlier up %s: %w; ps: %w", name, err, psErr)
		case !slices.Contains(still, name):
			continue
		case !timedOut:
			return fmt.Errorf("earlier up %s: %w", name, err)
		}
		// Hung: left alone it would lock the project for good.
		if err := r.remove(name); err != nil {
			return fmt.Errorf("earlier up %s: still running after %s, remove: %w", name, budget, err)
		}
		r.o.Log.Warn("hung up helper removed", "helper", name, "project", project, "waited", budget)
	}
	return nil
}

// runningUps names the running `up` helpers of project.
func (r *Runner) runningUps(project string) ([]string, error) {
	ctx, cancel := context.WithTimeout(r.ctx, listTimeout)
	defer cancel()
	o, err := r.o.Docker.Run(ctx, docker.Env(), "ps", "--filter", "label="+helperProjectLabel+"="+project,
		"--filter", "label="+helperStepLabel+"=up", "--format", "{{.Names}}")
	if err != nil {
		return nil, short(ctx, err)
	}
	return strings.Fields(string(o.Stdout)), nil
}

// remove removes the helper name by force. Outlives a cancelled runner.
func (r *Runner) remove(name string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), removeTimeout)
	defer cancel()
	_, err := r.o.Docker.Run(ctx, docker.Env(), "rm", "-f", name)
	return short(ctx, err)
}

// helperPresent pulls the helper's image back when the host lost it, under PullTimeout: left to the config helper's
// `--pull missing`, the pull of the whole agent image would run inside configTimeout. Only a repo@digest is pulled:
// a tag could name another image by now, an id cannot be pulled.
func (r *Runner) helperPresent(out *tail) error {
	if !strings.Contains(r.o.HelperImage, "@") {
		return nil
	}
	// Unread counts as gone: a pull by digest too many does no harm.
	if id, _ := r.imageID(r.o.HelperImage); id != "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(r.ctx, r.o.PullTimeout)
	defer cancel()
	o, err := r.o.Docker.Run(ctx, docker.Env(), "pull", "--quiet", r.o.HelperImage)
	out.write(string(o.Stderr))
	out.write(string(o.Stdout))
	return short(ctx, err)
}

// resolve asks compose which image ref it will pull and start for the service.
func (r *Runner) resolve(d *Deploy, t inventory.Target, out *tail) (string, error) {
	ctx, cancel := context.WithTimeout(r.ctx, configTimeout)
	defer cancel()
	// Not --images: it lists the images of the services t depends on too, in no fixed order. The JSON holds every
	// environment value of the stack: only the ref goes to out, which the API returns.
	stdout, err := r.compose(ctx, t, out, helperName(d, "config"), "config", "--format", "json", t.Service)
	if err != nil {
		return "", err
	}
	var c struct {
		Name     string `json:"name"`
		Services map[string]struct {
			Image string `json:"image"`
		} `json:"services"`
	}
	if err := json.Unmarshal(stdout, &c); err != nil {
		return "", fmt.Errorf("compose's config: %w", err)
	}
	s, ok := c.Services[t.Service]
	if !ok {
		return "", errors.New("compose named no image")
	}
	ref := s.Image
	if ref == "" {
		if ref, err = r.builtImage(ctx, d, t, out, c.Name); err != nil {
			return "", err
		}
	}
	out.write(ref + "\n")
	return ref, nil
}

// builtImage is compose's own name for the image of a service with a build alone, which the JSON leaves out:
// <project>-<service>, joined by _ under COMPOSE_COMPATIBILITY, which the stack's .env may set. --images knows which,
// among the images of the services t depends on.
func (r *Runner) builtImage(ctx context.Context, d *Deploy, t inventory.Target, out *tail, project string) (string, error) {
	stdout, err := r.compose(ctx, t, out, helperName(d, "images"), "config", "--images", t.Service)
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(stdout)) {
		if ref := strings.TrimSpace(line); ref == project+"-"+t.Service || ref == project+"_"+t.Service {
			return ref, nil
		}
	}
	return "", errors.New("compose named no image")
}

// imageID is the image ref points at now, empty when the ref is not present locally.
func (r *Runner) imageID(ref string) (string, error) {
	ctx, cancel := context.WithTimeout(r.ctx, inspectTimeout)
	defer cancel()
	o, err := r.o.Docker.Run(ctx, docker.Env(), "image", "inspect", "--format", "{{.Id}}", ref)
	if e, ok := errors.AsType[*docker.ExitError](err); ok && strings.Contains(strings.ToLower(e.Stderr), "no such image") {
		return "", nil
	}
	if err != nil {
		return "", short(ctx, err)
	}
	return strings.TrimSpace(string(o.Stdout)), nil
}

// imageVersion reads the version label of the image that ref, a ref or an image id, names now; empty without one.
func (r *Runner) imageVersion(ctx context.Context, ref string) (string, error) {
	_, version, err := r.inspectImage(ctx, ref)
	return version, err
}

// inspectImage reads id and version label of the image ref names now.
func (r *Runner) inspectImage(ctx context.Context, ref string) (id, version string, err error) {
	if ref == "" {
		return "", "", errors.New("no image id")
	}
	o, err := r.o.Docker.Run(ctx, docker.Env(), "image", "inspect", ref)
	if err != nil {
		return "", "", short(ctx, err)
	}
	var imgs []struct {
		ID     string `json:"Id"`
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	if err := json.Unmarshal(o.Stdout, &imgs); err != nil {
		return "", "", err
	}
	if len(imgs) == 0 {
		return "", "", errors.New("no image")
	}
	return imgs[0].ID, imgs[0].Config.Labels[versionLabel], nil
}

// movedElsewhere tells whether ref names neither prev nor an image of version want now; true when docker cannot tell.
// One of version want is what the caller asked for, and may be the verified pull of another project on the same ref.
// Outlives a cancelled runner, as retag.
func (r *Runner) movedElsewhere(ref, prev, want string) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), retagTimeout)
	defer cancel()
	id, version, err := r.inspectImage(ctx, ref)
	return err != nil || id != prev && !sameVersion(version, want)
}

// retag points ref back at prev, the image it named before the pull, so a later `up` cannot pick up the rejected
// pull. Nothing to restore when the ref was absent before or is pinned by digest. Outlives a cancelled runner
// (shutdown): the tag would stay on the rejected pull.
func (r *Runner) retag(ref, prev string) error {
	if strings.Contains(ref, "@") || prev == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), retagTimeout)
	defer cancel()
	_, err := r.o.Docker.Run(ctx, docker.Env(), "tag", prev, ref)
	return short(ctx, err)
}

// helper is compose with its stdout appended to out too, success or not.
func (r *Runner) helper(ctx context.Context, t inventory.Target, out *tail, name string, compose ...string) error {
	stdout, err := r.compose(ctx, t, out, name, compose...)
	out.write(string(stdout))
	return err
}

// compose runs `compose <compose...>` in a helper container under ctx, appends its stderr to out, success or not,
// and returns its stdout. When ctx ended, the helper is removed, except for `up`: removed between the old container's
// stop and the new one's create, it would leave the service down.
func (r *Runner) compose(ctx context.Context, t inventory.Target, out *tail, name string, compose ...string) ([]byte, error) {
	o, err := r.o.Docker.Run(ctx, docker.Env(), helperArgs(r.o, t, name, compose...)...)
	if ctx.Err() != nil && compose[0] != "up" {
		// Killing the docker client leaves the helper running: --rm only fires when the container exits.
		_ = r.remove(name)
	}
	out.write(string(o.Stderr))
	return o.Stdout, short(ctx, err)
}

// helperName is unique per run and step, so a helper left behind by a cancel can be removed by name.
func helperName(d *Deploy, step string) string {
	return "ship-deploy-" + d.ID + "-" + step
}

// short turns a docker error into a one-line cause; the full output goes to the run's Log.
func short(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if e, ok := errors.AsType[*docker.ExitError](err); ok {
		s := strings.TrimSpace(e.Stderr)
		if i := strings.LastIndexByte(s, '\n'); i >= 0 {
			s = s[i+1:]
		}
		return fmt.Errorf("exit status %d: %s", e.Code, s)
	}
	return err
}

// helperArgs builds `docker run` for a helper that runs `docker compose <compose...>` on t's stack. Its env is set
// here and nowhere else: compose interpolates ${VAR} from its process env ahead of .env.
func helperArgs(o Options, t inventory.Target, name string, compose ...string) []string {
	args := []string{
		"run", "--rm", "--name", name,
		"--label", helperProjectLabel + "=" + t.Project, "--label", helperStepLabel + "=" + compose[0],
		"--user", "0:0", "--cap-drop", "ALL", "--cap-add", "DAC_READ_SEARCH",
		"--read-only", "--security-opt", "no-new-privileges", "--network", "none",
		// The agent's image probes its own server; a helper runs none and would turn unhealthy mid-deploy.
		"--no-healthcheck",
		// config prints the stack's environment values: the attached client reads them, the daemon's log (journald, a
		// central store) must not.
		"--log-driver", "none",
		"--tmpfs", "/tmp", "-e", "HOME=/tmp", "-e", "DOCKER_CONFIG=/tmp/.docker",
		"-v", o.Socket + ":/var/run/docker.sock",
		"-v", t.WorkingDir + ":" + t.WorkingDir + ":ro",
	}
	// up pulls too, under `pull_policy: always`; config never does. --mount, not -v: -v would create a missing file as
	// a directory on the host. DOCKER_HOST: the file may name a currentContext the helper does not have.
	if o.DockerLogin != "" && (compose[0] == "pull" || compose[0] == "up") {
		args = append(args, "-e", "DOCKER_HOST=unix:///var/run/docker.sock",
			"--mount", "type=bind,source="+o.DockerLogin+",target=/tmp/.docker/config.json,readonly")
	}
	args = append(args,
		"--workdir", t.WorkingDir,
		"--entrypoint", "/usr/local/bin/docker",
		// Nothing keeps the helper's image on the host between deploys: the daemon pulls it back.
		"--pull", "missing",
		o.HelperImage,
		"compose", "-p", t.Project, "--project-directory", t.WorkingDir,
	)
	for _, f := range t.ConfigFiles {
		args = append(args, "-f", f)
	}
	for _, f := range t.EnvFiles {
		args = append(args, "--env-file", f)
	}
	return append(args, compose...)
}

func snapshot(t inventory.Target) Snapshot {
	return Snapshot{ImageID: t.ImageID, Digest: t.Digest, Version: t.Version}
}

func copyOf(d *Deploy) Deploy {
	c := *d
	if d.EndedAt != nil {
		e := *d.EndedAt
		c.EndedAt = &e
	}
	return c
}

func newID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("deploy: id: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// tail keeps the last logTail bytes of the helper output.
type tail struct{ b []byte }

func (t *tail) write(s string) {
	if s == "" {
		return
	}
	if len(t.b) > 0 && t.b[len(t.b)-1] != '\n' {
		t.b = append(t.b, '\n')
	}
	t.b = append(t.b, s...)
	if len(t.b) > 2*logTail {
		t.b = append([]byte{}, t.b[len(t.b)-logTail-1:]...)
	}
}

// String cuts at a line start where the tail holds one, so the log never opens mid-line.
func (t *tail) String() string {
	b := t.b
	if len(b) <= logTail {
		return string(b)
	}
	cut := len(b) - logTail
	if b[cut-1] == '\n' {
		return string(b[cut:])
	}
	b = b[cut:]
	if i := strings.IndexByte(string(b), '\n'); i >= 0 && i < len(b)-1 {
		b = b[i+1:]
	}
	return string(b)
}
