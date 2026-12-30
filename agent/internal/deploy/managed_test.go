package deploy

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/trick77/ship/agent/internal/docker"
	"github.com/trick77/ship/agent/internal/inventory"
	"github.com/trick77/ship/agent/internal/stack"
)

const (
	appName  = "ghcr.io/owner/app"
	webName  = "ghcr.io/owner/app-web"
	revision = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	stackDir = "/srv/stacks/p"
	diskFile = stackDir + "/compose.yaml"
)

// releaseFile is the compose file release 1.2.3 carries. Its values are JSON, for resolveFile.
const releaseFile = `services:
  app:
    image: "ghcr.io/owner/app:latest"
    labels: {"ship.deploy": "true"}
  web:
    image: "ghcr.io/owner/app-web:latest"
  db:
    image: "postgres:17"
  debug:
    image: "busybox:1"
    profiles: ["debug"]
`

func digestOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func composeLabelOf(t *testing.T, file string) string {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write([]byte(file)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b.Bytes())
}

// resolveFile is `compose config` for file, whose entries must stand in compose's long form.
func resolveFile(file []byte, allProfiles bool) (string, []string) {
	var c struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal(bytes.ReplaceAll(file, []byte("${TAG}"), []byte("latest")), &c); err != nil {
		return "broken fixture: " + err.Error(), nil
	}
	if !allProfiles {
		maps.DeleteFunc(c.Services, func(_ string, s map[string]any) bool { return s["profiles"] != nil })
	}
	b, err := json.Marshal(map[string]any{"name": "p", "services": c.Services})
	if err != nil {
		return "broken fixture: " + err.Error(), nil
	}
	return strings.ReplaceAll(string(b), "$", "$$"), slices.Sorted(maps.Keys(c.Services))
}

// host is a docker host with one managed stack, p, at release 1.0.0, and a registry holding 1.2.3.
type host struct {
	t      *testing.T
	d      *fakeDocker
	disk   []byte
	images map[string]inventory.Image // what docker image inspect answers, by ref
	remote map[string]inventory.Image // what a pull brings, by ref; one of images can be pulled as well
	list   []inventory.Target
	after  inventory.Target
	finds  int
	logBuf bytes.Buffer
}

// image is an image with a digest in repo; labels are key, value, …
func image(id, repo string, labels ...string) inventory.Image {
	img := inventory.Image{ID: "sha256:" + id, RepoDigests: []string{repo + "@" + digestOf(repo)}}
	img.Config.Labels = map[string]string{}
	for kv := range slices.Chunk(labels, 2) {
		img.Config.Labels[kv[0]] = kv[1]
	}
	return img
}

// pulls are the refs the run pulled, own releases left out.
func (h *host) pulls() []string {
	var refs []string
	for _, args := range h.d.called("pull") {
		if ref := args[len(args)-1]; !strings.HasSuffix(ref, ":1.2.3") {
			refs = append(refs, ref)
		}
	}
	return refs
}

func (h *host) Find(context.Context, string, string) (inventory.Target, bool, error) {
	h.finds++
	if h.finds == 1 {
		return h.list[0], true, nil
	}
	return h.after, true, nil
}

func (h *host) List(context.Context) ([]inventory.Target, error) { return h.list, nil }

// publish puts version 1.2.3 of image name in the registry.
func (h *host) publish(name string, labels map[string]string) {
	img := inventory.Image{ID: "sha256:id-" + name, RepoDigests: []string{
		"mirror.local/x@" + digestOf("mirror"), name + "@" + digestOf(name)}}
	img.Config.Labels = map[string]string{
		versionLabel: "1.2.3", revisionLabel: revision, sourceLabel: "https://github.com/Owner/App", imageLabel: name,
		composeLabel: composeLabelOf(h.t, releaseFile),
	}
	maps.Copy(img.Config.Labels, labels)
	h.images[name+":1.2.3"] = img
	h.images[name+"@"+digestOf(name)] = img
	h.images[pinTo("1.2.3")(name)] = img
}

// relabel sets a label of both own images.
func (h *host) relabel(label, value string) {
	h.publish(appName, map[string]string{label: value})
	h.publish(webName, map[string]string{label: value})
}

// carries makes both images carry file.
func (h *host) carries(file string) { h.relabel(composeLabel, composeLabelOf(h.t, file)) }

func pinTo(version string) func(name string) string {
	return func(name string) string { return name + ":" + version + "@" + digestOf(name) }
}

func newHost(t *testing.T) *host {
	t.Helper()
	h := &host{t: t, images: map[string]inventory.Image{}, remote: map[string]inventory.Image{}}
	old := pinTo("1.0.0")
	h.disk = stack.Append(stack.Pin([]byte(releaseFile), map[string]string{
		appName + ":latest": old(appName), webName + ":latest": old(webName),
	}), "owner/app", "1.0.0")
	service := func(name, image, version string) inventory.Target {
		tg := target("p")
		tg.Service, tg.Image, tg.Version, tg.State, tg.ConfigHash = name, image, version, "running", "hash-"+name
		return tg
	}
	h.list = []inventory.Target{
		service("app", old(appName), "1.0.0"), service("web", old(webName), "1.0.0"), service("db", "postgres:17", "17"),
	}
	h.after = targetAfter("p")
	h.publish(appName, nil)
	h.publish(webName, nil)
	pg := image("pg", "postgres")
	h.images["postgres:17"], h.images["postgres:17@"+digestOf("postgres")] = pg, pg
	h.remote["postgres@"+digestOf("postgres")] = pg

	h.d = &fakeDocker{steps: map[string]step{
		"ps": reply("", nil), "up": reply("started\n", nil), "verify": reply("[{}]", nil),
		"paths": reply("", nil), "rm": reply("", nil),
		"pull": func(_ context.Context, args []string) (docker.Output, error) {
			ref := args[len(args)-1]
			if img, ok := h.remote[ref]; ok {
				h.images[ref] = img
			} else if _, ok := h.images[ref]; !ok {
				return docker.Output{}, &docker.ExitError{Code: 1, Stderr: "manifest unknown"}
			}
			return docker.Output{Stdout: []byte("pulled\n")}, nil
		},
		"read": func(ctx context.Context, args []string) (docker.Output, error) {
			return reads(string(h.disk))(ctx, args)
		},
		"config": func(ctx context.Context, args []string) (docker.Output, error) {
			file, _ := ctx.Value(stdinKey{}).([]byte)
			if file == nil {
				file = h.disk
			}
			config, services := resolveFile(file, slices.Contains(args, "--profile"))
			switch {
			case slices.Contains(args, "--services"):
				config = strings.Join(services, "\n")
			case slices.Contains(args, "--hash"):
				config = ""
				for _, s := range services {
					config += s + " hash-" + s + "\n"
				}
			}
			return docker.Output{Stdout: []byte(config)}, nil
		},
		"inspect": func(_ context.Context, args []string) (docker.Output, error) {
			img, ok := h.images[args[len(args)-1]]
			if !ok {
				return docker.Output{}, &docker.ExitError{Code: 1, Stderr: "No such image"}
			}
			b, err := json.Marshal([]inventory.Image{img})
			return docker.Output{Stdout: b}, err
		},
		"write": func(ctx context.Context, _ []string) (docker.Output, error) {
			sum, rest, _ := bytes.Cut(ctx.Value(stdinKey{}).([]byte), []byte("\n"))
			_, next, _ := bytes.Cut(rest, []byte("\n"))
			if now := sha256.Sum256(h.disk); hex.EncodeToString(now[:]) != string(sum) {
				return docker.Output{}, &docker.ExitError{Code: ExitChanged, Stderr: "compose.yaml changed"}
			}
			h.disk = bytes.Clone(next)
			return docker.Output{}, nil
		},
	}}
	return h
}

