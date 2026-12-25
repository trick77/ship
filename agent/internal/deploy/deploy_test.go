package deploy

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/trick77/ship/agent/internal/docker"
	"github.com/trick77/ship/agent/internal/inventory"
	"github.com/trick77/ship/kit/waittest"
)

const imageJSON = `[{"Id":"sha256:new","Config":{"Labels":{"org.opencontainers.image.version":%q}}}]`

type call struct {
	env, args []string
}

// step answers one kind of docker call: "ps", "wait", "config", "id", "pull", "inspect", "tag", "up", "rm".
type step func(ctx context.Context, args []string) (docker.Output, error)

type fakeDocker struct {
	mu    sync.Mutex
	calls []call
	steps map[string]step
}

func kind(args []string) string {
	switch args[0] {
	case "run":
		switch {
		case slices.Contains(args, "up"):
			return "up"
		case slices.Contains(args, "config"):
			return "config"
		}
		return "pull"
	case "image":
		if slices.Contains(args, "--format") {
			return "id"
		}
		return "inspect"
	}
	return args[0]
}

func (f *fakeDocker) Run(ctx context.Context, env []string, args ...string) (docker.Output, error) {
	f.mu.Lock()
	f.calls = append(f.calls, call{env: env, args: args})
	s := f.steps[kind(args)]
	f.mu.Unlock()
	if s == nil {
		return docker.Output{}, errors.New("unexpected call: " + strings.Join(args, " "))
	}
	return s(ctx, args)
}

func (f *fakeDocker) called(k string) [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out [][]string
	for _, c := range f.calls {
		if kind(c.args) == k {
			out = append(out, c.args)
		}
	}
	return out
}

// reply answers with stdout and err; an *docker.ExitError's stderr is the output's stderr too, as docker.CLI does it.
func reply(stdout string, err error) step {
	stderr := ""
	if e, ok := errors.AsType[*docker.ExitError](err); ok {
		stderr = e.Stderr
	}
	return replyStd(stdout, stderr, err)
}

func replyStd(stdout, stderr string, err error) step {
	return func(context.Context, []string) (docker.Output, error) {
		return docker.Output{Stdout: []byte(stdout), Stderr: []byte(stderr)}, err
	}
}

// do turns a test's func into a step answering with empty output.
func do(f func(ctx context.Context, args []string) error) step {
	return func(ctx context.Context, args []string) (docker.Output, error) { return docker.Output{}, f(ctx, args) }
}

func version(v string) step { return reply(fmt.Sprintf(imageJSON, v), nil) }

// configures answers compose config: the service app on ref.
func configures(ref string) step {
	return reply(fmt.Sprintf(`{"name":"p","services":{"app":{"image":%q}}}`, ref), nil)
}

// fakeFinder answers the first Find per project with before, every later one with after.
type fakeFinder struct {
	mu     sync.Mutex
	seen   map[string]int
	before func(project string) inventory.Target
	after  func(project string) inventory.Target
	err    error
}

func (f *fakeFinder) Find(_ context.Context, project, service string) (inventory.Target, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return inventory.Target{}, false, f.err
	}
	if service != "app" {
		return inventory.Target{}, false, nil
	}
	if f.seen == nil {
		f.seen = map[string]int{}
	}
	f.seen[project]++
	if f.seen[project] > 1 && f.after != nil {
		return f.after(project), true, nil
	}
	return f.before(project), true, nil
}

func target(project string) inventory.Target {
	return inventory.Target{
		Project: project, Service: "app", Image: "reg.local/app:latest",
		ImageID: "sha256:old", Digest: "sha256:d-old", Version: "1.0.0", Deployable: true,
		WorkingDir: "/srv/stacks/" + project, ConfigFiles: []string{"/srv/stacks/" + project + "/compose.yaml"},
	}
}

func targetAfter(project string) inventory.Target {
	t := target(project)
	t.ImageID, t.Digest, t.Version = "sha256:new", "sha256:d-new", "1.2.3"
	return t
}

func newFinder() *fakeFinder { return &fakeFinder{before: target, after: targetAfter} }

func happySteps() map[string]step {
	return map[string]step{
		"ps": reply("", nil), "config": configures("reg.local/app:latest"), "id": reply("sha256:old\n", nil),
		"pull": reply("pulled\n", nil), "inspect": version("1.2.3"), "up": reply("started\n", nil),
	}
}

func newRunner(t *testing.T, d *fakeDocker, f Finder, logBuf *bytes.Buffer) *Runner {
	t.Helper()
	if logBuf == nil {
		logBuf = &bytes.Buffer{}
	}
	return New(t.Context(), Options{
		Docker: d, Inventory: f, HelperImage: "sha256:agent",
		Log: slog.New(slog.NewTextHandler(logBuf, nil)),
	})
}

func run(t *testing.T, r *Runner, req Request) Deploy {
	t.Helper()
	d, err := r.Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	r.Wait()
	got, ok := r.Get(d.ID)
	if !ok {
		t.Fatal("run gone")
	}
	return got
}

func TestHappyPath(t *testing.T) {
	var states []State
	var r *Runner
	record := func(s step) step {
		return func(ctx context.Context, args []string) (docker.Output, error) {
			d, _ := r.Last("p", "app")
			states = append(states, d.State)
			return s(ctx, args)
		}
	}
	steps := happySteps()
	steps["pull"] = record(steps["pull"])
	steps["up"] = record(steps["up"])
	var logBuf bytes.Buffer
	r = newRunner(t, &fakeDocker{steps: steps}, newFinder(), &logBuf)

	d, err := r.Start(context.Background(), Request{Project: "p", Service: "app", ExpectVersion: "1.2.3", By: "192.0.2.7"})
	if err != nil {
		t.Fatal(err)
	}
	if d.State != Queued || len(d.ID) != 16 || d.Before.ImageID != "sha256:old" {
		t.Fatalf("queued = %+v", d)
	}
	r.Wait()
	got, _ := r.Get(d.ID)
	states = append(states, got.State)
	if want := []State{Pulling, Starting, Done}; !reflect.DeepEqual(states, want) {
		t.Fatalf("states = %v, want %v", states, want)
	}
	if got.Before != (Snapshot{"sha256:old", "sha256:d-old", "1.0.0"}) ||
		got.After != (Snapshot{"sha256:new", "sha256:d-new", "1.2.3"}) {
		t.Fatalf("before/after = %+v / %+v", got.Before, got.After)
	}
	if got.EndedAt == nil || got.Error != "" || got.Log != "reg.local/app:latest\npulled\nstarted\n" {
		t.Fatalf("done = %+v", got)
	}
	line := logBuf.String()
	for _, want := range []string{"msg=deploy", "run_id=" + d.ID, "ip=192.0.2.7", "project=p", "service=app",
		"image=reg.local/app:latest", "before=sha256:old", "after=sha256:new", "version=1.2.3", "state=done"} {
		if !strings.Contains(line, want) {
			t.Errorf("audit line %q lacks %q", line, want)
		}
	}
}

// The helper's image gone from the host is pulled back by its digest before config, under the pull's timeout; one
// still there is not pulled; a failed pull fails the deploy before any helper runs.
func TestHelperImagePulledBack(t *testing.T) {
	const helper = "ghcr.io/x/agent@sha256:aa"
	for _, tc := range []struct {
		name      string
		present   bool
		pullErr   error
		wantPull  bool
		wantState State
	}{
		{"gone", false, nil, true, Done},
		{"present", true, nil, false, Done},
		{"pull fails", false, &docker.ExitError{Code: 1, Stderr: "denied"}, true, Failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &fakeDocker{steps: happySteps()}
			id := d.steps["id"]
			d.steps["id"] = func(ctx context.Context, args []string) (docker.Output, error) {
				if args[len(args)-1] == helper && !tc.present {
					return docker.Output{}, &docker.ExitError{Code: 1, Stderr: "No such image"}
				}
				return id(ctx, args)
			}
			pull := d.steps["pull"]
			d.steps["pull"] = func(ctx context.Context, args []string) (docker.Output, error) {
				if args[0] == "pull" {
					return reply("", tc.pullErr)(ctx, args)
				}
				return pull(ctx, args)
			}
			r := New(t.Context(), Options{Docker: d, Inventory: newFinder(), HelperImage: helper,
				Log: slog.New(slog.DiscardHandler)})
			got := run(t, r, Request{Project: "p", Service: "app"})
			pulled := slices.ContainsFunc(d.called("pull"), func(a []string) bool {
				return slices.Equal(a, []string{"pull", "--quiet", helper})
			})
			if pulled != tc.wantPull || got.State != tc.wantState {
				t.Fatalf("pulled %v, %+v", pulled, got)
			}
			if tc.pullErr != nil && (got.Error != "helper image: exit status 1: denied" || len(d.called("config")) != 0) {
				t.Fatalf("got %+v, config %v", got, d.called("config"))
			}
		})
	}
}

