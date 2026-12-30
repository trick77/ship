package inventory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/trick77/ship/agent/internal/docker"
)

type reply struct {
	out string
	err error
}

// fakeDocker answers by the call's first arg ("ps", "inspect", "image") and records every call.
type fakeDocker struct {
	replies map[string]reply
	calls   [][]string
	envs    [][]string
}

func (f *fakeDocker) Run(_ context.Context, env []string, args ...string) (docker.Output, error) {
	f.calls = append(f.calls, args)
	f.envs = append(f.envs, env)
	r, ok := f.replies[args[0]]
	if !ok {
		return docker.Output{}, errors.New("unexpected call: " + strings.Join(args, " "))
	}
	return docker.Output{Stdout: []byte(r.out)}, r.err
}

func (f *fakeDocker) called(first string) [][]string {
	var cs [][]string
	for _, c := range f.calls {
		if c[0] == first {
			cs = append(cs, c)
		}
	}
	return cs
}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func fixtureDocker(t *testing.T) *fakeDocker {
	t.Helper()
	return &fakeDocker{replies: map[string]reply{
		"ps":      {out: "b2c4\na1b3\nc3c3\nd4d4\n"},
		"inspect": {out: readFixture(t, "inspect.json")},
		"image":   {out: readFixture(t, "images.json")},
	}}
}

func TestListFixture(t *testing.T) {
	t.Setenv("PATH", "/usr/bin")
	t.Setenv("HOME", "/home/agent")
	t.Setenv("SECRET", "never")
	d := fixtureDocker(t)
	got, err := Reader{Docker: d, StacksDir: "/srv/stacks/"}.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Target{
		{
			Project: "data", Service: "db", Container: "data-db-1", Replicas: 1,
			Image:      "registry.local:5000/team/db:16",
			ImageID:    "sha256:2222222222222222222222222222222222222222222222222222222222222222",
			Digest:     "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			State:      "running",
			StartedAt:  time.Date(2026, 12, 2, 10, 0, 3, 0, time.UTC),
			Deployable: true, WorkingDir: "/srv/stacks/data",
			ConfigFiles: []string{"/srv/stacks/data/compose.yaml", "/srv/stacks/data/compose.override.yaml"},
			ConfigHash:  "77aa",
		},
		{
			Project: "shop", Service: "web", Container: "shop-web-1", Replicas: 2,
			Image:      "ghcr.io/o/shop:latest",
			ImageID:    "sha256:1111111111111111111111111111111111111111111111111111111111111111",
			Digest:     "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Version:    "1.4.2",
			Revision:   "0123456789abcdef0123456789abcdef01234567",
			State:      "running",
			Health:     "healthy",
			StartedAt:  time.Date(2026, 12, 1, 9, 0, 1, 500000000, time.UTC),
			Deployable: true, WorkingDir: "/srv/stacks/shop",
			ConfigFiles: []string{"/srv/stacks/shop/compose.yaml"},
			EnvFiles:    []string{"/srv/stacks/shop/.env"},
			ConfigHash:  "9f2c",
		},
	}
	if !reflect.DeepEqual(got, want) {
		gj, _ := json.MarshalIndent(got, "", " ")
		t.Fatalf("got %s\n%+v\nwant %+v", gj, got, want)
	}
	if c := d.called("image"); len(c) != 1 || !slices.Equal(c[0][2:], []string{want[1].ImageID, want[0].ImageID}) {
		t.Errorf("image inspect calls = %v, want one for both images", c)
	}
	for _, env := range d.envs {
		if !slices.Equal(env, []string{"PATH=/usr/bin", "HOME=/home/agent"}) {
			t.Errorf("env = %v", env)
		}
	}
	wantPs := []string{"ps", "-a", "-q", "--no-trunc", "--filter", "label=com.docker.compose.project"}
	if !slices.Equal(d.calls[0], wantPs) {
		t.Errorf("ps call = %v", d.calls[0])
	}
	if !slices.Equal(d.calls[1], []string{"inspect", "b2c4", "a1b3", "c3c3", "d4d4"}) {
		t.Errorf("inspect call = %v", d.calls[1])
	}
}

// ctr is one container of a test case; zero fields get deployable defaults, deploy "-" drops the label.
type ctr struct {
	project, service, number, name, status, hostname, oneoff, deploy string
	workingDir, configFiles, envFiles                                string
	noService                                                        bool
}