func (h *host) runner(ctx context.Context) *Runner {
	return New(ctx, Options{
		Docker: h.d, Inventory: h, HelperImage: "sha256:agent", Socket: "/run/docker.sock", WaitTimeout: 90 * time.Second,
		DockerLogin: "/root/login.json", Log: slog.New(slog.NewTextHandler(&h.logBuf, nil)),
	})
}

func (h *host) deploy() Deploy {
	h.t.Helper()
	return run(h.t, h.runner(h.t.Context()), Request{Project: "p", Service: "app", ExpectVersion: "v1.2.3"})
}

// untouched fails the test unless the run failed with want and left file and containers alone.
func (h *host) untouched(got Deploy, want string) {
	h.t.Helper()
	if got.State != Failed || !strings.Contains(got.Error, want) {
		h.t.Errorf("got %s %q, want an error with %q", got.State, got.Error, want)
	}
	if w, up, tag := h.d.called("write"), h.d.called("up"), h.d.called("tag"); len(w)+len(up)+len(tag) != 0 {
		h.t.Errorf("write %v, up %v, tag %v", w, up, tag)
	}
}

// installedFile is what a deploy of 1.2.3 leaves on disk.
func installedFile() []byte {
	pin := pinTo("1.2.3")
	return stack.Append(stack.Pin([]byte(releaseFile), map[string]string{
		appName + ":latest": pin(appName), webName + ":latest": pin(webName),
		"postgres:17": "postgres:17@" + digestOf("postgres"),
	}), "owner/app", "1.2.3")
}

func TestUnmanagedReadsOnce(t *testing.T) {
	d := &fakeDocker{steps: happySteps()}
	got := run(t, newRunner(t, d, newFinder(), nil), Request{Project: "p", Service: "app", ExpectVersion: "1.2.3"})
	if got.State != Done {
		t.Fatalf("got %+v", got)
	}
	var order []string
	for _, c := range d.calls {
		order = append(order, kind(c.args))
	}
	if want := []string{"ps", "read", "config", "id", "pull", "inspect", "up"}; !slices.Equal(order, want) {
		t.Fatalf("calls = %v, want %v", order, want)
	}
	if up := d.called("up")[0]; !slices.Contains(up, "--no-deps") || up[len(up)-1] != "app" {
		t.Fatalf("up = %v", up)
	}
}

func TestManagedDeploy(t *testing.T) {
	h := newHost(t)
	before := bytes.Clone(h.disk)
	got := h.deploy()
	if got.State != Done || got.After != (Snapshot{"sha256:new", "sha256:d-new", "1.2.3"}) {
		t.Fatalf("got %+v", got)
	}
	want := installedFile()
	if !bytes.Equal(h.disk, want) {
		t.Fatalf("installed\n%s\nwant\n%s", h.disk, want)
	}
	body, m, ok, err := stack.Parse(h.disk)
	if !ok || err != nil || !m.Intact(body) || m.Version != "1.2.3" || m.Repo != "owner/app" {
		t.Fatalf("marker = %+v, %v, %v", m, ok, err)
	}

	var order []string
	for _, c := range h.d.calls {
		k := kind(c.args)
		switch {
		case k == "write":
			sum, next := sha256.Sum256(before), sha256.Sum256(want)
			if string(c.stdin) != hex.EncodeToString(sum[:])+"\n"+hex.EncodeToString(next[:])+"\n"+string(want) {
				t.Errorf("write's stdin = %q", c.stdin)
			}
		case slices.Contains(c.args, "-f") && slices.Contains(c.args, "-") != (c.stdin != nil):
			t.Errorf("stdin and args differ: %v", c.args)
		case c.stdin != nil:
			k += "<"
		}
		order = append(order, k)
	}
	if want := []string{
		"ps", "read",
		"pull", "inspect", "inspect", "verify", // app
		"pull", "inspect", "inspect", "verify", // web
		"config<",                                // draft
		"config", "config", "config<", "config<", // rights: installed, draft
		"inspect", "pull", // third-party: present, its digest confirmed
		"config<", // final
		"write", "read", "up",
	}; !slices.Equal(order, want) {
		t.Fatalf("calls = %v\nwant    %v", order, want)
	}

	pulls := h.d.called("pull")
	if p := pulls[0]; !slices.Equal(p[len(p)-2:], []string{"pull", appName + ":1.2.3"}) || slices.Contains(p, "compose") {
		t.Errorf("own pull = %v", p)
	}
	if p := pulls[2]; !slices.Equal(p[len(p)-2:], []string{"pull", "postgres@" + digestOf("postgres")}) {
		t.Errorf("third-party pull = %v", p)
	}
	up := h.d.called("up")[0]
	if i := slices.Index(up, "compose"); !slices.Equal(up[i:], []string{
		"compose", "-p", "p", "--project-directory", stackDir, "-f", diskFile,
		"up", "-d", "--wait", "--wait-timeout", "90", "--remove-orphans", "--pull", "never",
	}) {
		t.Errorf("up = %v", up)
	}
	// Every helper's name is its own: one still being removed must not block the next.
	names := map[string]bool{}
	for _, c := range h.d.calls {
		if c.args[0] != "run" {
			continue
		}
		if names[c.args[3]] {
			t.Errorf("helper name %s used twice", c.args[3])
		}
		names[c.args[3]] = true
		// The login goes to pulls and the signature check only.
		if k := kind(c.args); strings.Contains(strings.Join(c.args, " "), "/root/login.json") != (k == "pull" || k == "verify") {
			t.Errorf("%s: login mount in %v", k, c.args)
		}
	}
	if strings.Contains(got.Log, `"services"`) {
		t.Errorf("the config is in the log: %s", got.Log)
	}
}

