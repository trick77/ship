package httpx

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/trick77/ship/kit/logging"
	"github.com/trick77/ship/kit/waittest"
)

func TestWriteJSONAndError(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteError(rec, http.StatusTeapot, "nope")
	if rec.Code != http.StatusTeapot {
		t.Errorf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q", cc)
	}
	if body := strings.TrimSpace(rec.Body.String()); body != `{"error":"nope"}` {
		t.Errorf("body = %s", body)
	}
}

func TestWriteJSONBytes(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteJSON(rec, http.StatusCreated, map[string]string{"a": "<b>"})
	if rec.Code != http.StatusCreated || rec.Body.String() != `{"a":"\u003cb\u003e"}`+"\n" {
		t.Errorf("got %d %q", rec.Code, rec.Body.String())
	}
}

// A value JSON cannot hold is a server bug: a logged 500, not an empty 200.
func TestWriteJSONUnmarshallable(t *testing.T) {
	var logBuf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	defer slog.SetDefault(old)
	rec := httptest.NewRecorder()
	WriteJSON(rec, http.StatusOK, map[string]float64{"x": math.NaN()})
	if rec.Code != http.StatusInternalServerError || rec.Body.String() != `{"error":"internal server error"}`+"\n" {
		t.Errorf("got %d %q", rec.Code, rec.Body.String())
	}
	if l := logBuf.String(); !strings.Contains(l, "level=ERROR") || !strings.Contains(l, "NaN") {
		t.Errorf("log %q", l)
	}
}

func TestTooManyRequests(t *testing.T) {
	rec := httptest.NewRecorder()
	TooManyRequests(rec, 179500*time.Millisecond)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "180" {
		t.Errorf("%d Retry-After %q, want 429 180", rec.Code, rec.Header().Get("Retry-After"))
	}
	if !strings.Contains(rec.Body.String(), `"rate limited"`) {
		t.Errorf("body = %s", rec.Body.String())
	}
}

func TestAccessLog(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var seenID string
	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(_ http.ResponseWriter, r *http.Request) {
		seenID = RequestID(r.Context())
		if len(logging.Bound(r.Context())) == 0 {
			t.Error("request_id not bound to the context")
		}
	})
	failable := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("fail") != "" {
			w.WriteHeader(503)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}
	mux.HandleFunc("/status", failable)
	mux.HandleFunc("/readyz", failable)
	mux.HandleFunc("/probe", failable)
	var records []string
	opts := AccessLogOptions{TrustRequestID: true, Quiet: []string{"/status"},
		OnRecord: func(r *http.Request, _ string, _ int, _ time.Duration) { records = append(records, r.URL.Path) }}
	h := AccessLog(log, opts)(mux)

	do := func(path, id string) (map[string]any, http.Header) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if id != "" {
			req.Header.Set(RequestIDHeader, id)
		}
		m, rec := accessLine(t, h, &logs, req)
		return m, rec.Header()
	}

	l, hdr := do("/ok?code=secret", "proxy-id.1")
	if l["level"] != "DEBUG" || l["msg"] != "http_request" || l["path"] != "/ok" || l["status"] != 200.0 ||
		l["request_id"] != "proxy-id.1" {
		t.Errorf("ok line = %v", l)
	}
	if strings.Contains(logs.String(), "secret") {
		t.Error("query logged")
	}
	if hdr.Get(RequestIDHeader) != "proxy-id.1" || seenID != "proxy-id.1" {
		t.Errorf("request id not passed through: header %q ctx %q", hdr.Get(RequestIDHeader), seenID)
	}
	l, hdr = do("/ok", "bad id\nforged")
	if id, _ := l["request_id"].(string); len(id) != 32 || hdr.Get(RequestIDHeader) != id {
		t.Errorf("malformed id not replaced: %q", id)
	}
	records = nil
	if l, _ = do("/status", ""); l != nil {
		t.Errorf("quiet path logged: %v", l)
	}
	if l, _ = do("/status?fail=1", ""); l["status"] != 503.0 {
		t.Errorf("failing quiet path not logged: %v", l)
	}
	// A probe is Health's to report, on the transition: never logged, not even failing.
	for _, p := range []string{"/readyz", "/readyz?fail=1"} {
		if l, _ = do(p, ""); l != nil {
			t.Errorf("probe %s logged: %v", p, l)
		}
	}
	if !slices.Equal(records, []string{"/status"}) {
		t.Errorf("OnRecord ran for %q, want the failing quiet path only", records)
	}
	// A 404 on a probe path is a caller Health refused, logged like any 404.
	if l, _ = do("/healthz", ""); l["status"] != 404.0 {
		t.Errorf("refused probe not logged: %v", l)
	}
	// ProbePaths replaces the default: a probe mounted elsewhere is silent, /readyz is an ordinary path again.
	opts.ProbePaths = []string{"/probe"}
	h = AccessLog(log, opts)(mux)
	if l, _ = do("/probe?fail=1", ""); l != nil {
		t.Errorf("custom probe logged: %v", l)
	}
	if l, _ = do("/readyz?fail=1", ""); l["status"] != 503.0 {
		t.Errorf("/readyz outside ProbePaths not logged: %v", l)
	}
	_ = AccessLog(nil, AccessLogOptions{})
}