func (c ctr) json() map[string]any {
	def := func(v, d string) string {
		if v == "" {
			return d
		}
		return v
	}
	labels := map[string]string{
		labelProject:     def(c.project, "app"),
		labelNumber:      c.number,
		labelOneoff:      def(c.oneoff, "False"),
		labelWorkingDir:  def(c.workingDir, "/srv/stacks/app"),
		labelConfigFiles: def(c.configFiles, "/srv/stacks/app/compose.yaml"),
		DeployLabel:      def(c.deploy, "true"),
	}
	if c.number == "" {
		delete(labels, labelNumber)
	}
	if c.deploy == "-" {
		delete(labels, DeployLabel)
	}
	if c.envFiles != "" {
		labels[labelEnvFiles] = c.envFiles
	}
	if !c.noService {
		labels[labelService] = def(c.service, "web")
	}
	return map[string]any{
		"Id":    "id-" + c.name,
		"Name":  "/" + def(c.name, "app-web-1"),
		"Image": "sha256:img",
		"Config": map[string]any{
			"Image": "ghcr.io/o/app:latest", "Hostname": def(c.hostname, "h-"+c.name), "Labels": labels,
		},
		"State": map[string]any{"Status": def(c.status, "running"), "StartedAt": "2026-12-01T09:00:00Z"},
	}
}

const plainImage = `[{"Id":"sha256:img","RepoDigests":[],"Config":{"Labels":{}}}]`

func listOf(t *testing.T, r Reader, cs ...ctr) ([]Target, *fakeDocker) {
	t.Helper()
	return listWith(t, r, reply{out: plainImage}, cs...)
}

// listWith lists cs with img as the answer to the image inspect.
func listWith(t *testing.T, r Reader, img reply, cs ...ctr) ([]Target, *fakeDocker) {
	t.Helper()
	var js []map[string]any
	var ids []string
	for _, c := range cs {
		js = append(js, c.json())
		ids = append(ids, "id-"+c.name)
	}
	b, err := json.Marshal(js)
	if err != nil {
		t.Fatal(err)
	}
	d := &fakeDocker{replies: map[string]reply{
		"ps":      {out: strings.Join(ids, "\n")},
		"inspect": {out: string(b)},
		"image":   img,
	}}
	r.Docker = d
	ts, err := r.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return ts, d
}

func TestReasons(t *testing.T) {
	cases := []struct {
		name   string
		reader Reader
		cs     []ctr
		want   string
	}{
		{"deployable", Reader{}, []ctr{{}}, ""},
		{"self wins over everything", Reader{Hostname: "me"},
			[]ctr{{name: "a", number: "1", status: "exited", deploy: "no"}, {name: "b", number: "2", hostname: "me"}},
			ReasonSelf},
		{"empty hostname disables self", Reader{Hostname: ""}, []ctr{{hostname: ""}}, ""},
		{"not running beats no label", Reader{}, []ctr{{status: "restarting", deploy: "no"}}, ReasonNotRunning},
		{"one replica down", Reader{},
			[]ctr{{name: "a", number: "1"}, {name: "b", number: "2", status: "exited"}}, ReasonNotRunning},
		{"no label beats outside", Reader{}, []ctr{{deploy: "yes", workingDir: "/opt/app"}}, ReasonNoLabel},
		{"label missing", Reader{}, []ctr{{deploy: "-"}}, ReasonNoLabel},
		{"outside", Reader{}, []ctr{{workingDir: "/opt/app"}}, ReasonOutside},
		{"prefix trap", Reader{}, []ctr{{workingDir: "/srv/stacks2/app", configFiles: "/srv/stacks2/app/compose.yaml"}},
			ReasonOutside},
		{"stacks dir itself", Reader{}, []ctr{{workingDir: "/srv/stacks", configFiles: "/srv/stacks/compose.yaml"}},
			ReasonOutside},
		{"relative working dir", Reader{}, []ctr{{workingDir: "app"}}, ReasonOutside},
		{"dotdot escapes", Reader{}, []ctr{{workingDir: "/srv/stacks/../etc"}}, ReasonOutside},
		{"empty stacks dir", Reader{StacksDir: "-"}, []ctr{{}}, ReasonOutside},
		{"root stacks dir", Reader{StacksDir: "/"}, []ctr{{}}, ""},
		{"no config files", Reader{}, []ctr{{configFiles: " , "}}, ReasonFiles},
		{"config file outside", Reader{}, []ctr{{configFiles: "/srv/stacks/app/compose.yaml,/srv/stacks/other/x.yaml"}},
			ReasonFiles},
		{"config file sibling prefix", Reader{}, []ctr{{configFiles: "/srv/stacks/app2/compose.yaml"}}, ReasonFiles},
		{"relative config file", Reader{}, []ctr{{configFiles: "compose.yaml"}}, ReasonFiles},
		{"env file outside", Reader{}, []ctr{{envFiles: "/srv/stacks/app/.env,/root/.env"}}, ReasonFiles},
		{"env files inside", Reader{}, []ctr{{envFiles: "/srv/stacks/app/.env, /srv/stacks/app/sub/../prod.env"}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.reader
			switch r.StacksDir {
			case "":
				r.StacksDir = "/srv/stacks"
			case "-":
				r.StacksDir = ""
			}
			ts, _ := listOf(t, r, tc.cs...)
			if len(ts) != 1 {
				t.Fatalf("targets = %+v", ts)
			}
			if ts[0].Reason != tc.want || ts[0].Deployable != (tc.want == "") {
				t.Errorf("reason = %q deployable = %v, want %q", ts[0].Reason, ts[0].Deployable, tc.want)
			}
		})
	}
}