func TestManagedRefusals(t *testing.T) {
	refuse := func(name string, change func(h *host, req *Request), want string) {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			req := Request{Project: "p", Service: "app", ExpectVersion: "1.2.3"}
			change(h, &req)
			h.untouched(run(t, h.runner(t.Context()), req), want)
			if n := len(h.d.called("pull")) + len(h.d.called("config")); n != 0 {
				t.Errorf("%d helpers ran past the refusal", n)
			}
		})
	}
	refuse("two files", func(h *host, _ *Request) {
		h.list[0].ConfigFiles = []string{diskFile, stackDir + "/prod.yaml"}
	}, "one compose file")
	refuse("symlink", func(h *host, _ *Request) {
		h.d.steps["read"] = func(context.Context, []string) (docker.Output, error) {
			b, err := json.Marshal([]File{{Path: diskFile, Symlink: true, Content: h.disk}})
			return docker.Output{Stdout: b}, err
		}
	}, "symlink")
	refuse("malformed marker", func(h *host, _ *Request) {
		h.disk = []byte("services: {}\n# ship-agent: nope\n")
	}, "compose.yaml: malformed ship-agent line")
	refuse("local changes", func(h *host, _ *Request) {
		h.disk = bytes.Replace(h.disk, []byte("busybox:1"), []byte("busybox:2"), 1)
	}, "compose.yaml has local changes")
	for _, v := range []string{"", "latest", "1.2", "1.2.3-rc1", "1.2.3\n"} {
		refuse(fmt.Sprintf("version %q", v), func(_ *host, req *Request) { req.ExpectVersion = v },
			"a managed stack deploys an exact version (expect_version)")
	}
	refuse("own stack", func(h *host, _ *Request) { h.list[2].Reason = inventory.ReasonSelf }, "does not deploy its own stack")
	refuse("foreign image", func(h *host, _ *Request) { h.list[0].Image = "ghcr.io/owner/application:1" }, "not an image of owner/app")
}

func TestManagedReadFails(t *testing.T) {
	h := newHost(t)
	h.d.steps["read"] = reply("", &docker.ExitError{Code: 1, Stderr: "permission denied"})
	h.untouched(h.deploy(), "compose file: exit status 1: permission denied")
}

// A line set by hand has no hash: the first deploy takes the file over.
func TestManagedFirstDeploy(t *testing.T) {
	h := newHost(t)
	h.disk = []byte(releaseFile + "\n# ship-agent: Owner/App\n")
	h.list[0].Image = appName + ":latest"
	if got := h.deploy(); got.State != Done || !bytes.Equal(h.disk, installedFile()) {
		t.Fatalf("got %+v, installed\n%s", got, h.disk)
	}
}

func TestManagedAlreadyInstalled(t *testing.T) {
	for _, tc := range []struct {
		name   string
		last   State // of the project's previous run, "" none
		change func(h *host)
		hashed bool // all else is fine: compose's hashes decide
		wantUp bool
	}{
		{"runs", Done, func(*host) {}, true, false},
		{"healthy", Done, func(h *host) { h.list[1].Health = "healthy" }, true, false},
		// An edited .env changes what the file resolves to, not the file.
		{"config changed", Done, func(h *host) { h.list[2].ConfigHash = "hash-before" }, true, true},
		{"no config hash", Done, func(h *host) { h.list[1].ConfigHash = "" }, true, true},
		{"unhealthy", Done, func(h *host) { h.list[1].Health = "unhealthy" }, false, true},
		{"another image still old", Done, func(h *host) { h.list[1].Version = "1.0.0" }, false, true},
		{"stopped", Done, func(h *host) { h.list[1].State = "exited" }, false, true},
		{"third-party stopped", Done, func(h *host) { h.list[2].State = "exited" }, false, true},
		{"third-party unhealthy", Done, func(h *host) { h.list[2].Health = "starting" }, false, true},
		{"no container", Done, func(h *host) { h.list = h.list[:2] }, false, true},
		{"last run failed", Failed, func(*host) {}, false, true},
		{"no run known", "", func(*host) {}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHost(t)
			h.disk = installedFile()
			h.list[0].Version, h.list[1].Version = "1.2.3", "1.2.3"
			tc.change(h)
			r := h.runner(t.Context())
			if tc.last != "" {
				r.add(&Deploy{ID: "before", Project: "p", State: tc.last})
			}
			r.add(&Deploy{ID: "other", Project: "q", State: Failed})
			got := run(t, r, Request{Project: "p", Service: "app", ExpectVersion: "1.2.3"})
			if got.State != Done || len(h.d.called("up")) == 1 != tc.wantUp {
				t.Fatalf("got %+v, up %v", got, h.d.called("up"))
			}
			var order []string
			for _, c := range h.d.calls {
				order = append(order, kind(c.args))
			}
			want := []string{"ps", "read", "config"}
			if tc.hashed {
				want = append(want, "config")
			}
			if tc.wantUp {
				want = append(want, "inspect", "inspect", "inspect", "read", "up")
			}
			if !slices.Equal(order, want) {
				t.Errorf("calls = %v, want %v", order, want)
			}
			if !tc.wantUp && (got.After.ImageID != "sha256:old" || got.Log != "release 1.2.3 already installed\n") {
				t.Errorf("got %+v", got)
			}
		})
	}
}

// A prune may have dropped an image of the installed file; `up` never pulls.
func TestManagedAgainPulls(t *testing.T) {
	gone := pinTo("1.2.3")(webName)
	h := newHost(t)
	h.disk = installedFile()
	h.remote[gone] = h.images[gone]
	delete(h.images, gone)
	if got := h.deploy(); got.State != Done || !slices.Equal(h.pulls(), []string{gone}) {
		t.Fatalf("got %+v, pulled %v", got, h.pulls())
	}

	h = newHost(t)
	h.disk = installedFile()
	delete(h.images, gone)
	h.untouched(h.deploy(), "pull "+gone+": exit status 1: manifest unknown")
}

