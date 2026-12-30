// Package inventory reads which compose services run on the host and which of them the agent may deploy. All it
// knows comes from container labels and image inspect: the agent sees the Docker socket, never the stack dirs.
package inventory

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/trick77/ship/agent/internal/docker"
	"github.com/trick77/ship/kit/logging"
)

// Reasons a Target is not deployable, checked in this order.
const (
	ReasonSelf        = "self"                // the agent's own container
	ReasonNotRunning  = "not_running"         // a container of the service is not running
	ReasonNoLabel     = "no_label"            // service lacks ship.deploy=true
	ReasonImageUnread = "image_unread"        // image inspect failed: compose's label or the image's, unknown
	ReasonOutside     = "outside_stacks"      // working dir not under the stacks dir
	ReasonFiles       = "files_outside_stack" // a config or env file is not inside the working dir
)

// DeployLabel opts a compose service in: ship.deploy=true.
const DeployLabel = "ship.deploy"

const (
	labelProject     = "com.docker.compose.project"
	labelService     = "com.docker.compose.service"
	labelNumber      = "com.docker.compose.container-number"
	labelOneoff      = "com.docker.compose.oneoff"
	labelWorkingDir  = "com.docker.compose.project.working_dir"
	labelConfigFiles = "com.docker.compose.project.config_files"
	labelEnvFiles    = "com.docker.compose.project.environment_file"
	labelConfigHash  = "com.docker.compose.config-hash"
	labelVersion     = "org.opencontainers.image.version"
	labelRevision    = "org.opencontainers.image.revision"
)