// accessLine runs one request through h and decodes the single JSON line it logged (nil when none).
func accessLine(t *testing.T, h http.Handler, logs *bytes.Buffer, req *http.Request) (map[string]any, *httptest.ResponseRecorder) {
	t.Helper()
	logs.Reset()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if logs.Len() == 0 {
		return nil, rec
	}
	var m map[string]any
	if err := json.Unmarshal(logs.Bytes(), &m); err != nil {
		t.Fatalf("log: %v: %s", err, logs.String())
	}
	return m, rec
}

// A header named like a request id can carry a credential (lens's gateway TOTP rides X-Request-ID): untrusted, it
// must reach neither the log, the response nor the handler's context.
func TestAccessLogUntrustedRequestID(t *testing.T) {
	const secret = "totp-123456"
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var seenID, seenHeader string
	inner := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seenID = RequestID(r.Context())
		seenHeader = r.Header.Get("X-Request-ID")
		for _, a := range logging.Bound(r.Context()) {
			if strings.Contains(a.Value.String(), secret) {
				t.Errorf("secret bound to the context as %s", a.Key)
			}
		}
	})
	for _, opts := range []AccessLogOptions{{}, {RequestIDHeader: "X-Request-ID"}, {NoRequestID: true}} {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.Header.Set("X-Request-ID", secret)
		logs.Reset()
		rec := httptest.NewRecorder()
		AccessLog(log, opts)(inner).ServeHTTP(rec, req)
		if strings.Contains(logs.String(), secret) {
			t.Errorf("%+v: secret logged: %s", opts, logs.String())
		}
		for k, vs := range rec.Header() {
			if slices.ContainsFunc(vs, func(v string) bool { return strings.Contains(v, secret) }) {
				t.Errorf("%+v: secret echoed in %s", opts, k)
			}
		}
		if seenID == secret {
			t.Errorf("%+v: secret bound as the request id", opts)
		}
		if seenHeader != secret {
			t.Errorf("%+v: handler lost the header it validates: %q", opts, seenHeader)
		}
		if opts.NoRequestID {
			if seenID != "" || rec.Header().Get("X-Request-ID") != "" || strings.Contains(logs.String(), "request_id") {
				t.Errorf("NoRequestID still produced an id: ctx %q, header %q, log %s", seenID, rec.Header().Get("X-Request-ID"), logs.String())
			}
		} else if len(seenID) != 32 || rec.Header().Get("X-Request-ID") != seenID {
			t.Errorf("%+v: own id not generated and echoed: ctx %q header %q", opts, seenID, rec.Header().Get("X-Request-ID"))
		}
	}
}