func TestManagedUntrustedRelease(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(h *host)
		want   string
	}{
		{"unsigned", func(h *host) {
			h.d.steps["verify"] = reply("", &docker.ExitError{Code: 1, Stderr: "Error:\nno signatures found"})
		}, appName + "@" + digestOf(appName) + ": signature: exit status 1: no signatures found"},
		{"only the first signed", func(h *host) {
			h.d.steps["verify"] = func(_ context.Context, args []string) (docker.Output, error) {
				if strings.HasPrefix(args[len(args)-1], webName+"@") {
					return docker.Output{}, &docker.ExitError{Code: 1, Stderr: "no signatures found"}
				}
				return docker.Output{}, nil
			}
		}, webName + "@" + digestOf(webName) + ": signature: "},
		{"pull fails", func(h *host) {
			h.d.steps["pull"] = reply("", &docker.ExitError{Code: 1, Stderr: "manifest unknown"})
		}, "pull " + appName + ":1.2.3: exit status 1: manifest unknown"},
		{"no digest of its own repository", func(h *host) {
			img := h.images[appName+":1.2.3"]
			img.RepoDigests = img.RepoDigests[:1]
			h.images[appName+":1.2.3"] = img
		}, "no registry digest"},
		{"version", func(h *host) { h.relabel(versionLabel, "1.2.2") }, `version label "1.2.2", expected "1.2.3"`},
		{"name", func(h *host) { h.relabel(imageLabel, webName) }, "image label"},
		{"source", func(h *host) { h.relabel(sourceLabel, "https://github.com/evil/app") }, "source label"},
		{"source elsewhere", func(h *host) { h.relabel(sourceLabel, "https://example.com/Owner/App") }, "source label"},
		{"revision", func(h *host) { h.relabel(revisionLabel, "--help") }, "revision label"},
		{"revisions differ", func(h *host) {
			h.publish(webName, map[string]string{revisionLabel: strings.Repeat("b", 40)})
		}, "was built from " + strings.Repeat("b", 40)},
		{"no compose label", func(h *host) { h.relabel(composeLabel, "") },
			"image " + appName + ":1.2.3 carries no compose file (released before ship wrote it)"},
		{"broken compose label", func(h *host) { h.relabel(composeLabel, "%%%") }, "compose label"},
		{"compose files differ", func(h *host) {
			h.publish(webName, map[string]string{composeLabel: composeLabelOf(h.t, releaseFile+"# x\n")})
		}, "another compose file"},
		{"payload with a marker", func(h *host) {
			h.carries(releaseFile + "# ship-agent: owner/app\n")
		}, "carries a ship-agent line itself"},
		{"payload with extends", func(h *host) {
			h.carries(releaseFile + "    extends: {}\n")
		}, "not supported in a managed stack: service debug: extends"},
		{"own image not latest", func(h *host) {
			h.images[webName+":1.1.0"] = image("web", webName, sourceLabel, "https://github.com/OWNER/app")
			h.carries(strings.Replace(releaseFile, "app-web:latest", "app-web:1.1.0", 1))
		}, "own image " + webName + ":1.1.0: want :latest"},
		{"own image behind a variable", func(h *host) {
			h.carries(strings.Replace(releaseFile, "app-web:latest", "app-web:${TAG}", 1))
		}, "service web: own image " + webName + ":latest is not pinned"},
		{"own image in a hook, out of the text's reach", func(h *host) {
			h.carries(releaseFile + "    pre_start: [{\"image\": \"ghcr.io/owner/app-migrate:latest\"}]\n" +
				"  tool:\n    image: \"postgres:17\"\n    pre_start: [{\"image\": \"ghcr.io/owner/app-migrate:latest\"}]\n")
		}, "service tool: own image ghcr.io/owner/app-migrate:latest is not pinned"},
		{"own image as a volume", func(h *host) {
			h.carries(strings.Replace(releaseFile, "  db:\n",
				"  db:\n    volumes: [{\"type\": \"image\", \"source\": \"ghcr.io/owner/app-web:latest\", \"target\": \"/w\"}]\n", 1))
		}, "service db: own image " + webName + ":latest is not pinned"},
		{"no deployable service", func(h *host) {
			h.carries(strings.Replace(releaseFile, `"true"`, `"false"`, 1))
		}, "ship.deploy=true on no service"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHost(t)
			tc.change(h)
			h.untouched(h.deploy(), tc.want)
		})
	}
}

func TestManagedRightsNeedApproval(t *testing.T) {
	file := strings.Replace(releaseFile, "  web:\n", "    cap_add: [\"NET_ADMIN\"]\n  web:\n", 1)
	allow := func(h *host, commit string) {
		h.disk = append(bytes.TrimSuffix(h.disk, []byte("\n")), " allow "+commit+"\n"...)
	}
	t.Run("none", func(t *testing.T) {
		h := newHost(t)
		h.carries(file)
		got := h.deploy()
		h.untouched(got, `new rights need approval on the host: append " allow `+revision+`" to the last line of `+
			diskFile+" (service app: cap_add")
		if !strings.Contains(got.Log, "\nservice app: cap_add\n") {
			t.Errorf("log = %q", got.Log)
		}
	})
	t.Run("another commit", func(t *testing.T) {
		h := newHost(t)
		h.carries(file)
		other := strings.Repeat("b", 40)
		allow(h, other)
		h.untouched(h.deploy(), `replace " allow `+other+`" by " allow `+revision+`" in the last line of `)
	})
	t.Run("approved", func(t *testing.T) {
		h := newHost(t)
		h.carries(file)
		allow(h, revision)
		if got := h.deploy(); got.State != Done {
			t.Fatalf("got %+v", got)
		}
		if _, m, ok, err := stack.Parse(h.disk); !ok || err != nil || m.Allow != "" || m.Version != "1.2.3" {
			t.Fatalf("marker = %+v, %v, %v", m, ok, err)
		}
		if !strings.Contains(string(h.disk), "NET_ADMIN") {
			t.Fatalf("installed\n%s", h.disk)
		}
	})
}

