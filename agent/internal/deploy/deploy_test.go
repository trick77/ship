package deploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/trick77/ship/agent/internal/docker"
	"github.com/trick77/ship/agent/internal/inventory"
)

const imageJSON = `[{"Id":"sha256:new","Config":{"Labels":{"org.opencontainers.image.version":%q}}}]`

type call struct {
	env, args []string
}

// step answers one kind of docker call: "pull", "up", "inspect", "tag".
type step func(ctx context.Context, args []string) ([]byte, error)

type fakeDocker struct {
	mu    sync.Mutex
	calls []call
	steps map[string]step
}

func kind(args []string) string {
	switch args[0] {
	case "run":
		if slices.Contains(args, "up") {
			return "up"
		}
		return "pull"
	case "image":
		return "inspect"
	}
	return args[0]
}

func (f *fakeDocker) Run(ctx context.Context, env []string, args ...string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, call{env: env, args: args})
	s := f.steps[kind(args)]
	f.mu.Unlock()
	if s == nil {
		return nil, errors.New("unexpected call: " + strings.Join(args, " "))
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

func reply(out string, err error) step {
	return func(context.Context, []string) ([]byte, error) { return []byte(out), err }
}

func version(v string) step { return reply(fmt.Sprintf(imageJSON, v), nil) }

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
	return map[string]step{"pull": reply("pulled\n", nil), "inspect": version("1.2.3"), "up": reply("started\n", nil)}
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

// recv fails the test after 30 s: a hang guard, not a timing assertion.
func recv[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting")
		panic("unreachable")
	}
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
		return func(ctx context.Context, args []string) ([]byte, error) {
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

	d, err := r.Start(context.Background(), Request{Project: "p", Service: "app", ExpectVersion: "1.2.3", By: "alice"})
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
	if got.EndedAt == nil || got.Error != "" || got.Log != "pulled\nstarted\n" {
		t.Fatalf("done = %+v", got)
	}
	line := logBuf.String()
	for _, want := range []string{"msg=deploy", "id=" + d.ID, "by=alice", "project=p", "service=app",
		"image=reg.local/app:latest", "before=sha256:old", "after=sha256:new", "version=1.2.3", "state=done"} {
		if !strings.Contains(line, want) {
			t.Errorf("audit line %q lacks %q", line, want)
		}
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
	f := newFinder()
	f.before = func(p string) inventory.Target {
		t := target(p)
		t.Image = "reg.local/app@sha256:abc"
		return t
	}
	got := run(t, newRunner(t, d, f, nil), Request{Project: "p", Service: "app", ExpectVersion: "1.4.0"})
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

func TestUpFails(t *testing.T) {
	d := &fakeDocker{steps: happySteps()}
	d.steps["up"] = reply("up out", &docker.ExitError{Code: 1, Stderr: "container p-app-1 is unhealthy"})
	got := run(t, newRunner(t, d, newFinder(), nil), Request{Project: "p", Service: "app"})
	if got.State != Failed || got.Error != "up: exit status 1: container p-app-1 is unhealthy" {
		t.Fatalf("got %+v", got)
	}
	if got.Log != "pulled\ncontainer p-app-1 is unhealthy\nup out" {
		t.Fatalf("log = %q", got.Log)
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

func TestBusy(t *testing.T) {
	started, release, bUp := make(chan struct{}), make(chan struct{}), make(chan struct{})
	d := &fakeDocker{steps: happySteps()}
	d.steps["pull"] = func(_ context.Context, args []string) ([]byte, error) {
		if slices.Contains(args, "a") {
			close(started)
			<-release
		}
		return nil, nil
	}
	d.steps["up"] = func(_ context.Context, args []string) ([]byte, error) {
		if slices.Contains(args, "b") {
			close(bUp)
		}
		return nil, nil
	}
	r := newRunner(t, d, newFinder(), nil)
	a, err := r.Start(context.Background(), Request{Project: "a", Service: "app"})
	if err != nil {
		t.Fatal(err)
	}
	recv(t, started)
	if _, err := r.Start(context.Background(), Request{Project: "a", Service: "app"}); !errors.Is(err, ErrBusy) {
		t.Fatalf("second start: %v", err)
	}
	b, err := r.Start(context.Background(), Request{Project: "b", Service: "app"})
	if err != nil {
		t.Fatal(err)
	}
	recv(t, bUp)
	close(release)
	r.Wait()
	for _, id := range []string{a.ID, b.ID} {
		if got, _ := r.Get(id); got.State != Done {
			t.Fatalf("%s: %+v", got.Project, got)
		}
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
	d.steps["pull"] = func(_ context.Context, args []string) ([]byte, error) {
		if slices.Contains(args, "p0") {
			close(started)
			<-release
		}
		return nil, nil
	}
	audit := make(chan slog.Record, 1)
	r := New(t.Context(), Options{Docker: d, Inventory: newFinder(), Log: slog.New(chanHandler{audit})})

	first, err := r.Start(context.Background(), Request{Project: "p0", Service: "app"})
	if err != nil {
		t.Fatal(err)
	}
	recv(t, started)
	var ids []string
	for i := 1; i <= 60; i++ {
		d, err := r.Start(context.Background(), Request{Project: fmt.Sprint("p", i), Service: "app"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, d.ID)
		recv(t, audit)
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
	recv(t, audit)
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
	d.steps["pull"] = func(ctx context.Context, _ []string) ([]byte, error) {
		close(started)
		<-ctx.Done()
		return nil, errors.New("signal: killed")
	}
	r := New(ctx, Options{Docker: d, Inventory: newFinder(), Log: slog.New(slog.DiscardHandler)})
	dep, err := r.Start(context.Background(), Request{Project: "p", Service: "app"})
	if err != nil {
		t.Fatal(err)
	}
	recv(t, started)
	cancel()
	r.Wait()
	got, _ := r.Get(dep.ID)
	if got.State != Failed || got.Error != "pull: context canceled" || len(d.called("up")) != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestCancelRemovesHelper(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan struct{})
	rmLive := make(chan bool, 1)
	d := &fakeDocker{steps: happySteps()}
	d.steps["pull"] = func(ctx context.Context, _ []string) ([]byte, error) {
		close(started)
		<-ctx.Done()
		return nil, errors.New("signal: killed")
	}
	d.steps["rm"] = func(ctx context.Context, _ []string) ([]byte, error) {
		rmLive <- ctx.Err() == nil
		return nil, nil
	}
	r := New(ctx, Options{Docker: d, Inventory: newFinder(), Log: slog.New(slog.DiscardHandler)})
	dep, err := r.Start(context.Background(), Request{Project: "p", Service: "app"})
	if err != nil {
		t.Fatal(err)
	}
	recv(t, started)
	cancel()
	r.Wait()
	name := "ship-deploy-" + dep.ID + "-pull"
	if rm := d.called("rm"); !reflect.DeepEqual(rm, [][]string{{"rm", "-f", name}}) {
		t.Fatalf("rm calls = %v", rm)
	}
	if !recv(t, rmLive) {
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
		"--user", "0:0", "--cap-drop", "ALL", "--cap-add", "DAC_READ_SEARCH",
		"--read-only", "--security-opt", "no-new-privileges", "--network", "none",
		"--tmpfs", "/tmp", "-e", "HOME=/tmp", "-e", "DOCKER_CONFIG=/tmp/.docker",
		"-v", "/run/docker.sock:/var/run/docker.sock",
		"-v", "/srv/stacks/web:/srv/stacks/web:ro",
		"--workdir", "/srv/stacks/web",
		"--entrypoint", "/usr/local/bin/docker",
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
	if len(kinds) != 4 {
		t.Fatalf("kinds covered = %v", kinds)
	}
}