func TestOnlyNotRunning(t *testing.T) {
	r := Reader{StacksDir: "/srv/stacks", Hostname: "me"}
	for _, tc := range []struct {
		name string
		c    ctr
		want bool
	}{
		{"stopped", ctr{status: "exited"}, true},
		{"running", ctr{}, false},
		{"no label", ctr{status: "exited", deploy: "-"}, false},
		{"outside", ctr{status: "exited", workingDir: "/opt/app"}, false},
		{"files", ctr{status: "exited", envFiles: "/root/.env"}, false},
		{"self", ctr{status: "exited", hostname: "me"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := listOf(t, r, tc.c)
			if len(ts) != 1 || ts[0].OnlyNotRunning != tc.want {
				t.Fatalf("targets = %+v, want %v", ts, tc.want)
			}
		})
	}
	ts, _ := listWith(t, r, reply{out: "[]"}, ctr{status: "exited"})
	if len(ts) != 1 || ts[0].Reason != ReasonNotRunning || ts[0].OnlyNotRunning {
		t.Fatalf("image unread: %+v", ts)
	}
}

func TestGrouping(t *testing.T) {
	ts, _ := listOf(t, Reader{StacksDir: "/srv/stacks"},
		ctr{name: "app-web-10", number: "10"},
		ctr{name: "app-web-2", number: "2"},
		ctr{name: "app-web-x", number: "", status: "running"},
		ctr{name: "app-web-run-1", oneoff: "TRUE"},
		ctr{name: "loose", noService: true},
	)
	if len(ts) != 1 {
		t.Fatalf("targets = %+v", ts)
	}
	if ts[0].Container != "app-web-x" || ts[0].Replicas != 3 {
		t.Errorf("container = %q replicas = %d, want app-web-x (missing number = 1) of 3", ts[0].Container, ts[0].Replicas)
	}
	if !ts[0].StartedAt.Equal(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("started = %v", ts[0].StartedAt)
	}
}