// The owner approves a path, not where a container has pointed it to since.
func TestManagedApprovedPathIsSymlink(t *testing.T) {
	const sub = stackDir + "/data/sub"
	mount := func(more string) string {
		return strings.Replace(releaseFile, "  web:\n", `    volumes: [{"type": "bind", "source": "`+stackDir+
			`/data", "target": "/data"}`+more+"]\n  web:\n", 1)
	}
	old := pinTo("1.0.0")
	h := newHost(t)
	h.disk = stack.Append(stack.Pin([]byte(mount("")), map[string]string{
		appName + ":latest": old(appName), webName + ":latest": old(webName),
	}), "owner/app", "1.0.0")
	h.disk = append(bytes.TrimSuffix(h.disk, []byte("\n")), " allow "+revision+"\n"...)
	h.carries(mount(`, {"type": "bind", "source": "` + sub + `", "target": "/x"}`))
	h.d.steps["paths"] = reply(sub+"\n", nil)
	h.untouched(h.deploy(), "symlink in a path the new compose.yaml uses: "+sub)
	if p := h.d.called("paths"); len(p) != 1 || !slices.Equal(p[0][len(p[0])-3:], []string{"-compose-paths", stackDir, sub}) {
		t.Errorf("paths = %v", p)
	}
}

// A release run again leaves an unsigned digest of the same image beside the signed one.
func TestManagedSeveralDigests(t *testing.T) {
	setup := func(t *testing.T, digests ...string) (*host, *[]string) {
		h := newHost(t)
		img := h.images[appName+":1.2.3"]
		img.RepoDigests = nil
		for _, d := range digests {
			img.RepoDigests = append(img.RepoDigests, appName+"@"+d)
		}
		h.images[appName+":1.2.3"] = img
		for _, d := range digests {
			h.images[appName+"@"+d] = img
		}
		var tried []string
		h.d.steps["verify"] = func(_ context.Context, args []string) (docker.Output, error) {
			if d, own := strings.CutPrefix(args[len(args)-1], appName+"@"); own {
				tried = append(tried, d)
				if d != digestOf("signed") {
					return docker.Output{}, &docker.ExitError{Code: 1, Stderr: "no signatures found"}
				}
			}
			return docker.Output{}, nil
		}
		return h, &tried
	}
	t.Run("the second is signed", func(t *testing.T) {
		h, tried := setup(t, digestOf("unsigned"), digestOf("signed"), digestOf("later"))
		got := h.deploy()
		if got.State != Done || !strings.Contains(string(h.disk), `"`+appName+":1.2.3@"+digestOf("signed")+`"`) {
			t.Fatalf("got %+v, installed\n%s", got, h.disk)
		}
		if want := []string{digestOf("unsigned"), digestOf("signed")}; !slices.Equal(*tried, want) {
			t.Errorf("tried %v, want %v", *tried, want)
		}
	})
	t.Run("none", func(t *testing.T) {
		h, _ := setup(t, digestOf("a"), digestOf("b"))
		h.untouched(h.deploy(), appName+"@"+digestOf("b")+": signature: exit status 1: no signatures found")
	})
	t.Run("bounded", func(t *testing.T) {
		var digests []string
		for i := range maxDigests {
			digests = append(digests, digestOf(fmt.Sprint(i)))
		}
		h, tried := setup(t, append(digests, digestOf("signed"))...)
		h.untouched(h.deploy(), "no signatures found")
		if !slices.Equal(*tried, digests) {
			t.Errorf("tried %v, want %v", *tried, digests)
		}
	})
}

func TestApprovalNamesTheFirst(t *testing.T) {
	m := &managedRun{file: diskFile}
	err := m.approval([]string{"a", "b", "c", "d", "e"}, revision)
	if !strings.HasSuffix(err.Error(), "(a, b, c, 2 more in the log)") {
		t.Fatal(err)
	}
}

func TestManagedDraftRefused(t *testing.T) {
	bind := strings.Replace(releaseFile, "  web:\n", `    volumes: [{"type": "bind", "source": "`+stackDir+
		`/conf", "target": "/conf", "read_only": true}]`+"\n  web:\n", 1)
	failing := func(match func(args []string, stdin []byte) bool) func(h *host) {
		return func(h *host) {
			config := h.d.steps["config"]
			h.d.steps["config"] = func(ctx context.Context, args []string) (docker.Output, error) {
				if stdin, _ := ctx.Value(stdinKey{}).([]byte); match(args, stdin) {
					return reply(`{"environment":{"KEY":"hunter2"`, &docker.ExitError{Code: 1,
						Stderr: "level=warning\nrequired variable DB_PASSWORD is missing a value"})(ctx, args)
				}
				return config(ctx, args)
			}
		}
	}
	for _, tc := range []struct {
		name   string
		file   string
		change func(h *host)
		want   string
	}{
		// Rights holds build on its own, whatever Unsupported saw.
		{"build", "", func(h *host) {
			config := h.d.steps["config"]
			h.d.steps["config"] = func(ctx context.Context, args []string) (docker.Output, error) {
				o, err := config(ctx, args)
				if ctx.Value(stdinKey{}).([]byte) != nil {
					o.Stdout = bytes.Replace(o.Stdout, []byte(`"db":{`), []byte(`"db":{"build":{"context":"/"},`), 1)
				}
				return o, err
			}
		}, "not supported in a managed stack: service db: build"},
		{"symlink", bind, func(h *host) {
			h.d.steps["paths"] = func(_ context.Context, args []string) (docker.Output, error) {
				if !slices.Equal(args[len(args)-3:], []string{"-compose-paths", stackDir, stackDir + "/conf"}) {
					h.t.Errorf("paths = %v", args)
				}
				return docker.Output{Stdout: []byte(stackDir + "/conf\n")}, nil
			}
		}, "symlink in a path the new compose.yaml uses: " + stackDir + "/conf"},
		{"paths unread", bind, func(h *host) {
			h.d.steps["paths"] = reply("", &docker.ExitError{Code: 1, Stderr: "denied"})
		}, "paths: exit status 1: denied"},
		{"missing variable", "", failing(func(_ []string, stdin []byte) bool { return stdin != nil }),
			"config: exit status 1: required variable DB_PASSWORD is missing a value"},
		{"installed file broken", "", failing(func(_ []string, stdin []byte) bool { return stdin == nil }),
			"config of the installed compose.yaml: exit status 1: required variable"},
		{"final file broken", "", failing(func(_ []string, stdin []byte) bool {
			return bytes.Contains(stdin, []byte("# ship-agent:"))
		}), "config: exit status 1: required variable"},
		{"third-party pull fails", "", func(h *host) {
			delete(h.images, "postgres:17")
		}, "pull postgres:17: exit status 1: manifest unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHost(t)
			if tc.file != "" {
				h.carries(tc.file)
			}
			tc.change(h)
			got := h.deploy()
			h.untouched(got, tc.want)
			if strings.Contains(got.Log, "hunter2") {
				t.Errorf("the config is in the log: %s", got.Log)
			}
		})
	}
	t.Run("no symlink", func(t *testing.T) {
		h := newHost(t)
		h.carries(bind)
		if got := h.deploy(); got.State != Done || len(h.d.called("paths")) != 1 {
			t.Fatalf("got %+v", got)
		}
	})
}