func TestPullFails(t *testing.T) {
	d := &fakeDocker{steps: happySteps()}
	d.steps["pull"] = reply("", &docker.ExitError{Code: 1, Stderr: "progress\nmanifest unknown"})
	got := run(t, newRunner(t, d, newFinder(), nil), Request{Project: "p", Service: "app"})
	if got.State != Failed || got.Error != "pull: exit status 1: manifest unknown" {
		t.Fatalf("got %+v", got)
	}
	if got.EndedAt == nil || !strings.Contains(got.Log, "manifest unknown") {
		t.Fatalf("got %+v", got)
	}
	if len(d.called("up")) != 0 || len(d.called("inspect")) != 0 {
		t.Fatal("ran past a failed pull")
	}
}

func TestVersionMismatchRetags(t *testing.T) {
	d := &fakeDocker{steps: happySteps()}
	d.steps["inspect"] = version("1.3.0")
	d.steps["tag"] = reply("", nil)
	got := run(t, newRunner(t, d, newFinder(), nil), Request{Project: "p", Service: "app", ExpectVersion: "v1.4.0"})
	if got.State != Failed || got.Error != `pulled version "1.3.0", expected "v1.4.0"` {
		t.Fatalf("got %+v", got)
	}
	if tags := d.called("tag"); !reflect.DeepEqual(tags, [][]string{{"tag", "sha256:old", "reg.local/app:latest"}}) {
		t.Fatalf("tag calls = %v", tags)
	}
	if len(d.called("up")) != 0 {
		t.Fatal("up ran after a version mismatch")
	}
}

func TestVersionMismatchRetagFails(t *testing.T) {
	d := &fakeDocker{steps: happySteps()}
	d.steps["inspect"] = version("")
	d.steps["tag"] = reply("", &docker.ExitError{Code: 1, Stderr: "no such image"})
	got := run(t, newRunner(t, d, newFinder(), nil), Request{Project: "p", Service: "app", ExpectVersion: "1.4.0"})
	if want := `pulled version "", expected "1.4.0"; re-tag: exit status 1: no such image`; got.Error != want {
		t.Fatalf("error = %q, want %q", got.Error, want)
	}
}

func TestVersionMismatchPinnedRef(t *testing.T) {
	d := &fakeDocker{steps: happySteps()}
	d.steps["inspect"] = version("1.3.0")
	d.steps["config"] = configures("reg.local/app@sha256:abc")
	got := run(t, newRunner(t, d, newFinder(), nil), Request{Project: "p", Service: "app", ExpectVersion: "1.4.0"})
	if got.State != Failed || len(d.called("tag")) != 0 || len(d.called("up")) != 0 {
		t.Fatalf("got %+v, calls %v", got, d.calls)
	}
}

func TestVersionLeadingV(t *testing.T) {
	d := &fakeDocker{steps: happySteps()}
	got := run(t, newRunner(t, d, newFinder(), nil), Request{Project: "p", Service: "app", ExpectVersion: "v1.2.3"})
	if got.State != Done {
		t.Fatalf("got %+v", got)
	}
}

func TestInspectFails(t *testing.T) {
	d := &fakeDocker{steps: happySteps()}
	d.steps["inspect"] = reply("[]", nil)
	got := run(t, newRunner(t, d, newFinder(), nil), Request{Project: "p", Service: "app"})
	if got.State != Failed || got.Error != "inspect: no image" {
		t.Fatalf("got %+v", got)
	}
	d.steps["inspect"] = reply("{", nil)
	got = run(t, newRunner(t, d, newFinder(), nil), Request{Project: "p", Service: "app"})
	if got.State != Failed || !strings.HasPrefix(got.Error, "inspect: ") {
		t.Fatalf("got %+v", got)
	}
}