func TestOrder(t *testing.T) {
	ts, _ := listOf(t, Reader{StacksDir: "/srv/stacks"},
		ctr{name: "1", project: "b", service: "a"},
		ctr{name: "2", project: "a", service: "z"},
		ctr{name: "3", project: "b", service: "0"},
		ctr{name: "4", project: "a", service: "b"},
	)
	var got []string
	for _, tg := range ts {
		got = append(got, tg.Project+"/"+tg.Service)
	}
	if want := []string{"a/b", "a/z", "b/0", "b/a"}; !slices.Equal(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
}

func TestNoContainers(t *testing.T) {
	d := &fakeDocker{replies: map[string]reply{"ps": {out: "\n"}}}
	ts, err := Reader{Docker: d}.List(context.Background())
	if err != nil || ts == nil || len(ts) != 0 {
		t.Fatalf("ts = %v err = %v, want empty", ts, err)
	}
	if len(d.calls) != 1 {
		t.Errorf("calls = %v, want ps only", d.calls)
	}
}

func TestOnlyOneoffNoImageInspect(t *testing.T) {
	ts, d := listOf(t, Reader{}, ctr{oneoff: "true"})
	if len(ts) != 0 || len(d.called("image")) != 0 {
		t.Errorf("ts = %v calls = %v", ts, d.calls)
	}
}

func TestDockerErrors(t *testing.T) {
	boom := &docker.ExitError{Code: 1, Stderr: "Cannot connect to the Docker daemon"}
	cases := map[string]map[string]reply{
		"ps": {"ps": {err: boom}},
		// The real CLI prints an empty list when the daemon is gone.
		"inspect": {"ps": {out: "x"}, "inspect": {out: "[]", err: boom}},
		"inspect, daemon lost midway": {"ps": {out: "x\ny"}, "inspect": {out: "[]", err: &docker.ExitError{Code: 1,
			Stderr: "error: no such object: x\nCannot connect to the Docker daemon"}}},
		"inspect json": {"ps": {out: "x"}, "inspect": {out: "not json"}},
	}
	for name, replies := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Reader{Docker: &fakeDocker{replies: replies}}.List(context.Background())
			if err == nil || !strings.HasPrefix(err.Error(), "inventory: ") {
				t.Fatalf("err = %v", err)
			}
			if _, exit := errors.AsType[*docker.ExitError](err); name != "inspect json" && !exit {
				t.Errorf("err = %v does not wrap the docker error", err)
			}
			_, _, err = Reader{Docker: &fakeDocker{replies: replies}}.Find(context.Background(), "a", "b")
			if err == nil {
				t.Error("Find swallowed the error")
			}
		})
	}
}

func TestImageInspectFails(t *testing.T) {
	cases := map[string]reply{
		"error, nothing printed": {err: &docker.ExitError{Code: 1, Stderr: "No such image"}},
		"garbage":                {out: "{"},
	}
	for name, img := range cases {
		t.Run(name, func(t *testing.T) {
			d := fixtureDocker(t)
			d.replies["image"] = img
			var logBuf bytes.Buffer
			ts, err := Reader{Docker: d, StacksDir: "/srv/stacks", Log: slog.New(slog.NewTextHandler(&logBuf, nil))}.
				List(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			for _, tg := range ts {
				// Without the image's labels the deploy label's origin is unknown: fail closed.
				if tg.Digest != "" || tg.Version != "" || tg.Revision != "" || tg.ImageID == "" || tg.Reason != ReasonImageUnread {
					t.Errorf("target = %+v", tg)
				}
			}
			if l := logBuf.String(); !strings.Contains(l, "level=WARN") || !strings.Contains(l, "err=") {
				t.Errorf("log %q, want a warning with the cause", l)
			}
		})
	}
}

func TestDeployLabelOrigin(t *testing.T) {
	img := func(labels string) reply {
		return reply{out: `[{"Id":"sha256:img","RepoDigests":[],"Config":{"Labels":` + labels + `}}]`}
	}
	unread := reply{err: &docker.ExitError{Code: 1, Stderr: "No such image"}}
	cases := []struct {
		name string
		img  reply
		c    ctr
		want string
	}{
		{"only on the container", img(`{"org.opencontainers.image.version":"1"}`), ctr{}, ""},
		{"image labels null", img(`null`), ctr{}, ""},
		{"inherited from the image", img(`{"ship.deploy":"true"}`), ctr{}, ReasonNoLabel},
		{"image says otherwise", img(`{"ship.deploy":"false"}`), ctr{}, ""},
		{"image not inspected", unread, ctr{}, ReasonImageUnread},
		{"image not inspected, no label", unread, ctr{deploy: "-"}, ReasonNoLabel},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := listWith(t, Reader{StacksDir: "/srv/stacks", Log: slog.New(slog.DiscardHandler)}, tc.img, tc.c)
			if len(ts) != 1 || ts[0].Reason != tc.want || ts[0].Deployable != (tc.want == "") {
				t.Fatalf("targets = %+v, want reason %q", ts, tc.want)
			}
		})
	}
}

