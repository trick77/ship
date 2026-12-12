package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/trick77/ship/agent/internal/deploy"
	"github.com/trick77/ship/agent/internal/inventory"
)

const token = "0123456789abcdef0123456789abcdef"

type fakeInventory struct {
	targets []inventory.Target
	err     error
}

func (f fakeInventory) List(context.Context) ([]inventory.Target, error) { return f.targets, f.err }

type fakeDeploys struct {
	mu     sync.Mutex
	starts []deploy.Request
	err    error
	runs   map[string]deploy.Deploy
}

func (f *fakeDeploys) Start(_ context.Context, req deploy.Request) (deploy.Deploy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, req)
	if f.err != nil {
		return deploy.Deploy{}, f.err
	}
	// Like the runner: a known request id gets its run back, marked replayed.
	for _, d := range f.runs {
		if req.RequestID != "" && d.RequestID == req.RequestID {
			d.Replayed = true
			return d, nil
		}
	}
	d := deploy.Deploy{ID: "abc", RequestID: req.RequestID, Project: req.Project, Service: req.Service, State: deploy.Queued}
	if req.RequestID != "" {
		f.runs[d.ID] = d
	}
	return d, nil
}

func (f *fakeDeploys) Get(id string) (deploy.Deploy, bool) {
	d, ok := f.runs[id]
	return d, ok
}

func (f *fakeDeploys) Last(project, service string) (deploy.Deploy, bool) {
	for _, d := range f.runs {
		if d.Project == project && d.Service == service {
			return d, true
		}
	}
	return deploy.Deploy{}, false
}

type fixture struct {
	h       http.Handler
	log     *bytes.Buffer
	deploys *fakeDeploys
}