// Target is one compose service: its lowest-numbered container stands for all replicas.
type Target struct {
	Project    string    `json:"project"`
	Service    string    `json:"service"`
	Container  string    `json:"container"`
	Replicas   int       `json:"replicas"`
	Image      string    `json:"image"`
	ImageID    string    `json:"image_id"`
	Digest     string    `json:"digest,omitempty"`
	Version    string    `json:"version,omitempty"`
	Revision   string    `json:"revision,omitempty"`
	State      string    `json:"state"`
	Health     string    `json:"health,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	Deployable bool      `json:"deployable"`
	Reason     string    `json:"reason,omitempty"`
	// OnlyNotRunning: Reason is ReasonNotRunning, and running it would be deployable.
	OnlyNotRunning bool `json:"-"`

	// Host paths from the compose labels, cleaned. The agent cannot see them, it only compares them.
	WorkingDir  string   `json:"-"`
	ConfigFiles []string `json:"-"`
	EnvFiles    []string `json:"-"`

	// ConfigHash is compose's hash of the config the container was created from, as `compose config --hash` prints it.
	ConfigHash string `json:"-"`
}

// Reader lists the compose services of the host.
type Reader struct {
	Docker docker.Runner
	// StacksDir is an absolute host path; only stacks below it are deployable.
	StacksDir string
	// Hostname is the agent's own (= its container's Config.Hostname); empty disables the self check.
	Hostname string
	Log      *slog.Logger // nil → slog.Default()
}

type container struct {
	ID     string `json:"Id"`
	Name   string `json:"Name"`
	Image  string `json:"Image"`
	Config struct {
		Image    string            `json:"Image"`
		Hostname string            `json:"Hostname"`
		Labels   map[string]string `json:"Labels"`
	} `json:"Config"`
	State struct {
		Status string `json:"Status"`
		Health *struct {
			Status string `json:"Status"`
		} `json:"Health"`
		StartedAt time.Time `json:"StartedAt"`
	} `json:"State"`
}

// Image is what docker image inspect prints of one image.
type Image struct {
	ID          string   `json:"Id"`
	RepoDigests []string `json:"RepoDigests"`
	Config      struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
}

type key struct{ project, service string }

// List returns every compose service on the host, sorted by project, then service.
func (r Reader) List(ctx context.Context) ([]Target, error) {
	out, err := r.Docker.Run(ctx, docker.Env(), "ps", "-a", "-q", "--no-trunc", "--filter", "label="+labelProject)
	if err != nil {
		return nil, fmt.Errorf("inventory: docker ps: %w", err)
	}
	ids := strings.Fields(string(out.Stdout))
	if len(ids) == 0 {
		return []Target{}, nil
	}
	cs, err := r.containers(ctx, ids)
	if err != nil {
		return nil, err
	}
	groups, order := group(cs)
	images := r.images(ctx, groups)
	targets := make([]Target, 0, len(order))
	for _, k := range order {
		targets = append(targets, r.target(groups[k], images))
	}
	slices.SortFunc(targets, func(a, b Target) int {
		return cmp.Or(cmp.Compare(a.Project, b.Project), cmp.Compare(a.Service, b.Service))
	})
	return targets, nil
}

// Find returns the service named exactly project/service.
func (r Reader) Find(ctx context.Context, project, service string) (Target, bool, error) {
	ts, err := r.List(ctx)
	if err != nil {
		return Target{}, false, err
	}
	for _, t := range ts {
		if t.Project == project && t.Service == service {
			return t, true, nil
		}
	}
	return Target{}, false, nil
}

// containers inspects ids. A container removed since `ps` makes docker exit 1 ("No such object"), yet it still prints
// the ones it found: those count. Any other failure is an error, whatever was printed: with the daemon gone docker
// prints "[]" too, which would read as a host without containers.
func (r Reader) containers(ctx context.Context, ids []string) ([]container, error) {
	out, err := r.Docker.Run(ctx, docker.Env(), append([]string{"inspect"}, ids...)...)
	if exit, ok := errors.AsType[*docker.ExitError](err); err != nil && (!ok || !onlyGone(exit.Stderr)) {
		return nil, fmt.Errorf("inventory: docker inspect: %w", err)
	}
	var cs []container
	if err := json.Unmarshal(out.Stdout, &cs); err != nil {
		return nil, fmt.Errorf("inventory: docker inspect: %w", err)
	}
	return cs, nil
}

// onlyGone reports whether a failed inspect's stderr holds "no such object" errors (their case differs between docker
// versions) and no other. The CLI's own warnings, an unreadable config.json's on every call, are none.
func onlyGone(stderr string) bool {
	gone := false
	for l := range strings.Lines(strings.ToLower(stderr)) {
		switch l = strings.TrimSpace(l); {
		case strings.Contains(l, "no such object"):
			gone = true
		case l != "" && !strings.HasPrefix(l, "warning:"):
			return false
		}
	}
	return gone
}

// group sorts each service's containers by container number, lowest first.
func group(cs []container) (map[key][]container, []key) {
	groups := map[key][]container{}
	var order []key
	for _, c := range cs {
		l := c.Config.Labels
		svc, ok := l[labelService]
		if !ok || strings.EqualFold(l[labelOneoff], "true") {
			continue
		}
		k := key{l[labelProject], svc}
		if _, seen := groups[k]; !seen {
			order = append(order, k)
		}
		groups[k] = append(groups[k], c)
	}
	for _, g := range groups {
		slices.SortStableFunc(g, func(a, b container) int {
			return cmp.Or(cmp.Compare(number(a), number(b)), cmp.Compare(a.Name, b.Name))
		})
	}
	return groups, order
}

func number(c container) int {
	n, err := strconv.Atoi(c.Config.Labels[labelNumber])
	if err != nil {
		return 1
	}
	return n
}

// images inspects every image the services run in one call. A failure leaves the image's fields empty: docker
// still prints the images it found.
func (r Reader) images(ctx context.Context, groups map[key][]container) map[string]Image {
	var ids []string
	for _, g := range groups {
		if id := g[0].Image; id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	found := map[string]Image{}
	if len(ids) == 0 {
		return found
	}
	slices.Sort(ids)
	out, err := r.Docker.Run(ctx, docker.Env(), append([]string{"image", "inspect"}, ids...)...)
	var imgs []Image
	if jsonErr := json.Unmarshal(out.Stdout, &imgs); err == nil {
		err = jsonErr
	}
	// A caller that left kills the inspect: no fault of docker's.
	if err != nil && ctx.Err() == nil {
		cmp.Or(r.Log, slog.Default()).Warn("image inspect failed, services are listed without their image's data",
			logging.Err(err))
	}
	for _, img := range imgs {
		found[img.ID] = img
	}
	return found
}

func (r Reader) target(g []container, images map[string]Image) Target {
	c := g[0]
	l := c.Config.Labels
	t := Target{
		Project:     l[labelProject],
		Service:     l[labelService],
		Container:   strings.TrimPrefix(c.Name, "/"),
		Replicas:    len(g),
		Image:       c.Config.Image,
		ImageID:     c.Image,
		State:       c.State.Status,
		StartedAt:   c.State.StartedAt,
		WorkingDir:  cleanPath(l[labelWorkingDir]),
		ConfigFiles: cleanList(l[labelConfigFiles]),
		EnvFiles:    cleanList(l[labelEnvFiles]),
		ConfigHash:  l[labelConfigHash],
	}
	if c.State.Health != nil {
		t.Health = c.State.Health.Status
	}
	for _, o := range g {
		if o.State.Status != "running" {
			t.State = o.State.Status
			break
		}
	}
	img, inspected := images[c.Image]
	if inspected {
		t.Digest = digest(c.Config.Image, img.RepoDigests)
		t.Version = img.Config.Labels[labelVersion]
		t.Revision = img.Config.Labels[labelRevision]
	}
	config := cmp.Or(labelReason(l, img, inspected), r.placeReason(t))
	switch {
	case r.Hostname != "" && slices.ContainsFunc(g, func(c container) bool { return c.Config.Hostname == r.Hostname }):
		t.Reason = ReasonSelf
	case t.State != "running":
		t.Reason, t.OnlyNotRunning = ReasonNotRunning, config == ""
	default:
		t.Reason = config
	}
	t.Deployable = t.Reason == ""
	return t
}

// labelReason is empty when the compose file set ship.deploy=true. Docker merges the image's labels into the
// container's, so a label the image carries with the same value counts as the image's, not compose's: an image
// must not opt a service in. An image that could not be inspected leaves the origin unknown: not opted in.
func labelReason(labels map[string]string, img Image, inspected bool) string {
	switch {
	case labels[DeployLabel] != "true":
		return ReasonNoLabel
	case !inspected:
		return ReasonImageUnread
	case img.Config.Labels[DeployLabel] == "true":
		return ReasonNoLabel
	}
	return ""
}

// placeReason is empty when the stack and its files lie where the agent may deploy.
func (r Reader) placeReason(t Target) string {
	switch {
	case r.StacksDir == "" || !below(t.WorkingDir, filepath.Clean(r.StacksDir)):
		return ReasonOutside
	case len(t.ConfigFiles) == 0 || !allBelow(t.ConfigFiles, t.WorkingDir) || !allBelow(t.EnvFiles, t.WorkingDir):
		return ReasonFiles
	}
	return ""
}

// below reports whether p lies strictly under dir, segment by segment: /srv/stacks2/x is not under /srv/stacks.
func below(p, dir string) bool {
	if !filepath.IsAbs(p) || !filepath.IsAbs(dir) || p == dir {
		return false
	}
	if dir == string(filepath.Separator) {
		return true
	}
	return strings.HasPrefix(p, dir+string(filepath.Separator))
}

func allBelow(ps []string, dir string) bool {
	return !slices.ContainsFunc(ps, func(p string) bool { return !below(p, dir) })
}

func cleanPath(p string) string {
	if p == "" {
		return ""
	}
	return filepath.Clean(p)
}

func cleanList(s string) []string {
	var ps []string
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			ps = append(ps, filepath.Clean(p))
		}
	}
	return ps
}

// digest picks the registry digest of ref's repository from RepoDigests (repo@sha256:…), else the first one's.
func digest(ref string, repoDigests []string) string {
	repo := docker.Repo(ref)
	first := ""
	for _, rd := range repoDigests {
		name, d, ok := strings.Cut(rd, "@")
		if !ok {
			continue
		}
		if docker.Repo(name) == repo {
			return d
		}
		if first == "" {
			first = d
		}
	}
	return first
}