func TestAccessLogFieldsAndHooks(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	type record struct {
		path, ip string
		status   int
		dur      time.Duration
	}
	var records []record
	h := AccessLog(log, AccessLogOptions{
		RequestIDHeader: "X-Trace",
		TrustRequestID:  true,
		ClientIP:        func(r *http.Request) string { return ClientIP(r, 1) },
		Skip:            func(r *http.Request, status int) bool { return r.URL.Path == "/metrics" && status == 200 },
		Attrs:           func(_ *http.Request, status int) []slog.Attr { return []slog.Attr{slog.Bool("odd", status%2 == 1)} },
		OnRecord: func(r *http.Request, ip string, status int, dur time.Duration) {
			records = append(records, record{r.URL.Path, ip, status, dur})
		},
	})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			w.WriteHeader(404)
		}
	}))

	req := httptest.NewRequest(http.MethodPost, "/api?token=hunter2", nil)
	req.Header.Set("X-Trace", "trace-1")
	req.Header.Set("X-Forwarded-For", "6.6.6.6, 203.0.113.9")
	req.Header.Set("User-Agent", "curl/8")
	m, rec := accessLine(t, h, &logs, req)
	want := map[string]any{"request_id": "trace-1", "ip": "203.0.113.9", "method": "POST", "path": "/api",
		"proto": "HTTP/1.1", "status": float64(200), "user_agent": "curl/8", "odd": false, "msg": "http_request"}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %v, want %v (line %v)", k, m[k], v, m)
		}
	}
	if _, ok := m["duration_ms"].(float64); !ok {
		t.Errorf("duration_ms missing: %v", m)
	}
	if strings.Contains(logs.String(), "hunter2") {
		t.Error("query logged")
	}
	if rec.Header().Get("X-Trace") != "trace-1" || rec.Header().Get(RequestIDHeader) != "" {
		t.Errorf("id header = %v", rec.Header())
	}

	if m, _ = accessLine(t, h, &logs, httptest.NewRequest(http.MethodGet, "/metrics", nil)); m != nil {
		t.Errorf("skipped request logged: %v", m)
	}
	if m, _ = accessLine(t, h, &logs, httptest.NewRequest(http.MethodGet, "/missing", nil)); m["status"] != float64(404) {
		t.Errorf("404 line = %v", m)
	}
	if len(records) != 2 || records[0].path != "/api" || records[0].ip != "203.0.113.9" || records[1].status != 404 || records[0].dur <= 0 {
		t.Errorf("OnRecord = %+v, want /api and the 404, not the skipped /metrics", records)
	}
	// Default ClientIP is the TCP peer, never X-Forwarded-For.
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Forwarded-For", "6.6.6.6")
	m, _ = accessLine(t, AccessLog(log, AccessLogOptions{})(http.NotFoundHandler()), &logs, req)
	if m["ip"] != "192.0.2.1" {
		t.Errorf("default ip = %v", m["ip"])
	}
}

func TestChain(t *testing.T) {
	var order []string
	mw := func(name string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				order = append(order, name)
				next.ServeHTTP(w, r)
			})
		}
	}
	h := Chain(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { order = append(order, "h") }), mw("a"), mw("b"))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	if got := strings.Join(order, ","); got != "a,b,h" {
		t.Errorf("order = %s", got)
	}
}

// wantPanic runs f and wants it to panic with exactly want, not an error wrapping it.
func wantPanic(t *testing.T, want any, f func()) {
	t.Helper()
	defer func() {
		t.Helper()
		if r := recover(); r != want {
			t.Errorf("panic = %v, want %v", r, want)
		}
	}()
	f()
}

func TestRecover(t *testing.T) {
	var logs bytes.Buffer
	h := Recover(slog.New(slog.NewTextHandler(&logs, nil)))(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("kaboom")
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "internal server error") {
		t.Errorf("recover = %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(logs.String(), "kaboom") || !strings.Contains(logs.String(), "stack=") {
		t.Errorf("log = %s", logs.String())
	}

	// The handler wrote first: nothing is appended, the panic is logged, and ErrAbortHandler aborts the cut-off
	// response instead of net/http ending it as a complete one.
	logs.Reset()
	wrote := Recover(slog.New(slog.NewTextHandler(&logs, nil)))(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("partial"))
		panic("late")
	}))
	rec = httptest.NewRecorder()
	wantPanic(t, http.ErrAbortHandler, func() { wrote.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil)) })
	if rec.Code != http.StatusAccepted || rec.Body.String() != "partial" {
		t.Errorf("after write = %d %q", rec.Code, rec.Body.String())
	}
	if !strings.Contains(logs.String(), "late") {
		t.Errorf("log = %s", logs.String())
	}

	abort := Recover(nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	wantPanic(t, http.ErrAbortHandler, func() {
		abort.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	})
}