// An image built on the host has no digest, a ref from a variable is not in the text: both stay as they are.
func TestManagedThirdPartyLeftAsIs(t *testing.T) {
	h := newHost(t)
	h.carries(strings.Replace(releaseFile, "postgres:17", "postgres:${TAG}", 1) + `  tool:
    image: "tool:dev"
`)
	h.images["tool:dev"] = inventory.Image{ID: "sha256:tool"}
	h.images["postgres:latest"] = h.images["postgres:17"]
	got := h.deploy()
	if got.State != Done || !strings.Contains(got.Log, "tool:dev: not pinned, no registry digest\n") {
		t.Fatalf("got %+v", got)
	}
	for _, want := range []string{`"postgres:${TAG}"`, `"tool:dev"`} {
		if !strings.Contains(string(h.disk), want) {
			t.Errorf("no %s in\n%s", want, h.disk)
		}
	}
}

// Which third-party refs are pulled, and which are pinned: only to a digest a registry is known to have.
func TestManagedThirdPartyPins(t *testing.T) {
	const ref = "mytool:latest"
	digest := digestOf("mytool")
	for _, tc := range []struct {
		name   string
		change func(h *host)
		pulls  []string
		pinned bool
	}{
		{"missing: pulled", func(h *host) { h.remote[ref] = image("tool", "mytool") }, []string{ref}, true},
		{"present, pinned in the installed file", func(h *host) {
			h.images[ref] = image("tool", "mytool")
			h.disk = []byte(releaseFile + "  tool:\n    image: \"" + ref + "@" + digest + "\"\n# ship-agent: owner/app\n")
		}, nil, true},
		{"present, the registry has it", func(h *host) {
			h.images[ref] = image("tool", "mytool")
			h.remote["mytool@"+digest] = h.images[ref]
		}, []string{"mytool@" + digest}, true},
		{"built on the host", func(h *host) { h.images[ref] = image("tool", "mytool") }, []string{"mytool@" + digest}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHost(t)
			h.carries(releaseFile + "  tool:\n    image: \"" + ref + "\"\n")
			tc.change(h)
			got := h.deploy()
			if got.State != Done {
				t.Fatalf("got %+v", got)
			}
			pulls := slices.DeleteFunc(h.pulls(), func(ref string) bool { return strings.HasPrefix(ref, "postgres") })
			if !slices.Equal(pulls, tc.pulls) {
				t.Errorf("pulled %v, want %v", pulls, tc.pulls)
			}
			if strings.Contains(string(h.disk), `"`+ref+"@"+digest+`"`) != tc.pinned ||
				strings.Contains(got.Log, ref+": not pinned, no registry digest\n") == tc.pinned {
				t.Errorf("pinned should be %v, log %q, installed\n%s", tc.pinned, got.Log, h.disk)
			}
			if slices.ContainsFunc(h.d.called("pull"), func(args []string) bool { return slices.Contains(args, "compose") }) {
				t.Error("compose pulled")
			}
		})
	}
}

// Traefik reads the labels an image brings along as it reads the compose file's.
func TestManagedImageLabels(t *testing.T) {
	const need = "service app: image label traefik.enable"
	traefik := func(h *host, value string) { h.publish(appName, map[string]string{"traefik.enable": value}) }
	installed := func(h *host, value string) {
		h.images[h.list[0].ImageID] = image("old", appName, "traefik.enable", value)
	}
	for _, tc := range []struct {
		name   string
		change func(h *host)
		want   string // "" the deploy goes through
	}{
		{"own image", func(h *host) { traefik(h, "true") }, need},
		{"other value until now", func(h *host) { traefik(h, "true"); installed(h, "false") }, need},
		{"the same until now", func(h *host) { traefik(h, "true"); installed(h, "true") }, ""},
		{"approved", func(h *host) {
			traefik(h, "true")
			h.disk = append(bytes.TrimSuffix(h.disk, []byte("\n")), " allow "+revision+"\n"...)
		}, ""},
		{"third-party, another case", func(h *host) {
			h.images["postgres:17"] = image("pg", "postgres", "Traefik.http.x", "1")
			h.remote["postgres@"+digestOf("postgres")] = h.images["postgres:17"]
		}, "service db: image label Traefik.http.x"},
		{"third-party just pulled", func(h *host) {
			delete(h.images, "postgres:17")
			h.remote["postgres:17"] = image("pg", "postgres", "traefik.enable", "true")
		}, "service db: image label traefik.enable"},
		{"set by the compose file", func(h *host) {
			file := strings.Replace(releaseFile, `"ship.deploy": "true"`, `"ship.deploy": "true", "traefik.enable": "false"`, 1)
			label := composeLabelOf(h.t, file)
			h.publish(appName, map[string]string{composeLabel: label, "traefik.enable": "true"})
			h.publish(webName, map[string]string{composeLabel: label})
		}, ""},
		{"no label of Traefik's", func(h *host) { h.publish(appName, map[string]string{"traefiks": "1"}) }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHost(t)
			tc.change(h)
			got := h.deploy()
			if tc.want == "" {
				if got.State != Done {
					t.Fatalf("got %+v", got)
				}
				return
			}
			h.untouched(got, `append " allow `+revision+`" to the last line of `+diskFile+" ("+tc.want+")")
			if !strings.Contains(got.Log, "\n"+tc.want+"\n") {
				t.Errorf("log = %q", got.Log)
			}
		})
	}
}

func TestManagedHookImageLabels(t *testing.T) {
	const (
		was  = "hook:1@sha256:was"
		need = "service app: pre_start image label traefik.enable"
	)
	hooked := func(image, labels string) string {
		return strings.Replace(releaseFile, "  web:\n", "    pre_start:\n      - image: "+image+"\n        labels: {"+labels+"}\n  web:\n", 1)
	}
	for _, tc := range []struct {
		name, installed string // the hook's image in the installed file
		labels          string // the hook's own, in both files
		had             string // the label's value in the installed image, "" none
		want            string // "" the deploy goes through
	}{
		{"new", was, "", "", need},
		{"other value until now", was, "", "false", need},
		{"the same until now", was, "", "true", ""},
		// The ref may name what was pulled just now.
		{"unpinned until now", "hook:1", "", "true", need},
		{"set by the compose file", was, `"traefik.enable": "false"`, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHost(t)
			old := pinTo("1.0.0")
			h.disk = stack.Append(stack.Pin([]byte(hooked(tc.installed, tc.labels)), map[string]string{
				appName + ":latest": old(appName), webName + ":latest": old(webName),
			}), "owner/app", "1.0.0")
			h.images[tc.installed] = image("was", "hook")
			if tc.had != "" {
				h.images[tc.installed] = image("was", "hook", "traefik.enable", tc.had)
			}
			h.carries(hooked("hook:2", tc.labels))
			h.images["hook:2"] = image("hook", "hook", "traefik.enable", "true")
			got := h.deploy()
			if tc.want == "" {
				if got.State != Done {
					t.Fatalf("got %+v", got)
				}
				return
			}
			h.untouched(got, `" to the last line of `+diskFile+" ("+tc.want+")")
		})
	}
}