// The pull moved the tag: a run that ends without having verified it points the ref back, shutdown included.
func TestUnverifiedPullRetags(t *testing.T) {
	broken := &docker.ExitError{Code: 1, Stderr: "daemon hiccup"}
	for _, tc := range []struct {
		name    string
		cancel  bool // the runner's context ends during inspect
		inspect step
		tagErr  error
		want    string
	}{
		{"inspect fails", false, reply("", broken), nil, "inspect: exit status 1: daemon hiccup"},
		{"inspect fails, re-tag too", false, reply("", broken), &docker.ExitError{Code: 1, Stderr: "no such image"},
			"inspect: exit status 1: daemon hiccup; re-tag: exit status 1: no such image"},
		{"shutdown during inspect", true, reply("", errors.New("signal: killed")), nil, "inspect: context canceled"},
		{"shutdown before a mismatch's re-tag", true, version("1.3.0"), nil, `pulled version "1.3.0", expected "1.4.0"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			d := &fakeDocker{steps: happySteps()}
			d.steps["inspect"] = func(ctx context.Context, args []string) (docker.Output, error) {
				if tc.cancel {
					cancel()
				}
				return tc.inspect(ctx, args)
			}
			d.steps["tag"] = do(func(ctx context.Context, _ []string) error {
				if _, ok := ctx.Deadline(); !ok {
					t.Error("re-tag runs without a timeout")
				}
				return cmp.Or(ctx.Err(), tc.tagErr)
			})
			r := New(ctx, Options{Docker: d, Inventory: newFinder(), Log: slog.New(slog.DiscardHandler)})
			got := run(t, r, Request{Project: "p", Service: "app", ExpectVersion: "1.4.0"})
			if got.State != Failed || got.Error != tc.want || len(d.called("up")) != 0 {
				t.Fatalf("got %+v, want error %q", got, tc.want)
			}
			if tags := d.called("tag"); !reflect.DeepEqual(tags, [][]string{{"tag", "sha256:old", "reg.local/app:latest"}}) {
				t.Fatalf("tag calls = %v", tags)
			}
		})
	}
}

// A pull that fails or is cancelled may have moved the tag already: the ref goes back to the image it named before,
// unless it names the expected version, which another project's pull of the same ref may have brought.
func TestFailedPullRetags(t *testing.T) {
	const ref = "reg.local/app:latest"
	failed := &docker.ExitError{Code: 1, Stderr: "manifest unknown"}
	back := [][]string{{"tag", "sha256:old", ref}}
	for _, tc := range []struct {
		name     string
		ref      string
		expect   string
		before   string // the ref's image before the pull, empty when absent
		after    string // and after it, empty when the inspect fails
		version  string // the version label of after, default 1.3.0
		shutdown bool   // the pull hangs until the runner's context ends
		timeout  bool   // the pull hangs until its timeout
		tagErr   error
		wantTags [][]string
		want     string
	}{
		{name: "moved", ref: ref, expect: "1.4.0", before: "sha256:old", after: "sha256:new", wantTags: back,
			want: "pull: exit status 1: manifest unknown"},
		{name: "moved, re-tag fails", ref: ref, expect: "1.4.0", before: "sha256:old", after: "sha256:new",
			tagErr: &docker.ExitError{Code: 1, Stderr: "no such image"}, wantTags: back,
			want: "pull: exit status 1: manifest unknown; re-tag: exit status 1: no such image"},
		{name: "moved, shutdown", ref: ref, expect: "1.4.0", before: "sha256:old", after: "sha256:new", shutdown: true,
			wantTags: back, want: "pull: context canceled"},
		{name: "moved, timeout", ref: ref, expect: "1.4.0", before: "sha256:old", after: "sha256:new", timeout: true,
			wantTags: back, want: "pull: context deadline exceeded"},
		{name: "unknown after", ref: ref, expect: "1.4.0", before: "sha256:old", wantTags: back,
			want: "pull: exit status 1: manifest unknown"},
		{name: "moved to the expected version", ref: ref, expect: "v1.4.0", before: "sha256:old", after: "sha256:new",
			version: "1.4.0", want: "pull: exit status 1: manifest unknown"},
		{name: "moved to the expected version, timeout", ref: ref, expect: "1.4.0", before: "sha256:old",
			after: "sha256:new", version: "1.4.0", timeout: true, want: "pull: context deadline exceeded"},
		{name: "not moved", ref: ref, expect: "1.4.0", before: "sha256:old", after: "sha256:old",
			want: "pull: exit status 1: manifest unknown"},
		{name: "absent before", ref: ref, expect: "1.4.0", after: "sha256:new",
			want: "pull: exit status 1: manifest unknown"},
		{name: "digest", ref: "reg.local/app@sha256:abc", expect: "1.4.0", before: "sha256:old", after: "sha256:new",
			want: "pull: exit status 1: manifest unknown"},
		{name: "nothing expected", ref: ref, before: "sha256:old", after: "sha256:new",
			want: "pull: exit status 1: manifest unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			image := tc.before
			d := &fakeDocker{steps: happySteps()}
			d.steps["config"] = configures(tc.ref)
			inspect := func(answer func() string) step {
				return func(ctx context.Context, args []string) (docker.Output, error) {
					if err := ctx.Err(); err != nil {
						return docker.Output{}, err
					}
					if image == "" {
						return docker.Output{}, &docker.ExitError{Code: 1, Stderr: "No such image"}
					}
					return reply(answer(), nil)(ctx, args)
				}
			}
			d.steps["id"] = inspect(func() string { return image + "\n" })
			d.steps["inspect"] = inspect(func() string {
				return fmt.Sprintf(`[{"Id":%q,"Config":{"Labels":{"org.opencontainers.image.version":%q}}}]`,
					image, cmp.Or(tc.version, "1.3.0"))
			})
			d.steps["pull"] = do(func(ctx context.Context, _ []string) error {
				image = tc.after
				if tc.shutdown {
					cancel()
				}
				if tc.shutdown || tc.timeout {
					<-ctx.Done()
					return errors.New("signal: killed")
				}
				return failed
			})
			d.steps["rm"] = reply("", nil)
			d.steps["tag"] = do(func(ctx context.Context, _ []string) error { return cmp.Or(ctx.Err(), tc.tagErr) })
			o := Options{Docker: d, Inventory: newFinder(), Log: slog.New(slog.DiscardHandler)}
			if tc.timeout {
				o.PullTimeout = time.Millisecond
			}
			got := run(t, New(ctx, o), Request{Project: "p", Service: "app", ExpectVersion: tc.expect})
			if got.State != Failed || got.Error != tc.want || len(d.called("up")) != 0 {
				t.Fatalf("got %+v, want error %q", got, tc.want)
			}
			if tags := d.called("tag"); !reflect.DeepEqual(tags, tc.wantTags) {
				t.Fatalf("tag calls = %v, want %v", tags, tc.wantTags)
			}
		})
	}
}

// upTimesOut runs a deploy of p whose up outlives its deadline, then gives later runs the default one.
func upTimesOut(t *testing.T, r *Runner, d *fakeDocker) Deploy {
	t.Helper()
	up := d.steps["up"]
	d.steps["up"] = hangs()
	wait, grace := r.o.WaitTimeout, r.upGrace
	r.o.WaitTimeout, r.upGrace = time.Millisecond, 0
	got := run(t, r, Request{Project: "p", Service: "app"})
	r.o.WaitTimeout, r.upGrace = wait, grace
	d.steps["up"] = up
	return got
}

// Removed between the old container's stop and the new one's create, up would leave the service down.
func TestUpTimeoutLeavesHelper(t *testing.T) {
	d := &fakeDocker{steps: happySteps()}
	d.steps["rm"] = reply("", nil)
	got := upTimesOut(t, newRunner(t, d, newFinder(), nil), d)
	if rm := d.called("rm"); len(rm) != 0 {
		t.Errorf("rm calls = %v", rm)
	}
	if got.State != Failed || got.Error != "up: still running after 1ms, left to finish: context deadline exceeded" {
		t.Fatalf("got %+v", got)
	}
}

// listing answers docker ps on a host that runs these containers, name → labels: the names matching every filter.
func listing(running map[string][]string) step {
	return func(_ context.Context, args []string) (docker.Output, error) {
		var out strings.Builder
		for _, name := range slices.Sorted(maps.Keys(running)) {
			match := true
			for i, a := range args {
				if a == "--filter" && !slices.Contains(running[name], strings.TrimPrefix(args[i+1], "label=")) {
					match = false
				}
			}
			if match {
				out.WriteString(name + "\n")
			}
		}
		return docker.Output{Stdout: []byte(out.String())}, nil
	}
}

func helperLabels(project, step string) []string {
	return []string{"ship.deploy.project=" + project, "ship.deploy.step=" + step}
}

// hangs answers a docker call that ends only with its context.
func hangs() step {
	return do(func(ctx context.Context, _ []string) error {
		<-ctx.Done()
		return errors.New("signal: killed")
	})
}

// Two ups of one project would fight over its containers, and a pull would swap the image under the first: the next
// run waits for the one left behind before anything else, a restarted agent's too.
func TestNextRunWaitsForLeftUp(t *testing.T) {
	d := &fakeDocker{steps: happySteps()}
	left := "ship-deploy-" + upTimesOut(t, newRunner(t, d, newFinder(), nil), d).ID + "-up"
	up := d.called("up")[0]
	var labels []string
	for i, a := range up[:slices.Index(up, "sha256:agent")] {
		if a == "--label" {
			labels = append(labels, up[i+1])
		}
	}
	running := map[string][]string{
		left:                 labels,
		"ship-deploy-x-pull": helperLabels("p", "pull"),
		"ship-deploy-y-up":   helperLabels("other", "up"),
	}
	d.steps["ps"] = listing(running)
	started, release := make(chan struct{}), make(chan struct{})
	d.steps["wait"] = do(func(context.Context, []string) error {
		close(started)
		<-release
		delete(running, left)
		return nil
	})

	r := newRunner(t, d, newFinder(), nil)
	if got := run(t, r, Request{Project: "q", Service: "app"}); got.State != Done || len(d.called("wait")) != 0 {
		t.Fatalf("another project: %+v, wait %v", got, d.called("wait"))
	}
	configs := len(d.called("config"))
	dep, err := r.Start(context.Background(), Request{Project: "p", Service: "app"})
	if err != nil {
		t.Fatal(err)
	}
	waittest.Done(t, "wait for the earlier up", started)
	if n := len(d.called("config")); n != configs {
		t.Errorf("%d helpers ran beside the earlier up", n-configs)
	}
	close(release)
	r.Wait()
	if got, _ := r.Get(dep.ID); got.State != Done {
		t.Fatalf("after the earlier up: %+v", got)
	}
	if w := d.called("wait"); !reflect.DeepEqual(w, [][]string{{"wait", left}}) {
		t.Fatalf("wait calls = %v, want one for %s", w, left)
	}
	if rm := d.called("rm"); len(rm) != 0 {
		t.Fatalf("rm calls = %v", rm)
	}
}

func TestEarlierUpUnclear(t *testing.T) {
	const left = "ship-deploy-x-up"
	hiccup := &docker.ExitError{Code: 1, Stderr: "daemon hiccup"}
	for _, tc := range []struct {
		name string
		gone bool // the helper has left the list once wait returns
		ps   error
		want string
	}{
		{name: "ps fails", ps: hiccup, want: "earlier up: exit status 1: daemon hiccup"},
		{name: "wait fails", want: "earlier up ship-deploy-x-up: exit status 1: daemon hiccup"},
		{name: "wait fails, helper gone", gone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			running := map[string][]string{left: helperLabels("p", "up")}
			d := &fakeDocker{steps: happySteps()}
			d.steps["ps"] = listing(running)
			if tc.ps != nil {
				d.steps["ps"] = reply("", tc.ps)
			}
			d.steps["wait"] = do(func(context.Context, []string) error {
				if tc.gone {
					delete(running, left)
				}
				return hiccup
			})
			got := run(t, newRunner(t, d, newFinder(), nil), Request{Project: "p", Service: "app"})
			state, configs := Done, 1
			if tc.want != "" {
				state, configs = Failed, 0
			}
			if got.State != state || got.Error != tc.want || len(d.called("config")) != configs {
				t.Fatalf("got %+v, want %s %q", got, state, tc.want)
			}
			if rm := d.called("rm"); len(rm) != 0 {
				t.Fatalf("rm calls = %v", rm)
			}
		})
	}
}

// A hung up must not lock its project: past the budget of a second up it goes.
func TestHungUpRemoved(t *testing.T) {
	const left = "ship-deploy-x-up"
	for _, tc := range []struct {
		name  string
		gone  bool // it exits just as the budget ends
		rmErr error
		want  string
		warn  bool
	}{
		{name: "removed", warn: true},
		{name: "gone by then", gone: true},
		{name: "remove fails", rmErr: &docker.ExitError{Code: 1, Stderr: "could not kill"},
			want: "earlier up ship-deploy-x-up: still running after 1ms, remove: exit status 1: could not kill"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			running := map[string][]string{left: helperLabels("p", "up")}
			d := &fakeDocker{steps: happySteps()}
			d.steps["ps"] = listing(running)
			d.steps["wait"] = func(ctx context.Context, args []string) (docker.Output, error) {
				out, err := hangs()(ctx, args)
				if tc.gone {
					delete(running, left)
				}
				return out, err
			}
			d.steps["rm"] = do(func(ctx context.Context, _ []string) error { return cmp.Or(ctx.Err(), tc.rmErr) })
			var logBuf bytes.Buffer
			r := newRunner(t, d, newFinder(), &logBuf)
			r.o.WaitTimeout, r.upGrace = time.Millisecond, 0
			got := run(t, r, Request{Project: "p", Service: "app"})
			state := Done
			if tc.want != "" {
				state = Failed
			}
			if got.State != state || got.Error != tc.want {
				t.Fatalf("got %+v, want %s %q", got, state, tc.want)
			}
			var rms [][]string
			if !tc.gone {
				rms = [][]string{{"rm", "-f", left}}
			}
			if rm := d.called("rm"); !reflect.DeepEqual(rm, rms) {
				t.Fatalf("rm calls = %v, want %v", rm, rms)
			}
			if l := logBuf.String(); strings.Contains(l, "level=WARN") != tc.warn || tc.warn && !strings.Contains(l, "helper="+left) {
				t.Fatalf("log %q", l)
			}
		})
	}
}

// Shutdown while waiting is no verdict on the earlier up: it is left to finish.
func TestCancelDuringEarlierUp(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := &fakeDocker{steps: happySteps()}
	d.steps["ps"] = listing(map[string][]string{"ship-deploy-x-up": helperLabels("p", "up")})
	d.steps["wait"] = func(ctx context.Context, args []string) (docker.Output, error) {
		cancel()
		return hangs()(ctx, args)
	}
	r := New(ctx, Options{Docker: d, Inventory: newFinder(), Log: slog.New(slog.DiscardHandler)})
	got := run(t, r, Request{Project: "p", Service: "app"})
	if got.State != Failed || got.Error != "earlier up ship-deploy-x-up: context canceled" || len(d.called("rm")) != 0 {
		t.Fatalf("got %+v, rm %v", got, d.called("rm"))
	}
}

func TestUpFails(t *testing.T) {
	d := &fakeDocker{steps: happySteps()}
	d.steps["up"] = reply("up out", &docker.ExitError{Code: 1, Stderr: "container p-app-1 is unhealthy"})
	got := run(t, newRunner(t, d, newFinder(), nil), Request{Project: "p", Service: "app"})
	if got.State != Failed || got.Error != "up: exit status 1: container p-app-1 is unhealthy" {
		t.Fatalf("got %+v", got)
	}
	if got.Log != "reg.local/app:latest\npulled\ncontainer p-app-1 is unhealthy\nup out" {
		t.Fatalf("log = %q", got.Log)
	}
}

// Compose writes progress and warnings to stderr and exits 0: the log of a successful run holds them.
func TestLogKeepsStderrOnSuccess(t *testing.T) {
	d := &fakeDocker{steps: happySteps()}
	d.steps["pull"] = replyStd("", "WARN The \"TAG\" variable is not set. Defaulting to a blank string.", nil)
	d.steps["up"] = replyStd("", "Container p-app-1 Started", nil)
	got := run(t, newRunner(t, d, newFinder(), nil), Request{Project: "p", Service: "app"})
	want := "reg.local/app:latest\nWARN The \"TAG\" variable is not set. Defaulting to a blank string.\nContainer p-app-1 Started"
	if got.State != Done || got.Log != want {
		t.Fatalf("got %+v\nlog %q\nwant %q", got, got.Log, want)
	}
}

// changedRef: the service runs app:1.2, the compose file names app:1.3 now (.env changed).
func changedRef(t *testing.T, pulled string, prev step) (Deploy, *fakeDocker, string) {
	t.Helper()
	d := &fakeDocker{steps: happySteps()}
	d.steps["config"] = configures("app:1.3")
	d.steps["id"] = prev
	d.steps["inspect"] = version(pulled)
	d.steps["tag"] = reply("", nil)
	f := newFinder()
	f.before = func(p string) inventory.Target {
		tg := target(p)
		tg.Image, tg.ImageID = "app:1.2", "sha256:running"
		return tg
	}
	f.after = func(p string) inventory.Target {
		tg := targetAfter(p)
		tg.Image, tg.Version = "app:1.3", pulled
		return tg
	}
	var logBuf bytes.Buffer
	got := run(t, newRunner(t, d, f, &logBuf), Request{Project: "p", Service: "app", ExpectVersion: "1.3"})
	return got, d, logBuf.String()
}

func TestChangedRef(t *testing.T) {
	got, d, audit := changedRef(t, "1.3", reply("sha256:prev13\n", nil))
	if got.State != Done || got.Before.ImageID != "sha256:running" {
		t.Fatalf("got %+v", got)
	}
	for _, k := range []string{"id", "inspect"} {
		if c := d.called(k); len(c) != 1 || c[0][len(c[0])-1] != "app:1.3" {
			t.Fatalf("%s calls = %v", k, c)
		}
	}
	if cfg := d.called("config"); len(cfg) != 1 || !slices.Equal(cfg[0][len(cfg[0])-4:], []string{"config", "--format", "json", "app"}) {
		t.Fatalf("config calls = %v", cfg)
	}
	if !strings.Contains(audit, "image=app:1.3 ") {
		t.Fatalf("audit line %q", audit)
	}
	order := make([]string, 0, len(d.calls))
	for _, c := range d.calls {
		order = append(order, kind(c.args))
	}
	if want := []string{"ps", "config", "id", "pull", "inspect", "up"}; !slices.Equal(order, want) {
		t.Fatalf("calls = %v, want %v", order, want)
	}
}

func TestChangedRefMismatchRetagsToPrePull(t *testing.T) {
	got, d, _ := changedRef(t, "1.4", reply("sha256:prev13\n", nil))
	if got.State != Failed || got.Error != `pulled version "1.4", expected "1.3"` {
		t.Fatalf("got %+v", got)
	}
	if tags := d.called("tag"); !reflect.DeepEqual(tags, [][]string{{"tag", "sha256:prev13", "app:1.3"}}) {
		t.Fatalf("tag calls = %v", tags)
	}
}

func TestRetagSkippedWhenRefWasAbsent(t *testing.T) {
	got, d, _ := changedRef(t, "1.4", reply("", &docker.ExitError{Code: 1, Stderr: "Error: No such image: app:1.3"}))
	if got.State != Failed || got.Error != `pulled version "1.4", expected "1.3"` {
		t.Fatalf("got %+v", got)
	}
	if tags := d.called("tag"); len(tags) != 0 || len(d.called("up")) != 0 {
		t.Fatalf("tag calls = %v, up %v", tags, d.called("up"))
	}
}

// Compose's config holds the services app depends on too, and every environment value: app's image is the one
// deployed, no value reaches the log the API returns.
func TestConfigNamesOwnImage(t *testing.T) {
	for name, tc := range map[string]struct{ app, images, want string }{
		"image":      {`{"image":"app:1.3","environment":{"KEY":"hunter2"}}`, "", "app:1.3"},
		"build only": {`{"build":{"context":"/srv"},"environment":{"KEY":"hunter2"}}`, "db:1\nstack-app\n", "stack-app"},
		// COMPOSE_COMPATIBILITY=true in the stack's .env.
		"build only, compatibility": {`{"build":{"context":"/srv"}}`, "stack-db\nstack_app\n", "stack_app"},
	} {
		t.Run(name, func(t *testing.T) {
			d := &fakeDocker{steps: happySteps()}
			d.steps["config"] = func(ctx context.Context, args []string) (docker.Output, error) {
				if slices.Contains(args, "--images") {
					return reply(tc.images, nil)(ctx, args)
				}
				return replyStd(`{"name":"stack","services":{"a-cache":{"image":"cache:1"},"app":`+tc.app+
					`,"db":{"image":"db:1"}}}`, "WARN obsolete version", nil)(ctx, args)
			}
			got := run(t, newRunner(t, d, newFinder(), nil), Request{Project: "p", Service: "app"})
			if got.State != Done {
				t.Fatalf("got %+v", got)
			}
			if c := d.called("inspect"); len(c) != 1 || c[0][len(c[0])-1] != tc.want {
				t.Fatalf("inspect calls = %v, want %s", c, tc.want)
			}
			if strings.Contains(got.Log, "hunter2") || !strings.Contains(got.Log, "WARN obsolete version") ||
				!strings.Contains(got.Log, tc.want+"\n") {
				t.Fatalf("log = %q", got.Log)
			}
		})
	}
}

func TestConfigFailsWithoutLeak(t *testing.T) {
	d := &fakeDocker{steps: happySteps()}
	d.steps["config"] = reply(`{"services":{"app":{"environment":{"KEY":"hunter2"`, &docker.ExitError{Code: 1, Stderr: "killed"})
	got := run(t, newRunner(t, d, newFinder(), nil), Request{Project: "p", Service: "app"})
	if got.State != Failed || got.Error != "config: exit status 1: killed" || strings.Contains(got.Log, "hunter2") {
		t.Fatalf("got %+v", got)
	}
}

func TestConfigFails(t *testing.T) {
	for name, s := range map[string]step{
		"exit":       reply("", &docker.ExitError{Code: 15, Stderr: "service \"app\" has neither an image nor a build context"}),
		"no output":  reply("\n  \n", nil),
		"no service": reply(`{"name":"p","services":{"db":{"image":"db:1"}}}`, nil),
		"no name":    reply(`{"services":{"app":{}}}`, nil),
	} {
		t.Run(name, func(t *testing.T) {
			d := &fakeDocker{steps: happySteps()}
			d.steps["config"] = s
			got := run(t, newRunner(t, d, newFinder(), nil), Request{Project: "p", Service: "app"})
			if got.State != Failed || !strings.HasPrefix(got.Error, "config: ") || len(d.called("pull")) != 0 {
				t.Fatalf("got %+v, calls %v", got, d.calls)
			}
		})
	}
}

// laterFinder finds the target once, then answers with found and err.
type laterFinder struct {
	n     int
	found bool
	err   error
}

func (l *laterFinder) Find(_ context.Context, p, _ string) (inventory.Target, bool, error) {
	l.n++
	if l.n == 1 {
		return target(p), true, nil
	}
	return target(p), l.found, l.err
}

func TestAfterFindFails(t *testing.T) {
	f := &laterFinder{err: errors.New("socket gone")}
	got := run(t, newRunner(t, &fakeDocker{steps: happySteps()}, f, nil), Request{Project: "p", Service: "app"})
	if got.State != Failed || got.Error != "after: socket gone" {
		t.Fatalf("got %+v", got)
	}
}

func TestAfterServiceGone(t *testing.T) {
	got := run(t, newRunner(t, &fakeDocker{steps: happySteps()}, &laterFinder{}, nil), Request{Project: "p", Service: "app"})
	if got.State != Failed || got.Error != "after: service gone" {
		t.Fatalf("got %+v", got)
	}
}

// Under `pull_policy: always` up pulls again: a tag pushed after the check is what runs then.
func TestStartedVersionMismatch(t *testing.T) {
	for _, tc := range []struct{ name, expect, started, wantError string }{
		{"other version", "1.2.3", "1.3.0", `started version "1.3.0", expected "1.2.3"`},
		{"no version", "1.2.3", "", `started version "", expected "1.2.3"`},
		{"leading v", "1.2.3", "v1.2.3", ""},
		{"nothing expected", "", "1.3.0", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &fakeDocker{steps: happySteps()}
			pulled := d.steps["inspect"]
			d.steps["inspect"] = func(ctx context.Context, args []string) (docker.Output, error) {
				if args[len(args)-1] == "sha256:new" {
					return version(tc.started)(ctx, args)
				}
				return pulled(ctx, args)
			}
			f := newFinder()
			f.after = func(p string) inventory.Target {
				tg := targetAfter(p)
				tg.Version = tc.started
				return tg
			}
			got := run(t, newRunner(t, d, f, nil), Request{Project: "p", Service: "app", ExpectVersion: tc.expect})
			want := Done
			if tc.wantError != "" {
				want = Failed
			}
			if got.State != want || got.Error != tc.wantError || len(d.called("up")) != 1 || len(d.called("tag")) != 0 {
				t.Fatalf("got %+v, want %s %q", got, want, tc.wantError)
			}
		})
	}
}

// The inventory swallows a failed image inspect: its empty version is no verdict, the running image is read directly.
func TestStartedVersionNotInspected(t *testing.T) {
	for _, tc := range []struct {
		name, expect, imageID string
		started               step // inspect of the running image
		wantInspects          int  // of the running image
		wantVersion           string
		wantError             string
	}{
		{"matches", "v1.2.3", "sha256:new", version("1.2.3"), 1, "1.2.3", ""},
		{"differs", "1.2.3", "sha256:new", version("1.3.0"), 1, "", `started version "1.3.0", expected "1.2.3"`},
		{"no label", "1.2.3", "sha256:new", reply(`[{"Id":"sha256:new","Config":{}}]`, nil), 1, "",
			`started version "", expected "1.2.3"`},
		{"inspect fails", "1.2.3", "sha256:new", reply("", &docker.ExitError{Code: 1, Stderr: "daemon hiccup"}), 1, "",
			"after: inspect: exit status 1: daemon hiccup"},
		{"no image id", "1.2.3", "", nil, 0, "", "after: inspect: no image id"},
		{"nothing expected", "", "sha256:new", nil, 0, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Shutdown during up: the check still has to run.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			d := &fakeDocker{steps: happySteps()}
			d.steps["up"] = do(func(context.Context, []string) error {
				cancel()
				return nil
			})
			inspects := 0
			pulled := d.steps["inspect"]
			d.steps["inspect"] = func(ctx context.Context, args []string) (docker.Output, error) {
				if args[len(args)-1] == "reg.local/app:latest" {
					return pulled(ctx, args)
				}
				inspects++
				if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil || args[len(args)-1] != tc.imageID {
					t.Errorf("inspect %v, deadline %v, context %v", args, ok, ctx.Err())
				}
				return tc.started(ctx, args)
			}
			f := newFinder()
			f.after = func(p string) inventory.Target {
				tg := targetAfter(p)
				tg.ImageID, tg.Digest, tg.Version = tc.imageID, "", ""
				return tg
			}
			r := New(ctx, Options{Docker: d, Inventory: f, Log: slog.New(slog.DiscardHandler)})
			got := run(t, r, Request{Project: "p", Service: "app", ExpectVersion: tc.expect})
			want, after := Done, Snapshot{ImageID: tc.imageID, Version: tc.wantVersion}
			if tc.wantError != "" {
				want, after = Failed, Snapshot{}
			}
			if got.State != want || got.Error != tc.wantError || got.After != after || inspects != tc.wantInspects {
				t.Fatalf("got %+v after %d inspects, want %s %q %+v", got, inspects, want, tc.wantError, after)
			}
		})
	}
}

func TestBusy(t *testing.T) {
	started, release, bUp := make(chan struct{}), make(chan struct{}), make(chan struct{})
	d := &fakeDocker{steps: happySteps()}
	d.steps["pull"] = do(func(_ context.Context, args []string) error {
		if slices.Contains(args, "a") {
			close(started)
			<-release
		}
		return nil
	})
	d.steps["up"] = do(func(_ context.Context, args []string) error {
		if slices.Contains(args, "b") {
			close(bUp)
		}
		return nil
	})
	r := newRunner(t, d, newFinder(), nil)
	a, err := r.Start(context.Background(), Request{Project: "a", Service: "app"})
	if err != nil {
		t.Fatal(err)
	}
	waittest.Done(t, "pull of a", started)
	if _, err := r.Start(context.Background(), Request{Project: "a", Service: "app"}); !errors.Is(err, ErrBusy) {
		t.Fatalf("second start: %v", err)
	}
	b, err := r.Start(context.Background(), Request{Project: "b", Service: "app"})
	if err != nil {
		t.Fatal(err)
	}
	waittest.Done(t, "up of b", bUp)
	close(release)
	r.Wait()
	for _, id := range []string{a.ID, b.ID} {
		if got, _ := r.Get(id); got.State != Done {
			t.Fatalf("%s: %+v", got.Project, got)
		}
	}
}

// blockedPull makes the one expected pull wait for release; started closes when it began.
func blockedPull(d *fakeDocker, started, release chan struct{}) {
	d.steps["pull"] = do(func(_ context.Context, _ []string) error {
		close(started)
		<-release
		return nil
	})
}

func TestRequestIDWhileRunning(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	d := &fakeDocker{steps: happySteps()}
	blockedPull(d, started, release)
	r := newRunner(t, d, newFinder(), nil)
	req := Request{Project: "p", Service: "app", RequestID: "req-1"}
	first, err := r.Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if first.RequestID != "req-1" || first.Replayed {
		t.Fatalf("first = %+v", first)
	}
	waittest.Done(t, "pull", started)
	again, err := r.Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != first.ID || !again.Replayed || again.State != Pulling {
		t.Fatalf("again = %+v", again)
	}
	close(release)
	r.Wait()
	if n := len(d.called("pull")); n != 1 {
		t.Fatalf("pull calls = %d", n)
	}
	if got, _ := r.Get(first.ID); got.Replayed {
		t.Fatal("stored run marked replayed")
	}
}

func TestRequestIDAfterEnd(t *testing.T) {
	d := &fakeDocker{steps: happySteps()}
	f := newFinder()
	r := newRunner(t, d, f, nil)
	req := Request{Project: "p", Service: "app", RequestID: "req-1"}
	first := run(t, r, req)
	again, err := r.Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	r.Wait()
	if again.ID != first.ID || again.State != Done || !again.Replayed {
		t.Fatalf("again = %+v", again)
	}
	if n := len(d.called("config")); n != 1 {
		t.Fatalf("config calls = %d", n)
	}
	f.mu.Lock()
	finds := f.seen["p"]
	f.mu.Unlock()
	if finds != 2 { // the run's before and after, none for the repeat
		t.Fatalf("finds = %d", finds)
	}
	if n := len(r.ring); n != 1 {
		t.Fatalf("ring holds %d", n)
	}
}

func TestRequestIDOtherTarget(t *testing.T) {
	r := newRunner(t, &fakeDocker{steps: happySteps()}, newFinder(), nil)
	run(t, r, Request{Project: "p", Service: "app", RequestID: "req-1"})
	for _, req := range []Request{
		{Project: "q", Service: "app", RequestID: "req-1"},
		{Project: "p", Service: "web", RequestID: "req-1"},
	} {
		if _, err := r.Start(context.Background(), req); !errors.Is(err, ErrRequestReused) {
			t.Fatalf("%+v: %v", req, err)
		}
	}
	if n := len(r.ring); n != 1 {
		t.Fatalf("ring holds %d", n)
	}
}

func TestNoRequestIDStaysBusy(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	d := &fakeDocker{steps: happySteps()}
	blockedPull(d, started, release)
	r := newRunner(t, d, newFinder(), nil)
	if _, err := r.Start(context.Background(), Request{Project: "p", Service: "app"}); err != nil {
		t.Fatal(err)
	}
	waittest.Done(t, "pull", started)
	if _, err := r.Start(context.Background(), Request{Project: "p", Service: "app"}); !errors.Is(err, ErrBusy) {
		t.Fatalf("second start: %v", err)
	}
	close(release)
	r.Wait()
}

// Compose recreating the container leaves the service briefly not running, or gone: a second request still gets busy.
func TestBusyWhileRecreating(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	d := &fakeDocker{steps: happySteps()}
	d.steps["up"] = do(func(context.Context, []string) error {
		close(started)
		<-release
		return nil
	})
	f := newFinder()
	f.after = func(p string) inventory.Target {
		tg := targetAfter(p)
		tg.Deployable, tg.Reason = false, inventory.ReasonNotRunning
		return tg
	}
	r := newRunner(t, d, f, nil)
	if _, err := r.Start(context.Background(), Request{Project: "p", Service: "app"}); err != nil {
		t.Fatal(err)
	}
	waittest.Done(t, "up", started)
	for _, service := range []string{"app", "gone"} {
		_, err := r.Start(context.Background(), Request{Project: "p", Service: service, RequestID: "req-" + service})
		if !errors.Is(err, ErrBusy) {
			t.Errorf("%s during the recreate: %v, want busy", service, err)
		}
	}
	if _, err := r.Start(context.Background(), Request{Project: "q", Service: "gone"}); !errors.Is(err, ErrUnknown) {
		t.Errorf("another project: %v, want unknown", err)
	}
	close(release)
	r.Wait()
}

// Without the image before the pull there is no way back from a rejected one: the pull does not start.
func TestImageBeforePullUnread(t *testing.T) {
	for _, tc := range []struct {
		expect, want string
		state        State
		pulls        int
	}{
		{"1.4.0", "image before pull: exit status 1: daemon hiccup", Failed, 0},
		{"", "", Done, 1},
	} {
		t.Run("expect "+tc.expect, func(t *testing.T) {
			d := &fakeDocker{steps: happySteps()}
			d.steps["id"] = reply("", &docker.ExitError{Code: 1, Stderr: "daemon hiccup"})
			got := run(t, newRunner(t, d, newFinder(), nil), Request{Project: "p", Service: "app", ExpectVersion: tc.expect})
			if got.State != tc.state || got.Error != tc.want || len(d.called("pull")) != tc.pulls {
				t.Fatalf("got %+v, pulls %v", got, d.called("pull"))
			}
		})
	}
}

// A hung docker call without a timeout would lock its project until the agent restarts.
func TestImageInspectsHaveDeadline(t *testing.T) {
	d := &fakeDocker{steps: happySteps()}
	for _, k := range []string{"id", "inspect"} {
		s := d.steps[k]
		d.steps[k] = func(ctx context.Context, args []string) (docker.Output, error) {
			if _, ok := ctx.Deadline(); !ok {
				t.Errorf("%v runs without a timeout", args)
			}
			return s(ctx, args)
		}
	}
	r := New(t.Context(), Options{Docker: d, Inventory: newFinder(), HelperImage: "ghcr.io/x/agent@sha256:aa",
		Log: slog.New(slog.DiscardHandler)})
	got := run(t, r, Request{Project: "p", Service: "app", ExpectVersion: "1.2.3"})
	if got.State != Done || len(d.called("id")) != 2 || len(d.called("inspect")) != 1 {
		t.Fatalf("got %+v, calls %v", got, d.calls)
	}
}

// gateFinder holds every Find until release closes, after announcing itself on arrived.
type gateFinder struct {
	arrived chan struct{}
	release chan struct{}
}

func (g gateFinder) Find(_ context.Context, p, _ string) (inventory.Target, bool, error) {
	g.arrived <- struct{}{}
	<-g.release
	return target(p), true, nil
}

func TestRequestIDConcurrent(t *testing.T) {
	g := gateFinder{arrived: make(chan struct{}, 2), release: make(chan struct{})}
	d := &fakeDocker{steps: happySteps()}
	r := newRunner(t, d, g, nil)
	req := Request{Project: "p", Service: "app", RequestID: "req-1"}
	type result struct {
		d   Deploy
		err error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			dep, err := r.Start(context.Background(), req)
			results <- result{dep, err}
		}()
	}
	// Both past the first check, both inside Find: only the second check under the registering lock can join them.
	waittest.Recv(t, "first Find", g.arrived)
	waittest.Recv(t, "second Find", g.arrived)
	close(g.release)
	a := waittest.Recv(t, "first start", results)
	b := waittest.Recv(t, "second start", results)
	// The run's own after-Find passes the gate too: release stays closed.
	r.Wait()
	if a.err != nil || b.err != nil {
		t.Fatalf("errors = %v, %v", a.err, b.err)
	}
	if a.d.ID != b.d.ID || a.d.Replayed == b.d.Replayed {
		t.Fatalf("starts = %+v, %+v", a.d, b.d)
	}
	if n := len(r.ring); n != 1 {
		t.Fatalf("ring holds %d", n)
	}
	if n := len(d.called("pull")); n != 1 {
		t.Fatalf("pull calls = %d", n)
	}
}

func TestStartRejects(t *testing.T) {
	r := newRunner(t, &fakeDocker{}, newFinder(), nil)
	if _, err := r.Start(context.Background(), Request{Project: "p", Service: "nope"}); !errors.Is(err, ErrUnknown) {
		t.Fatalf("unknown: %v", err)
	}

	f := newFinder()
	f.before = func(p string) inventory.Target {
		t := target(p)
		t.Deployable, t.Reason = false, inventory.ReasonNoLabel
		return t
	}
	_, err := newRunner(t, &fakeDocker{}, f, nil).Start(context.Background(), Request{Project: "p", Service: "app"})
	nd, ok := errors.AsType[*NotDeployableError](err)
	if !ok || nd.Reason != inventory.ReasonNoLabel || !strings.Contains(err.Error(), "no_label") {
		t.Fatalf("not deployable: %v", err)
	}

	boom := errors.New("boom")
	_, err = newRunner(t, &fakeDocker{}, &fakeFinder{err: boom}, nil).Start(context.Background(), Request{Project: "p", Service: "app"})
	if !errors.Is(err, boom) {
		t.Fatalf("find error: %v", err)
	}
}

// chanHandler hands every audit record to the test: a finished run is one record.
type chanHandler struct{ ch chan slog.Record }

func (h chanHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h chanHandler) Handle(_ context.Context, r slog.Record) error {
	h.ch <- r
	return nil
}
func (h chanHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h chanHandler) WithGroup(string) slog.Handler      { return h }

func TestRing(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	d := &fakeDocker{steps: happySteps()}
	d.steps["pull"] = do(func(_ context.Context, args []string) error {
		if slices.Contains(args, "p0") {
			close(started)
			<-release
		}
		return nil
	})
	audit := make(chan slog.Record, 1)
	r := New(t.Context(), Options{Docker: d, Inventory: newFinder(), Log: slog.New(chanHandler{audit})})

	first, err := r.Start(context.Background(), Request{Project: "p0", Service: "app"})
	if err != nil {
		t.Fatal(err)
	}
	waittest.Done(t, "pull of p0", started)
	var ids []string
	for i := 1; i <= 60; i++ {
		d, err := r.Start(context.Background(), Request{Project: fmt.Sprint("p", i), Service: "app"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, d.ID)
		waittest.Recv(t, "audit record", audit)
	}
	r.mu.Lock()
	n := len(r.ring)
	r.mu.Unlock()
	if n != ringSize {
		t.Fatalf("ring holds %d", n)
	}
	if got, ok := r.Get(first.ID); !ok || got.State != Pulling {
		t.Fatalf("running entry dropped: %+v %v", got, ok)
	}
	if _, ok := r.Get(ids[10]); ok {
		t.Fatal("old entry kept")
	}
	if _, ok := r.Get(ids[11]); !ok {
		t.Fatal("entry 12 dropped")
	}
	close(release)
	waittest.Recv(t, "audit record of p0", audit)
	r.Wait()
}

func TestLastNewest(t *testing.T) {
	r := newRunner(t, &fakeDocker{steps: happySteps()}, &fakeFinder{before: target}, nil)
	run(t, r, Request{Project: "p", Service: "app"})
	second := run(t, r, Request{Project: "p", Service: "app"})
	if got, ok := r.Last("p", "app"); !ok || got.ID != second.ID {
		t.Fatalf("last = %+v", got)
	}
	if _, ok := r.Last("p", "other"); ok {
		t.Fatal("last for unknown service")
	}
	if _, ok := r.Get("nope"); ok {
		t.Fatal("get unknown id")
	}
}

func TestLogTail(t *testing.T) {
	var big strings.Builder
	for i := range 2000 {
		fmt.Fprintf(&big, "line %d\n", i)
	}
	d := &fakeDocker{steps: happySteps()}
	d.steps["pull"] = reply(big.String(), nil)
	d.steps["up"] = reply("", &docker.ExitError{Code: 1, Stderr: "the end"})
	got := run(t, newRunner(t, d, newFinder(), nil), Request{Project: "p", Service: "app"})
	if len(got.Log) > logTail || !strings.HasPrefix(got.Log, "line ") || !strings.HasSuffix(got.Log, "line 1999\nthe end") {
		t.Fatalf("log: %d bytes, head %q", len(got.Log), got.Log[:20])
	}
}

func TestTailCuts(t *testing.T) {
	var tl tail
	tl.write(strings.Repeat("x", logTail+10))
	if s := tl.String(); len(s) != logTail {
		t.Fatalf("no newline: %d bytes", len(s))
	}
	tl = tail{}
	tl.write(strings.Repeat("x", 9) + "\n" + strings.Repeat("y", logTail))
	if s := tl.String(); s != strings.Repeat("y", logTail) {
		t.Fatalf("line start: %d bytes", len(s))
	}
}

func TestCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan struct{})
	d := &fakeDocker{steps: happySteps()}
	d.steps["pull"] = do(func(ctx context.Context, _ []string) error {
		close(started)
		<-ctx.Done()
		return errors.New("signal: killed")
	})
	r := New(ctx, Options{Docker: d, Inventory: newFinder(), Log: slog.New(slog.DiscardHandler)})
	dep, err := r.Start(context.Background(), Request{Project: "p", Service: "app"})
	if err != nil {
		t.Fatal(err)
	}
	waittest.Done(t, "pull", started)
	cancel()
	r.Wait()
	got, _ := r.Get(dep.ID)
	if got.State != Failed || got.Error != "pull: context canceled" || len(d.called("up")) != 0 {
		t.Fatalf("got %+v", got)
	}
}

// A runner cancelled after the pull, before up: up never starts.
func TestCancelBeforeUp(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	d := &fakeDocker{steps: happySteps()}
	inspect := d.steps["inspect"]
	d.steps["inspect"] = func(ctx context.Context, args []string) (docker.Output, error) {
		cancel()
		return inspect(ctx, args)
	}
	r := New(ctx, Options{Docker: d, Inventory: newFinder(), Log: slog.New(slog.DiscardHandler)})
	got := run(t, r, Request{Project: "p", Service: "app"})
	if got.State != Failed || got.Error != "up: context canceled" || len(d.called("up")) != 0 {
		t.Fatalf("got %+v, up %v", got, d.called("up"))
	}
}

// Shutdown while up runs: up is not killed and its helper not removed; the run ends with up's own result.
func TestCancelDuringUp(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		state     State
		wantError string
	}{
		{"up succeeds", nil, Done, ""},
		{"up fails", &docker.ExitError{Code: 1, Stderr: "container p-app-1 is unhealthy"}, Failed,
			"up: exit status 1: container p-app-1 is unhealthy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			started, release := make(chan struct{}), make(chan struct{})
			upLive := make(chan bool, 1)
			d := &fakeDocker{steps: happySteps()}
			d.steps["up"] = func(ctx context.Context, _ []string) (docker.Output, error) {
				close(started)
				<-release
				upLive <- ctx.Err() == nil
				return reply("up out", tc.err)(ctx, nil)
			}
			d.steps["rm"] = reply("", nil)
			r := New(ctx, Options{Docker: d, Inventory: newFinder(), Log: slog.New(slog.DiscardHandler)})
			dep, err := r.Start(context.Background(), Request{Project: "p", Service: "app"})
			if err != nil {
				t.Fatal(err)
			}
			waittest.Done(t, "up", started)
			cancel()
			close(release)
			r.Wait()
			if !waittest.Recv(t, "up's context", upLive) {
				t.Fatal("up's context ended with the runner's")
			}
			got, _ := r.Get(dep.ID)
			if got.State != tc.state || got.Error != tc.wantError || len(d.called("rm")) != 0 {
				t.Fatalf("got %+v, rm %v", got, d.called("rm"))
			}
		})
	}
}

func TestCancelRemovesHelper(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan struct{})
	rmLive := make(chan bool, 1)
	d := &fakeDocker{steps: happySteps()}
	d.steps["pull"] = do(func(ctx context.Context, _ []string) error {
		close(started)
		<-ctx.Done()
		return errors.New("signal: killed")
	})
	d.steps["rm"] = do(func(ctx context.Context, _ []string) error {
		rmLive <- ctx.Err() == nil
		return nil
	})
	r := New(ctx, Options{Docker: d, Inventory: newFinder(), Log: slog.New(slog.DiscardHandler)})
	dep, err := r.Start(context.Background(), Request{Project: "p", Service: "app"})
	if err != nil {
		t.Fatal(err)
	}
	waittest.Done(t, "pull", started)
	cancel()
	r.Wait()
	name := "ship-deploy-" + dep.ID + "-pull"
	if rm := d.called("rm"); !reflect.DeepEqual(rm, [][]string{{"rm", "-f", name}}) {
		t.Fatalf("rm calls = %v", rm)
	}
	if !waittest.Recv(t, "rm", rmLive) {
		t.Fatal("rm ran with an ended context")
	}
	pull := d.called("pull")
	if len(pull) != 1 || !slices.Equal(pull[0][:4], []string{"run", "--rm", "--name", name}) {
		t.Fatalf("pull = %v", pull)
	}
}

func TestNoRemoveOnSuccess(t *testing.T) {
	d := &fakeDocker{steps: happySteps()}
	got := run(t, newRunner(t, d, newFinder(), nil), Request{Project: "p", Service: "app"})
	if got.State != Done || len(d.called("rm")) != 0 {
		t.Fatalf("got %+v, rm %v", got, d.called("rm"))
	}
	if up := d.called("up"); len(up) != 1 || up[0][3] != "ship-deploy-"+got.ID+"-up" {
		t.Fatalf("up = %v", up)
	}
}

func TestHelperArgs(t *testing.T) {
	tg := inventory.Target{
		Project: "web", WorkingDir: "/srv/stacks/web",
		ConfigFiles: []string{"/srv/stacks/web/compose.yaml", "/srv/stacks/web/prod.yaml"},
		EnvFiles:    []string{"/srv/stacks/web/.env"},
	}
	got := helperArgs(Options{Socket: "/run/docker.sock", HelperImage: "sha256:agent"}, tg, "ship-deploy-x-pull", "pull", "app")
	want := []string{
		"run", "--rm", "--name", "ship-deploy-x-pull",
		"--label", "ship.deploy.project=web", "--label", "ship.deploy.step=pull",
		"--user", "0:0", "--cap-drop", "ALL", "--cap-add", "DAC_READ_SEARCH",
		"--read-only", "--security-opt", "no-new-privileges", "--network", "none",
		"--no-healthcheck", "--log-driver", "none",
		"--tmpfs", "/tmp", "-e", "HOME=/tmp", "-e", "DOCKER_CONFIG=/tmp/.docker",
		"-v", "/run/docker.sock:/var/run/docker.sock",
		"-v", "/srv/stacks/web:/srv/stacks/web:ro",
		"--workdir", "/srv/stacks/web",
		"--entrypoint", "/usr/local/bin/docker",
		"--pull", "missing",
		"sha256:agent",
		"compose", "-p", "web", "--project-directory", "/srv/stacks/web",
		"-f", "/srv/stacks/web/compose.yaml", "-f", "/srv/stacks/web/prod.yaml",
		"--env-file", "/srv/stacks/web/.env",
		"pull", "app",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("args =\n%q\nwant\n%q", got, want)
	}
}

func TestHelperArgsDockerLogin(t *testing.T) {
	tg := inventory.Target{Project: "web", WorkingDir: "/srv/stacks/web"}
	mount := "type=bind,source=/root/.docker/config.json,target=/tmp/.docker/config.json,readonly"
	for _, tc := range []struct {
		name, login string
		compose     []string
		want        bool
	}{
		{"pull", "/root/.docker/config.json", []string{"pull", "app"}, true},
		{"config", "/root/.docker/config.json", []string{"config", "--format", "json", "app"}, false},
		{"up", "/root/.docker/config.json", []string{"up", "-d", "app"}, true},
		{"pull without a login", "", []string{"pull", "app"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := Options{Socket: "/run/docker.sock", HelperImage: "sha256:agent", DockerLogin: tc.login}
			got := helperArgs(o, tg, "x", tc.compose...)
			i := slices.Index(got, "--mount")
			if (i >= 0) != tc.want {
				t.Fatalf("mount present = %v, want %v: %q", i >= 0, tc.want, got)
			}
			if slices.Contains(got, "DOCKER_HOST=unix:///var/run/docker.sock") != tc.want {
				t.Fatalf("DOCKER_HOST present = %v, want %v: %q", !tc.want, tc.want, got)
			}
			// Behind the image name it would be an argument of compose.
			if tc.want && (got[i+1] != mount || i > slices.Index(got, "sha256:agent")) {
				t.Fatalf("args = %q", got)
			}
		})
	}
}

func TestDefaultsAndUpArgs(t *testing.T) {
	d := &fakeDocker{steps: happySteps()}
	r := New(t.Context(), Options{Docker: d, Inventory: newFinder(), WaitTimeout: 90 * time.Second})
	if r.o.Socket != "/var/run/docker.sock" || r.o.PullTimeout != 10*time.Minute || r.o.Log != slog.Default() {
		t.Fatalf("defaults = %+v", r.o)
	}
	r.o.Log = slog.New(slog.DiscardHandler)
	run(t, r, Request{Project: "p", Service: "app"})
	up := d.called("up")
	if len(up) != 1 || !slices.Equal(up[0][len(up[0])-7:], []string{"up", "-d", "--no-deps", "--wait", "--wait-timeout", "90", "app"}) {
		t.Fatalf("up = %v", up)
	}
	if r2 := New(t.Context(), Options{}); r2.o.WaitTimeout != 2*time.Minute {
		t.Fatalf("wait default = %v", r2.o.WaitTimeout)
	}
}

func TestNoAgentEnvLeaks(t *testing.T) {
	t.Setenv("BACKEND_ADDR", "leak-value")
	t.Setenv("PATH", "/usr/bin")
	t.Setenv("HOME", "/home/agent")
	d := &fakeDocker{steps: happySteps()}
	d.steps["inspect"] = version("1.3.0")
	d.steps["tag"] = reply("", nil)
	run(t, newRunner(t, d, newFinder(), nil), Request{Project: "p", Service: "app", ExpectVersion: "2"})
	run(t, newRunner(t, d, newFinder(), nil), Request{Project: "p", Service: "app"})
	kinds := map[string]bool{}
	for _, c := range d.calls {
		kinds[kind(c.args)] = true
		if !reflect.DeepEqual(c.env, []string{"PATH=/usr/bin", "HOME=/home/agent"}) {
			t.Fatalf("env of %v = %v", c.args, c.env)
		}
		for _, a := range c.args {
			if strings.Contains(a, "BACKEND_ADDR") || strings.Contains(a, "leak-value") {
				t.Fatalf("args carry the agent env: %v", c.args)
			}
		}
	}
	if len(kinds) != 7 {
		t.Fatalf("kinds covered = %v", kinds)
	}
}