func TestCrossOrigin(t *testing.T) {
	h := CrossOrigin(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	for _, tt := range []struct {
		method, site string
		want         int
	}{
		{http.MethodPost, "cross-site", http.StatusForbidden},
		{http.MethodPost, "same-origin", 204},
		{http.MethodPost, "", 204},
		{http.MethodGet, "cross-site", 204},
	} {
		req := httptest.NewRequest(tt.method, "/", nil)
		if tt.site != "" {
			req.Header.Set("Sec-Fetch-Site", tt.site)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tt.want {
			t.Errorf("%s %q = %d, want %d", tt.method, tt.site, rec.Code, tt.want)
		}
	}
}

func TestSecurityHeaders(t *testing.T) {
	for _, csp := range []string{"", "default-src 'none'"} {
		rec := httptest.NewRecorder()
		SecurityHeaders(csp)(http.NotFoundHandler()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		want := csp
		if want == "" {
			want = DefaultCSP
		}
		if got := rec.Header().Get("Content-Security-Policy"); got != want {
			t.Errorf("CSP = %q, want %q", got, want)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Errorf("headers = %v", rec.Header())
		}
		if rec.Header().Get("Strict-Transport-Security") != "" || rec.Header().Get("X-Robots-Tag") != "" {
			t.Errorf("opt-in headers sent by default: %v", rec.Header())
		}
	}
}

func TestSecurityHeadersWith(t *testing.T) {
	mw := SecurityHeadersWith(SecurityOptions{
		CSP: "default-src 'self'", HTMLOnly: true, COOP: "same-origin", PermissionsPolicy: "camera=()",
		HSTS: 2 * 365 * 24 * time.Hour, HSTSSubdomains: true,
		NoIndex: func(p string) bool { return strings.HasPrefix(p, "/api/") || p == "/healthz" },
	})
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<html>"))
		case "/api/denied":
			w.Header().Set("X-Robots-Tag", "none")
			w.WriteHeader(http.StatusUnauthorized)
		case "/sniffed":
			_, _ = w.Write([]byte("<!doctype html><p>no type set"))
		case "/sniffed-text":
			_, _ = w.Write([]byte(strings.Repeat("plain words ", 50)))
		case "/short-text":
			_, _ = w.Write([]byte("plain words"))
		case "/untyped":
			w.WriteHeader(http.StatusTeapot)
		case "/icon.svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = w.Write([]byte("<svg/>"))
		case "/page.xhtml":
			w.Header().Set("Content-Type", "Application/XHTML+XML; charset=utf-8")
			_, _ = w.Write([]byte("<html/>"))
		case "/photo.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("png"))
		default:
			WriteJSON(w, http.StatusOK, map[string]string{})
		}
	}))
	get := func(p string) http.Header {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		return rec.Header()
	}
	page := get("/")
	if page.Get("Content-Security-Policy") != "default-src 'self'" || page.Get("X-Frame-Options") != "DENY" ||
		page.Get("Cross-Origin-Opener-Policy") != "same-origin" || page.Get("Permissions-Policy") != "camera=()" ||
		page.Get("X-Robots-Tag") != "" {
		t.Errorf("html = %v", page)
	}
	if got := page.Get("Strict-Transport-Security"); got != "max-age=63072000; includeSubDomains" {
		t.Errorf("HSTS = %q", got)
	}
	api := get("/api/x")
	if api.Get("Content-Security-Policy") != "" || api.Get("X-Frame-Options") != "" || api.Get("Permissions-Policy") != "" ||
		api.Get("X-Robots-Tag") != "noindex, nofollow" || api.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("json = %v", api)
	}
	if got := get("/api/denied").Get("X-Robots-Tag"); got != "none" {
		t.Errorf("handler's X-Robots-Tag = %q", got)
	}
	if got := get("/healthz").Get("X-Robots-Tag"); got != "noindex, nofollow" {
		t.Errorf("probe X-Robots-Tag = %q", got)
	}
	// No Content-Type set: a full sniffed head decides; a short one, or nothing to sniff, keeps the page default.
	// SVG and XHTML run script like HTML; a raster image does not.
	for p, html := range map[string]bool{"/sniffed": true, "/sniffed-text": false, "/short-text": true, "/untyped": true,
		"/icon.svg": true, "/page.xhtml": true, "/photo.png": false} {
		if got := get(p).Get("Content-Security-Policy") != ""; got != html {
			t.Errorf("%s: CSP sent %v, want %v", p, got, html)
		}
	}
}