func TestManagedHookImage(t *testing.T) {
	const name = "ghcr.io/owner/app-migrate"
	file := strings.Replace(releaseFile, "  web:\n", "    pre_start:\n      - image: "+name+":latest\n  web:\n", 1)
	h := newHost(t)
	h.carries(file)
	h.publish(name, map[string]string{composeLabel: composeLabelOf(t, file)})
	h.disk = append(bytes.TrimSuffix(h.disk, []byte("\n")), " allow "+revision+"\n"...)
	got := h.deploy()
	pin := pinTo("1.2.3")(name)
	if got.State != Done || !strings.Contains(got.Log, "verified "+pin+"\n") ||
		!strings.Contains(string(h.disk), "      - image: "+pin+"\n") {
		t.Fatalf("got %+v, installed\n%s", got, h.disk)
	}
}

// Repo owner/app-tools publishes under owner/app's prefix.
func TestManagedAnotherReposImage(t *testing.T) {
	const ref = "ghcr.io/owner/app-tools:2.1.0"
	h := newHost(t)
	h.carries(releaseFile + "  tools:\n    image: \"" + ref + "\"\n")
	h.remote[ref] = image("tools", "ghcr.io/owner/app-tools", sourceLabel, "https://github.com/owner/app-tools")
	if got := h.deploy(); got.State != Done || len(h.d.called("verify")) != 2 {
		t.Fatalf("got %+v", got)
	}
	if want := `"` + ref + "@" + digestOf("ghcr.io/owner/app-tools") + `"`; !strings.Contains(string(h.disk), want) {
		t.Errorf("no %s in\n%s", want, h.disk)
	}

	// The next deploy of the version finds it running at a version of its own.
	h.list[0].Version, h.list[1].Version = "1.2.3", "1.2.3"
	tools := h.list[2]
	tools.Service, tools.Image, tools.Version, tools.ConfigHash = "tools", ref, "2.1.0", "hash-tools"
	h.list = append(h.list, tools)
	h.finds = 0
	r := h.runner(t.Context())
	r.add(&Deploy{ID: "before", Project: "p", State: Done})
	got := run(t, r, Request{Project: "p", Service: "app", ExpectVersion: "1.2.3"})
	if got.State != Done || got.Log != "release 1.2.3 already installed\n" {
		t.Errorf("again: %+v", got)
	}
}

// The named service runs a third-party image in the new release: that has a version of its own.
func TestManagedServiceTurnsThirdParty(t *testing.T) {
	h := newHost(t)
	h.carries(`services:
  app:
    image: "postgres:17"
  web:
    image: "ghcr.io/owner/app-web:latest"
    labels: {"ship.deploy": "true"}
`)
	h.after.Version = "17.4"
	got := h.deploy()
	if got.State != Done || got.After.Version != "17.4" ||
		!strings.Contains(got.Log, "service app runs postgres:17@"+digestOf("postgres")+", not an image of release 1.2.3\n") {
		t.Fatalf("got %+v", got)
	}
}

// A release that crashed at start left the service down: a rollback, or the next release, must get through.
func TestManagedNotRunning(t *testing.T) {
	stop := func(h *host) {
		h.list[0].State, h.list[0].Deployable = "restarting", false
		h.list[0].Reason, h.list[0].OnlyNotRunning = inventory.ReasonNotRunning, true
	}
	h := newHost(t)
	stop(h)
	if got := h.deploy(); got.State != Done || len(h.d.called("up")) != 1 || !bytes.Equal(h.disk, installedFile()) {
		t.Fatalf("got %+v", got)
	}

	h = newHost(t)
	stop(h)
	h.disk = installedFile()
	if got := h.deploy(); got.State != Done || len(h.d.called("up")) != 1 {
		t.Fatalf("the same version again: %+v", got)
	}
}

// Compose prints a literal $ doubled; the symlink check must get the path docker mounts.
func TestManagedDollarInPath(t *testing.T) {
	h := newHost(t)
	h.carries(strings.Replace(releaseFile, "  web:\n", `    volumes: [{"type": "bind", "source": "`+stackDir+
		`/a$b", "target": "/a", "read_only": true}]`+"\n  web:\n", 1))
	if got := h.deploy(); got.State != Done {
		t.Fatalf("got %+v", got)
	}
	if p := h.d.called("paths"); len(p) != 1 || p[0][len(p[0])-1] != stackDir+"/a$b" {
		t.Fatalf("paths = %v", p)
	}
}

// The env files compose gets hold secrets like .env.
func TestManagedEnvFileProtected(t *testing.T) {
	h := newHost(t)
	h.list[0].EnvFiles = []string{stackDir + "/prod.env"}
	h.carries(strings.Replace(releaseFile, "  web:\n", `    volumes: [{"type": "bind", "source": "`+stackDir+
		`/prod.env", "target": "/x", "read_only": true}]`+"\n  web:\n", 1))
	h.untouched(h.deploy(), "service app: volume "+stackDir+"/prod.env:/x")
}

func TestManagedFileChanges(t *testing.T) {
	edited := []byte("services: {}\n")
	for _, tc := range []struct {
		name  string
		after string // the kind of call after which someone edits the file
		disk  []byte // the file at the start, nil the usual
	}{
		{"before the write", "pull", nil},
		{"after the write", "write", nil},
		{"installed already", "config", installedFile()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHost(t)
			if tc.disk != nil {
				h.disk = tc.disk
			}
			s := h.d.steps[tc.after]
			h.d.steps[tc.after] = func(ctx context.Context, args []string) (docker.Output, error) {
				o, err := s(ctx, args)
				h.disk = edited
				return o, err
			}
			got := h.deploy()
			if got.State != Failed || got.Error != "compose.yaml changed during deploy" || len(h.d.called("up")) != 0 {
				t.Fatalf("got %+v, up %v", got, h.d.called("up"))
			}
			if !bytes.Equal(h.disk, edited) {
				t.Fatalf("the edit is gone:\n%s", h.disk)
			}
		})
	}
	t.Run("write fails", func(t *testing.T) {
		h := newHost(t)
		h.d.steps["write"] = reply("", &docker.ExitError{Code: 1, Stderr: "no space left on device"})
		got := h.deploy()
		if got.State != Failed || got.Error != "write: exit status 1: no space left on device" || len(h.d.called("up")) != 0 {
			t.Fatalf("got %+v", got)
		}
	})
}