// A container removed between ps and inspect: docker exits 1 but still prints the others.
func TestContainerInspectPartial(t *testing.T) {
	d := fixtureDocker(t)
	var cs []map[string]any
	if err := json.Unmarshal([]byte(readFixture(t, "inspect.json")), &cs); err != nil {
		t.Fatal(err)
	}
	survivors, _ := json.Marshal(cs[1:]) // shop-web-2 is gone
	d.replies["inspect"] = reply{out: string(survivors), err: &docker.ExitError{Code: 1,
		Stderr: "WARNING: Error loading config file: permission denied\n\nError: No such object: b2c4"}}
	ts, err := Reader{Docker: d, StacksDir: "/srv/stacks"}.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, tg := range ts {
		got = append(got, tg.Container)
	}
	if want := []string{"data-db-1", "shop-web-1"}; !slices.Equal(got, want) {
		t.Fatalf("containers = %v, want %v", got, want)
	}
	if ts[1].Replicas != 1 || !ts[1].Deployable {
		t.Fatalf("shop = %+v", ts[1])
	}
}

func TestImageInspectPartial(t *testing.T) {
	d := fixtureDocker(t)
	var imgs []map[string]any
	if err := json.Unmarshal([]byte(readFixture(t, "images.json")), &imgs); err != nil {
		t.Fatal(err)
	}
	one, _ := json.Marshal(imgs[:1])
	d.replies["image"] = reply{out: string(one), err: &docker.ExitError{Code: 1, Stderr: "No such image"}}
	ts, err := Reader{Docker: d, StacksDir: "/srv/stacks"}.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ts[0].Digest != "" || ts[1].Version != "1.4.2" {
		t.Errorf("targets = %+v", ts)
	}
}

func TestDigest(t *testing.T) {
	ds := []string{
		"bogus-entry",
		"docker.io/o/x@sha256:first",
		"localhost:5000/o/app@sha256:port",
		"ghcr.io/o/app@sha256:ghcr",
	}
	cases := map[string]string{
		"ghcr.io/o/app:latest":               "sha256:ghcr",
		"localhost:5000/o/app:2":             "sha256:port",
		"ghcr.io/o/unrelated:1":              "sha256:first",
		"localhost:5000/o/app@sha256:pinned": "sha256:port",
	}
	for ref, want := range cases {
		if got := digest(ref, ds); got != want {
			t.Errorf("digest(%q) = %q, want %q", ref, got, want)
		}
	}
	// Docker Hub: RepoDigests writes the familiar form, compose may name the full one, or the other way round.
	hub := []string{"ghcr.io/o/app@sha256:ghcr", "nginx@sha256:nginx"}
	if got := digest("docker.io/library/nginx:1", hub); got != "sha256:nginx" {
		t.Errorf("digest(docker.io/library/nginx:1) = %q", got)
	}
	full := []string{"ghcr.io/o/app@sha256:ghcr", "docker.io/library/nginx@sha256:nginx"}
	if got := digest("nginx:1", full); got != "sha256:nginx" {
		t.Errorf("digest(nginx:1) against a full RepoDigest = %q", got)
	}
	if got := digest("x:1", nil); got != "" {
		t.Errorf("digest without RepoDigests = %q", got)
	}
}

func TestFind(t *testing.T) {
	ctx := context.Background()
	r := Reader{Docker: fixtureDocker(t), StacksDir: "/srv/stacks"}
	tg, ok, err := r.Find(ctx, "shop", "web")
	if err != nil || !ok || tg.Container != "shop-web-1" {
		t.Fatalf("Find(shop, web) = %+v %v %v", tg, ok, err)
	}
	for _, q := range [][2]string{{"sho", "web"}, {"shop", "we"}, {"shop", "web2"}, {"data", "web"}, {"shop", "migrate"}} {
		r.Docker = fixtureDocker(t)
		if tg, ok, err := r.Find(ctx, q[0], q[1]); ok || err != nil || tg.Project != "" {
			t.Errorf("Find(%q, %q) = %+v %v %v, want no match", q[0], q[1], tg, ok, err)
		}
	}
}

func TestTargetJSON(t *testing.T) {
	b, err := json.Marshal(Target{Project: "p", WorkingDir: "/srv/stacks/p", ConfigFiles: []string{"x"}, ConfigHash: "9f2c"})
	if err != nil {
		t.Fatal(err)
	}
	if s := string(b); strings.Contains(s, "/srv/stacks") || strings.Contains(s, "9f2c") || strings.Contains(s, "digest") || !strings.Contains(s, `"deployable":false`) {
		t.Errorf("json = %s", s)
	}
}