func TestSecurityHeadersWith_whenHSTSBelowASecond_thenPanics(t *testing.T) {
	defer func() {
		if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "HSTS below one second") {
			t.Errorf("recover = %v", r)
		}
	}()
	SecurityHeadersWith(SecurityOptions{HSTS: 63072000}) // seconds meant, nanoseconds given
}

func TestAccessLog_flushAndHijack(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	flushAndHijack(t, "", AccessLog(log, AccessLogOptions{}), Recover(log))
}

func TestSecurityHeadersWith_flushAndHijack(t *testing.T) {
	flushAndHijack(t, DefaultCSP, SecurityHeadersWith(SecurityOptions{HTMLOnly: true}))
}

// flushAndHijack drives both through mws' writers on a real server; pageCSP is what a page flushed empty carries.
func flushAndHijack(t *testing.T, pageCSP string, mws ...func(http.Handler) http.Handler) {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(Chain(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/events":
			// Server-sent events: the client must see the event while the handler still runs.
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: one\n\n"))
			w.(http.Flusher).Flush()
			<-release
		case "/page":
			// A flush before any write sends the header: the hook must have run by then.
			w.Header().Set("Content-Type", "text/html")
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Error(err)
			}
			<-release
		case "/raw":
			conn, buf, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = conn.Close() }()
			_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nhi")
			_ = buf.Flush()
		}
	}), mws...))
	defer srv.Close()
	defer close(release)

	res, err := http.Get(srv.URL + "/events")
	if err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(res.Body).ReadString('\n')
	if err != nil || line != "data: one\n" || res.Header.Get("Content-Security-Policy") != "" {
		t.Errorf("events = %q %v %v", line, err, res.Header)
	}
	_ = res.Body.Close()

	res, err = http.Get(srv.URL + "/page")
	if err != nil {
		t.Fatal(err)
	}
	if res.Header.Get("Content-Security-Policy") != pageCSP {
		t.Errorf("flushed page headers = %v", res.Header)
	}
	_ = res.Body.Close()

	res, err = http.Get(srv.URL + "/raw")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if string(body) != "hi" {
		t.Errorf("hijacked body = %q", body)
	}
}

func TestLocalURL(t *testing.T) {
	for _, tt := range []struct{ addr, path, want string }{
		{":8080", "/healthz", "http://127.0.0.1:8080/healthz"},
		{"0.0.0.0:9000", "healthz", "http://127.0.0.1:9000/healthz"},
		{"[::]:80", "/", "http://127.0.0.1:80/"},
		{"10.0.0.1:81", "/x", "http://10.0.0.1:81/x"},
		{"localhost", "/x", "http://localhost:80/x"},
	} {
		if got := LocalURL(tt.addr, tt.path); got != tt.want {
			t.Errorf("LocalURL(%q, %q) = %q, want %q", tt.addr, tt.path, got, tt.want)
		}
	}
}

func TestHealthcheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
		case "/redirect":
			http.Redirect(w, r, "/ok", http.StatusFound)
		default:
			w.WriteHeader(503)
		}
	}))
	defer srv.Close()
	if got := Healthcheck(srv.URL + "/ok"); got != 0 {
		t.Errorf("Healthcheck(/ok) = %d, want 0", got)
	}
	// The userinfo must not reach the health log.
	withSecret := strings.Replace(srv.URL, "://", "://user:secret@", 1)
	for path, want := range map[string]struct {
		code int
		out  string
	}{
		"/ok":       {0, ""},
		"/redirect": {1, "healthcheck: 302 Found\n"},
		"/down":     {1, "healthcheck: 503 Service Unavailable\n"},
	} {
		var out bytes.Buffer
		if got := healthcheck(withSecret+path, &out); got != want.code {
			t.Errorf("healthcheck(%s) = %d, want %d", path, got, want.code)
		}
		if out.String() != want.out {
			t.Errorf("healthcheck(%s) printed %q, want %q", path, out.String(), want.out)
		}
	}
	var out bytes.Buffer
	if got := healthcheck("http://127.0.0.1:1/", &out); got != 1 {
		t.Errorf("unreachable = %d", got)
	}
	// The dial error's wording is the platform's: only that a reason is printed.
	if !strings.HasPrefix(out.String(), "healthcheck: ") || len(out.String()) <= len("healthcheck: \n") {
		t.Errorf("unreachable printed %q, want the dial error", out.String())
	}
}

// listen binds a port the test keeps: freed and bound again, another process could take it in between.
func listen(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestServe_whenDrainOverruns_thenClosesAndDeadlineExceeded(t *testing.T) {
	l := listen(t)
	entered, returned := make(chan struct{}), make(chan struct{})
	srv := NewServer(l.Addr().String(), http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(entered)
		defer close(returned)
		<-r.Context().Done()
	}))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, srv, func() error { return srv.Serve(l) }, 50*time.Millisecond) }()
	go func() {
		// The port is bound: the request queues until Serve accepts.
		resp, err := http.Get("http://" + l.Addr().String()) //nolint:noctx // ends with the server
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	waittest.Done(t, "handler holds the request", entered)
	cancel()
	if err := waittest.Recv(t, "Serve returned", done); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Serve = %v, want context.DeadlineExceeded on an overrun", err)
	}
	waittest.Done(t, "handler's connection closed on the overrun", returned)
}

func TestServeBindError(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := Serve(context.Background(), NewServer(l.Addr().String(), http.NotFoundHandler()), time.Second); err == nil {
		t.Error("Serve on a taken port = nil")
	}
	err = ServeReady(context.Background(), NewServer(l.Addr().String(), http.NotFoundHandler()), time.Second,
		func(net.Addr) { t.Error("ready called on a taken port") })
	if err == nil {
		t.Error("ServeReady on a taken port = nil")
	}
}

func TestServeReady_whenBound_thenReportsTheAddressItAnswersOn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bound := make(chan net.Addr, 1)
	done := make(chan error, 1)
	srv := NewServer("127.0.0.1:0", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	if srv.ReadHeaderTimeout != 10*time.Second || srv.IdleTimeout != 120*time.Second || srv.WriteTimeout != 0 {
		t.Errorf("timeouts = %+v", srv)
	}
	go func() { done <- ServeReady(ctx, srv, waittest.HangGuard, func(a net.Addr) { bound <- a }) }()
	addr := waittest.Recv(t, "ready called", bound)
	// No polling: the port takes connections from ready on.
	if got := healthcheck("http://"+addr.String()+"/", io.Discard); got != 0 {
		t.Errorf("request right after ready = %d, want 0", got)
	}
	cancel()
	if err := waittest.Recv(t, "ServeReady returned", done); err != nil {
		t.Errorf("ServeReady = %v, want nil on clean shutdown", err)
	}
}

// Without the handler in place by then, the signal ends the test binary.
func TestServeReady_whenSignalledInReady_thenCleanShutdown(t *testing.T) {
	err := ServeReady(context.Background(), NewServer("127.0.0.1:0", http.NotFoundHandler()), waittest.HangGuard,
		func(net.Addr) {
			if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
				t.Error(err)
			}
		})
	if err != nil {
		t.Errorf("ServeReady = %v, want nil", err)
	}
}