func newFixture(t *testing.T, inv fakeInventory, ready func(context.Context) error) *fixture {
	t.Helper()
	ended := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	f := &fixture{log: &bytes.Buffer{}, deploys: &fakeDeploys{runs: map[string]deploy.Deploy{
		"d1": {ID: "d1", Project: "web", Service: "app", State: deploy.Done, EndedAt: &ended},
	}}}
	f.h = Handler(Options{
		Token: token, Host: "host1", Inventory: inv, Deploys: f.deploys, Ready: ready,
		Log: slog.New(slog.NewTextHandler(f.log, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	return f
}

func (f *fixture) do(t *testing.T, method, path, auth, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	r.Header.Set("X-Forwarded-For", "203.0.113.9")
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if strings.Contains(w.Body.String(), token) || strings.Contains(f.log.String(), token) {
		t.Fatalf("%s %s: token leaked", method, path)
	}
	return w
}

func decode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("body %q: %v", w.Body.String(), err)
	}
	return v
}

func targets() fakeInventory {
	return fakeInventory{targets: []inventory.Target{
		{Project: "web", Service: "app", Image: "reg/app:1", State: "running", Deployable: true},
		{Project: "web", Service: "db", Image: "postgres:18", State: "running", Reason: inventory.ReasonNoLabel},
	}}
}

const bearer = "Bearer " + token

func TestInventory(t *testing.T) {
	f := newFixture(t, targets(), nil)
	w := f.do(t, "GET", "/v1/inventory", bearer, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	got := decode[struct {
		Version string                       `json:"version"`
		Host    string                       `json:"host"`
		Targets []map[string]json.RawMessage `json:"targets"`
	}](t, w)
	if got.Version == "" || got.Host != "host1" || len(got.Targets) != 2 {
		t.Fatalf("got %+v", got)
	}
	app, db := got.Targets[0], got.Targets[1]
	if string(app["service"]) != `"app"` || string(app["deployable"]) != "true" || string(app["image"]) != `"reg/app:1"` {
		t.Fatalf("app = %s", w.Body)
	}
	if want := `{"id":"d1","state":"done","ended_at":"2026-12-01T10:00:00Z"}`; string(app["last_deploy"]) != want {
		t.Fatalf("last_deploy = %s, want %s", app["last_deploy"], want)
	}
	if _, ok := db["last_deploy"]; ok || string(db["reason"]) != `"no_label"` {
		t.Fatalf("db = %s", w.Body)
	}
}

func TestInventoryEmpty(t *testing.T) {
	f := newFixture(t, fakeInventory{}, nil)
	w := f.do(t, "GET", "/v1/inventory", bearer, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"targets":[]`) {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
}

func TestInventoryFails(t *testing.T) {
	f := newFixture(t, fakeInventory{err: errors.New("socket gone")}, nil)
	w := f.do(t, "GET", "/v1/inventory", bearer, "")
	if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "socket gone") {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
}

func TestStart(t *testing.T) {
	f := newFixture(t, targets(), nil)
	w := f.do(t, "POST", "/v1/deploys", bearer, `{"project":"web","service":"app","expect_version":"1.2.3"}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	if d := decode[deploy.Deploy](t, w); d.ID != "abc" || d.State != deploy.Queued || d.Project != "web" {
		t.Fatalf("deploy = %+v", d)
	}
	want := deploy.Request{Project: "web", Service: "app", ExpectVersion: "1.2.3", By: "203.0.113.9"}
	if len(f.deploys.starts) != 1 || f.deploys.starts[0] != want {
		t.Fatalf("starts = %+v", f.deploys.starts)
	}
}

func TestStartReplay(t *testing.T) {
	f := newFixture(t, targets(), nil)
	body := `{"project":"web","service":"app","request_id":"flow-7f3a:1"}`
	first := f.do(t, "POST", "/v1/deploys", bearer, body)
	if first.Code != http.StatusAccepted {
		t.Fatalf("first: status %d: %s", first.Code, first.Body)
	}
	again := f.do(t, "POST", "/v1/deploys", bearer, body)
	if again.Code != http.StatusOK {
		t.Fatalf("repeat: status %d: %s", again.Code, again.Body)
	}
	a, b := decode[map[string]any](t, first), decode[map[string]any](t, again)
	if a["id"] != "abc" || b["id"] != a["id"] || b["request_id"] != "flow-7f3a:1" {
		t.Fatalf("first %v, repeat %v", a, b)
	}
	if _, ok := b["replayed"]; ok || strings.Contains(again.Body.String(), "Replayed") {
		t.Fatalf("replay flag in the body: %s", again.Body)
	}
	if len(f.deploys.starts) != 2 || f.deploys.starts[1].RequestID != "flow-7f3a:1" {
		t.Fatalf("starts = %+v", f.deploys.starts)
	}
}

func TestStartRequestIDInvalid(t *testing.T) {
	for _, id := range []string{"a b", "tab\there", "nl\n", "del\x7f", "ünï", strings.Repeat("x", 129)} {
		f := newFixture(t, targets(), nil)
		body, _ := json.Marshal(map[string]string{"project": "web", "service": "app", "request_id": id})
		w := f.do(t, "POST", "/v1/deploys", bearer, string(body))
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "request_id") {
			t.Fatalf("%q: status %d: %s", id, w.Code, w.Body)
		}
		if len(f.deploys.starts) != 0 {
			t.Fatalf("%q: started", id)
		}
	}
	f := newFixture(t, targets(), nil)
	body, _ := json.Marshal(map[string]string{"project": "web", "service": "app", "request_id": strings.Repeat("~", 128)})
	if w := f.do(t, "POST", "/v1/deploys", bearer, string(body)); w.Code != http.StatusAccepted {
		t.Fatalf("128 bytes: status %d: %s", w.Code, w.Body)
	}
}

func TestStartErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		body   string
		status int
		want   string
	}{
		{"unknown", deploy.ErrUnknown, "", http.StatusNotFound, `"error":"no such service"`},
		{"busy", deploy.ErrBusy, "", http.StatusConflict, `"error":`},
		{"request reused", deploy.ErrRequestReused, "", http.StatusConflict,
			`{"error":"request_id was used for another target"}`},
		{"not deployable", &deploy.NotDeployableError{Reason: inventory.ReasonSelf}, "",
			http.StatusUnprocessableEntity, `{"error":"not deployable","reason":"self"}`},
		{"other", errors.New("boom"), "", http.StatusInternalServerError, `"error":"deploy failed to start"`},
		{"no service", nil, `{"project":"web"}`, http.StatusBadRequest, `"error":"project and service are required"`},
		{"no project", nil, `{"service":"app"}`, http.StatusBadRequest, `"error":"project and service are required"`},
		{"malformed", nil, `{"project":`, http.StatusBadRequest, `"error":"malformed request"`},
		{"oversize", nil, `{"project":"` + strings.Repeat("x", 5<<10) + `","service":"app"}`,
			http.StatusRequestEntityTooLarge, `"error":"request body too large"`},
		{"over the global limit", nil, `{"project":"` + strings.Repeat("x", 100<<10) + `","service":"app"}`,
			http.StatusRequestEntityTooLarge, `"error":"request body too large"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, targets(), nil)
			f.deploys.err = tc.err
			body := tc.body
			if body == "" {
				body = `{"project":"web","service":"app"}`
			}
			w := f.do(t, "POST", "/v1/deploys", bearer, body)
			if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.want) {
				t.Fatalf("status %d: %s", w.Code, w.Body)
			}
			if tc.err == nil && len(f.deploys.starts) != 0 {
				t.Fatalf("started on a refused request: %+v", f.deploys.starts)
			}
		})
	}
}

func TestGet(t *testing.T) {
	f := newFixture(t, targets(), nil)
	w := f.do(t, "GET", "/v1/deploys/d1", bearer, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	if d := decode[deploy.Deploy](t, w); d.ID != "d1" || d.State != deploy.Done {
		t.Fatalf("deploy = %+v", d)
	}
	if w := f.do(t, "GET", "/v1/deploys/nope", bearer, ""); w.Code != http.StatusNotFound {
		t.Fatalf("unknown id: status %d", w.Code)
	}
}

func TestAuth(t *testing.T) {
	routes := []struct{ method, path, body string }{
		{"GET", "/v1/inventory", ""},
		{"POST", "/v1/deploys", `{"project":"web","service":"app"}`},
		{"GET", "/v1/deploys/d1", ""},
	}
	for _, auth := range []string{"", "Basic " + token, "Bearer wrong-token", "Bearer " + token + "x", "Bearer"} {
		for _, rt := range routes {
			f := newFixture(t, targets(), nil)
			w := f.do(t, rt.method, rt.path, auth, rt.body)
			if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != "Bearer" ||
				strings.TrimSpace(w.Body.String()) != `{"error":"unauthorized"}` {
				t.Fatalf("%s %s with %q: status %d, %v, %s", rt.method, rt.path, auth, w.Code, w.Header(), w.Body)
			}
			if len(f.deploys.starts) != 0 {
				t.Fatal("started without auth")
			}
		}
	}
	f := newFixture(t, targets(), nil)
	for _, rt := range routes {
		if w := f.do(t, rt.method, rt.path, "bearer "+token, rt.body); w.Code >= 400 {
			t.Fatalf("%s %s: status %d", rt.method, rt.path, w.Code)
		}
	}
}

func TestUnknownPathNoAuth(t *testing.T) {
	f := newFixture(t, targets(), nil)
	for _, auth := range []string{"", bearer, "Bearer wrong-token"} {
		for _, path := range []string{"/", "/v1/nope", "/v1/deploys"} {
			w := f.do(t, "GET", path, auth, "")
			want := http.StatusNotFound
			if path == "/v1/deploys" {
				want = http.StatusMethodNotAllowed
			}
			if w.Code != want || w.Header().Get("WWW-Authenticate") != "" {
				t.Fatalf("GET %s with %q: status %d", path, auth, w.Code)
			}
		}
	}
	if w := f.do(t, "DELETE", "/v1/inventory", "Bearer wrong-token", ""); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE: status %d", w.Code)
	}
}

func TestHealth(t *testing.T) {
	probe := func(h http.Handler, path string) int {
		r := httptest.NewRequest("GET", path, nil)
		r.RemoteAddr = "127.0.0.1:4000"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if code := probe(newFixture(t, targets(), nil).h, "/healthz"); code != http.StatusNotFound {
		t.Fatalf("no Ready: /healthz %d", code)
	}
	var fail error
	h := newFixture(t, targets(), func(context.Context) error { return fail }).h
	if a, b := probe(h, "/healthz"), probe(h, "/readyz"); a != http.StatusOK || b != http.StatusOK {
		t.Fatalf("healthz %d, readyz %d", a, b)
	}
	fail = errors.New("daemon down")
	if code := probe(h, "/readyz"); code != http.StatusServiceUnavailable {
		t.Fatalf("readyz with docker down: %d", code)
	}
}

func TestDefaultLogger(t *testing.T) {
	h := Handler(Options{Token: token, Inventory: fakeInventory{}, Deploys: &fakeDeploys{}})
	r := httptest.NewRequest("GET", "/v1/inventory", nil)
	r.Header.Set("Authorization", bearer)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
}