func TestManagedServiceRemoved(t *testing.T) {
	h := newHost(t)
	h.carries(strings.NewReplacer("  app:\n", "  server:\n").Replace(releaseFile))
	got := h.deploy()
	if got.State != Done || got.After != (Snapshot{}) || !strings.Contains(got.Log, "service app is not part of release 1.2.3\n") {
		t.Fatalf("got %+v", got)
	}
	if len(h.d.called("up")) != 1 || h.finds != 1 {
		t.Fatalf("up %v, %d finds", h.d.called("up"), h.finds)
	}
}

func TestManagedStartedVersion(t *testing.T) {
	h := newHost(t)
	h.after.Version = "1.0.0"
	if got := h.deploy(); got.State != Failed || got.Error != `started version "1.0.0", expected "1.2.3"` {
		t.Fatalf("got %+v", got)
	}
}

func TestManagedCancelled(t *testing.T) {
	for _, tc := range []struct {
		during string
		n      int // which call of that kind, from 1
		wrote  bool
		want   string
	}{
		{"verify", 1, false, "signature: context canceled"},
		{"config", 1, false, "config: context canceled"},
		{"pull", 3, false, "pull postgres:17: context canceled"},
		// Written in place: a helper killed halfway would leave the file cut off.
		{"write", 1, true, "compose file: context canceled"},
		{"read", 2, true, "compose file: context canceled"},
	} {
		t.Run(tc.during, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			h := newHost(t)
			// The docker client dies with its context.
			for k, s := range h.d.steps {
				h.d.steps[k] = func(ctx context.Context, args []string) (docker.Output, error) {
					if k == tc.during && len(h.d.called(k)) == tc.n {
						cancel()
					}
					if ctx.Err() != nil {
						return docker.Output{}, errors.New("signal: killed")
					}
					return s(ctx, args)
				}
			}
			got := run(t, h.runner(ctx), Request{Project: "p", Service: "app", ExpectVersion: "1.2.3"})
			if got.State != Failed || !strings.HasSuffix(got.Error, tc.want) || len(h.d.called("up")) != 0 {
				t.Fatalf("got %+v, up %v", got, h.d.called("up"))
			}
			if bytes.Equal(h.disk, installedFile()) != tc.wrote {
				t.Fatalf("written = %v:\n%s", !tc.wrote, h.disk)
			}
			// Each of them stays behind when its client dies.
			for _, rm := range h.d.called("rm") {
				if !strings.HasPrefix(rm[2], "ship-deploy-"+got.ID+"-") {
					t.Errorf("rm = %v", rm)
				}
			}
			if tc.during != "write" && len(h.d.called("rm")) == 0 {
				t.Error("the helper was left behind")
			}
		})
	}
}

func TestHelperArgsManaged(t *testing.T) {
	o := Options{Socket: "/run/docker.sock", HelperImage: "sha256:agent", DockerLogin: "/root/login.json"}
	tg := target("p")
	tg.EnvFiles = []string{stackDir + "/.env"}
	hardened := func(name, step, capability string) []string {
		return []string{
			"run", "--rm", "--name", name, "--label", "ship.deploy.project=p", "--label", "ship.deploy.step=" + step,
			"--user", "0:0", "--cap-drop", "ALL", "--cap-add", capability,
			"--read-only", "--security-opt", "no-new-privileges", "--network", "none", "--no-healthcheck", "--log-driver", "none",
		}
	}
	cli := append(hardened("x", "config", "DAC_READ_SEARCH"), "--tmpfs", "/tmp", "-e", "HOME=/tmp",
		"-e", "DOCKER_CONFIG=/tmp/.docker", "-v", "/run/docker.sock:/var/run/docker.sock")
	pull := slices.Clone(cli)
	pull[7] = "ship.deploy.step=pull"
	for _, tc := range []struct {
		name      string
		got, want []string
	}{
		{"compose from stdin", composeArgs(o, tg, "x", composeCall{
			global: []string{"--profile", "*"}, args: []string{"config", "--services"}, file: []byte("services: {}"),
		}), slices.Concat(cli, []string{
			"-v", stackDir + ":" + stackDir + ":ro", "-i", "--workdir", stackDir,
			"--entrypoint", "/usr/local/bin/docker", "--pull", "missing", "sha256:agent",
			"compose", "-p", "p", "--project-directory", stackDir, "-f", "-", "--env-file", stackDir + "/.env",
			"--profile", "*", "config", "--services",
		})},
		{"docker pull", pullArgs(o, "p", "x", "ghcr.io/o/r:1.2.3"), slices.Concat(pull, []string{
			"-e", "DOCKER_HOST=unix:///var/run/docker.sock",
			"--mount", "type=bind,source=/root/login.json,target=/tmp/.docker/config.json,readonly",
			"--entrypoint", "/usr/local/bin/docker", "--pull", "missing", "sha256:agent", "pull", "ghcr.io/o/r:1.2.3",
		})},
		{"read", readArgs(o, tg, "x", []string{"-compose-read", diskFile}), slices.Concat(
			hardened("x", "read", "DAC_READ_SEARCH"), []string{
				"-v", stackDir + ":" + stackDir + ":ro", "--entrypoint", "/agent", "--pull", "missing", "sha256:agent",
				"-compose-read", diskFile,
			})},
		{"write", writeArgs(o, "p", "x", diskFile), slices.Concat(hardened("x", "write", "DAC_OVERRIDE"), []string{
			"-i", "--mount", "type=bind,source=" + diskFile + ",target=" + diskFile,
			"--entrypoint", "/agent", "--pull", "missing", "sha256:agent", "-compose-write", diskFile,
		})},
	} {
		if !slices.Equal(tc.got, tc.want) {
			t.Errorf("%s =\n%q\nwant\n%q", tc.name, tc.got, tc.want)
		}
	}
}