func TestServe_whenContextAlreadyEnded_thenCleanShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Serve(ctx, NewServer("127.0.0.1:0", http.NotFoundHandler()), waittest.HangGuard); err != nil {
		t.Errorf("Serve = %v, want nil", err)
	}
}

// AccessLog's line for a response Recover aborted says so, and the abort still reaches net/http.
func TestAccessLogMarksAnAbortedResponse(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	h := Chain(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("partial"))
		panic("late")
	}), AccessLog(log, AccessLogOptions{RoutineLevel: slog.LevelInfo}), Recover(log))
	wantPanic(t, http.ErrAbortHandler, func() {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))
	})
	if !strings.Contains(logs.String(), "msg=http_request") || !strings.Contains(logs.String(), "aborted=true") ||
		!strings.Contains(logs.String(), "status=200") {
		t.Errorf("access line = %s", logs.String())
	}
}

// A panic on its way through is no success: 500 where nothing was sent, what was sent otherwise.
func TestAccessLogPanicIs500(t *testing.T) {
	for _, tt := range []struct {
		name   string
		handle func(http.ResponseWriter)
		panics any
		want   int
	}{
		{"nothing written", func(http.ResponseWriter) {}, "boom", http.StatusInternalServerError},
		{"written", func(w http.ResponseWriter) { w.WriteHeader(http.StatusAccepted) }, "boom", http.StatusAccepted},
		{"hijacked", func(w http.ResponseWriter) { _, _, _ = http.NewResponseController(w).Hijack() }, "boom",
			http.StatusSwitchingProtocols},
		{"aborted", func(http.ResponseWriter) {}, http.ErrAbortHandler, http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			var recorded int
			h := AccessLog(slog.New(slog.NewTextHandler(&logs, nil)), AccessLogOptions{
				RoutineLevel: slog.LevelInfo,
				OnRecord:     func(_ *http.Request, _ string, status int, _ time.Duration) { recorded = status },
			})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				tt.handle(w)
				panic(tt.panics)
			}))
			wantPanic(t, tt.panics, func() {
				h.ServeHTTP(hijackRecorder{httptest.NewRecorder()}, httptest.NewRequest(http.MethodGet, "/x", nil))
			})
			if recorded != tt.want || !strings.Contains(logs.String(), "status="+strconv.Itoa(tt.want)) {
				t.Errorf("recorded %d, want %d, line %s", recorded, tt.want, logs.String())
			}
		})
	}
}

// hijackRecorder is a writer whose connection can be taken.
type hijackRecorder struct{ *httptest.ResponseRecorder }

func (hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) { return nil, nil, nil }

// A panic after the handler took the connection aborts: no 500 goes on a connection that has left HTTP.
func TestRecoverAfterHijackAborts(t *testing.T) {
	rec := hijackRecorder{httptest.NewRecorder()}
	h := Recover(slog.New(slog.NewTextHandler(io.Discard, nil)))(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, _, err := http.NewResponseController(w).Hijack(); err != nil {
			t.Fatal(err)
		}
		panic("late")
	}))
	wantPanic(t, http.ErrAbortHandler, func() { h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil)) })
	if rec.Body.Len() != 0 {
		t.Errorf("an answer went on the hijacked connection: %q", rec.Body.String())
	}
}

// A hijacked connection never got net/http's 200: the line and OnRecord say 101.
func TestAccessLogHijackedIs101(t *testing.T) {
	var logs bytes.Buffer
	var recorded int
	h := AccessLog(slog.New(slog.NewTextHandler(&logs, nil)), AccessLogOptions{
		RoutineLevel: slog.LevelInfo,
		OnRecord:     func(_ *http.Request, _ string, status int, _ time.Duration) { recorded = status },
	})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, _, err := http.NewResponseController(w).Hijack(); err != nil {
			t.Fatal(err)
		}
	}))
	h.ServeHTTP(hijackRecorder{httptest.NewRecorder()}, httptest.NewRequest(http.MethodGet, "/ws", nil))
	if recorded != http.StatusSwitchingProtocols || !strings.Contains(logs.String(), "status=101") {
		t.Errorf("recorded %d, line %s", recorded, logs.String())
	}
}
