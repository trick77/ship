package spa

import (
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

var built = fstest.MapFS{
	"index.html":           {Data: []byte("<!doctype html>shell")},
	"assets/app-abc.js":    {Data: []byte("console.log(1)")},
	"icon.svg":             {Data: []byte("<svg/>")},
	"site.webmanifest":     {Data: []byte("{}")},
	"sub/nested.txt":       {Data: []byte("n")},
	"sub/Report.HTM":       {Data: []byte("<p>report")},
	"admin.html":           {Data: []byte("<!doctype html>admin")},
	".gitkeep":             {},
	"assets/style-def.css": {Data: []byte("body{}")},
}

var unbuilt = fstest.MapFS{".gitkeep": {}}

// serve GETs path; header is name-value pairs.
func serve(h http.Handler, path string, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestFallbackMode(t *testing.T) {
	h := Handler(built, Options{})
	for _, tt := range []struct {
		path, wantBody, wantCache string
		wantCode                  int
	}{
		{"/", "shell", "no-cache", 200},
		{"/hosts/3/graphs", "shell", "no-cache", 200},
		{"/index.html", "shell", "no-cache", 200},
		{"/assets/app-abc.js", "console.log(1)", "public, max-age=31536000, immutable", 200},
		{"/icon.svg", "<svg/>", "", 200},
		{"/assets/gone-123.js", "", "", 404},
		{"/api", "", "", 404},
		{"/api/v1/typo", "", "", 404},
		{"/sub", "shell", "no-cache", 200},
	} {
		rec := serve(h, tt.path)
		if rec.Code != tt.wantCode {
			t.Errorf("%s: code %d, want %d", tt.path, rec.Code, tt.wantCode)
			continue
		}
		if tt.wantBody != "" && !strings.Contains(rec.Body.String(), tt.wantBody) {
			t.Errorf("%s: body %q", tt.path, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); tt.wantCode == 200 && got != tt.wantCache {
			t.Errorf("%s: Cache-Control %q, want %q", tt.path, got, tt.wantCache)
		}
	}
}

// http.FileServer redirects /docs/index.html to /docs/, which has to serve the page then, behind the gate.
func TestNestedIndex(t *testing.T) {
	dist := fstest.MapFS{
		"index.html":      {Data: []byte("shell")},
		"docs/index.html": {Data: []byte("docs page")},
		"img/a.svg":       {Data: []byte("<svg/>")},
	}
	h := Handler(dist, Options{Routes: func(p string) bool { return p == "/" }})
	if rec := serve(h, "/docs/index.html"); rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "./" {
		t.Errorf("/docs/index.html = %d %v", rec.Code, rec.Header())
	}
	if rec := serve(h, "/docs/"); rec.Code != 200 || rec.Body.String() != "docs page" {
		t.Errorf("/docs/ = %d %q", rec.Code, rec.Body.String())
	}
	for _, p := range []string{"/img/", "/docs//", "//"} {
		if rec := serve(h, p); rec.Code != 404 {
			t.Errorf("%s = %d %q, want 404", p, rec.Code, rec.Body.String())
		}
	}
	gated := Handler(dist, Options{Gate: func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusForbidden)
		return false
	}})
	if rec := serve(gated, "/docs/"); rec.Code != http.StatusForbidden || rec.Body.Len() != 0 {
		t.Errorf("gated /docs/ = %d %q", rec.Code, rec.Body.String())
	}
}

func TestAllowlistMode(t *testing.T) {
	h := Handler(built, Options{
		Routes:    func(p string) bool { return p == "/" || p == "/trends" || strings.HasPrefix(p, "/runs/") },
		APIPrefix: "/rpc/",
	})
	for path, want := range map[string]int{
		"/": 200, "/trends": 200, "/runs/abc": 200, "/typo": 404, "/rpc": 404, "/rpc/x": 404, "/api/x": 404,
		"/icon.svg": 200,
	} {
		if rec := serve(h, path); rec.Code != want {
			t.Errorf("%s: code %d, want %d", path, rec.Code, want)
		}
	}
}

func TestUnbuilt(t *testing.T) {
	if Built(unbuilt) || !Built(built) {
		t.Fatal("Built misreports")
	}
	h := Handler(unbuilt, Options{Routes: func(p string) bool { return p == "/" }})
	rec := serve(h, "/")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "not built") {
		t.Errorf("/ = %d %q", rec.Code, rec.Body.String())
	}
	if rec := serve(h, "/.gitkeep"); rec.Code != 404 {
		t.Errorf("/.gitkeep = %d, want 404 (no file serving without a build)", rec.Code)
	}
	if rec := serve(h, "/other"); rec.Code != 404 {
		t.Errorf("/other = %d", rec.Code)
	}
	custom := Handler(unbuilt, Options{Placeholder: []byte("custom")})
	if rec := serve(custom, "/x"); rec.Body.String() != "custom" {
		t.Errorf("custom placeholder = %q", rec.Body.String())
	}
}

func TestWebmanifestMIME(t *testing.T) {
	if got := mime.TypeByExtension(".webmanifest"); got != "application/manifest+json" {
		t.Errorf("mime = %q", got)
	}
	rec := serve(Handler(built, Options{}), "/site.webmanifest")
	if ct := rec.Header().Get("Content-Type"); ct != "application/manifest+json" {
		t.Errorf("Content-Type = %q", ct)
	}
}

func TestFiles(t *testing.T) {
	h := Files(built, "icon.svg", "missing.png")
	if rec := serve(h, "/icon.svg"); rec.Code != 200 || rec.Header().Get("Cache-Control") != "public, max-age=86400" {
		t.Errorf("icon = %d %v", rec.Code, rec.Header())
	}
	for _, p := range []string{"/index.html", "/missing.png", "/assets/app-abc.js"} {
		if rec := serve(h, p); rec.Code != 404 {
			t.Errorf("%s = %d, want 404", p, rec.Code)
		}
	}
}

func TestShellETag(t *testing.T) {
	h := Handler(built, Options{})
	rec := serve(h, "/hosts/3")
	tag := rec.Header().Get("ETag")
	if rec.Code != 200 || tag == "" || rec.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("shell = %d %v", rec.Code, rec.Header())
	}
	if rec := serve(h, "/", "If-None-Match", tag); rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
		t.Errorf("revalidation = %d %q, want 304", rec.Code, rec.Body.String())
	}
	if rec := serve(h, "/", "If-None-Match", `"stale"`); rec.Code != 200 || !strings.Contains(rec.Body.String(), "shell") {
		t.Errorf("stale tag = %d %q", rec.Code, rec.Body.String())
	}
}

func TestShellValidation(t *testing.T) {
	h := Handler(built, Options{})
	for name, value := range map[string]string{"Range": "bytes=0-3", "If-Match": `"other"`} {
		if rec := serve(h, "/deep", name, value); rec.Code != 200 || rec.Body.String() != "<!doctype html>shell" {
			t.Errorf("%s not ignored: %d %q, want the whole shell", name, rec.Code, rec.Body.String())
		}
	}
}

func TestGate(t *testing.T) {
	h := Handler(built, Options{Gate: func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Cookie") == "" {
			http.Redirect(w, r, "/login", http.StatusFound)
			return false
		}
		return true
	}})
	for _, p := range []string{"/", "/index.html", "/deep/link", "/admin.html", "/sub/Report.HTM"} {
		if rec := serve(h, p); rec.Code != http.StatusFound || rec.Header().Get("Location") != "/login" ||
			rec.Header().Get("ETag") != "" {
			t.Errorf("%s anonymous = %d %v", p, rec.Code, rec.Header())
		}
	}
	// Real files and assets stay reachable: the login page needs them.
	for _, p := range []string{"/icon.svg", "/assets/app-abc.js"} {
		if rec := serve(h, p); rec.Code != 200 {
			t.Errorf("%s = %d", p, rec.Code)
		}
	}
	rec := serve(h, "/deep/link", "Cookie", "s=1")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "shell") {
		t.Errorf("signed in = %d %q", rec.Code, rec.Body.String())
	}
	rec = serve(h, "/admin.html", "Cookie", "s=1")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "admin") {
		t.Errorf("signed-in admin.html = %d %q", rec.Code, rec.Body.String())
	}
}

func TestIndex(t *testing.T) {
	plain := serve(Handler(built, Options{}), "/").Header().Get("ETag")
	h := Handler(built, Options{Index: func(b []byte, r *http.Request) []byte {
		return []byte(strings.Replace(string(b), "shell", "shell base="+r.Header.Get("X-Base"), 1))
	}})
	rec := serve(h, "/x", "X-Base", "/tm")
	tag := rec.Header().Get("ETag")
	if !strings.Contains(rec.Body.String(), "shell base=/tm") || tag == "" || tag == plain {
		t.Fatalf("rewritten = %q, ETag %q (plain %q)", rec.Body.String(), tag, plain)
	}
	rec = serve(h, "/x", "X-Base", "/tm", "If-None-Match", tag)
	if rec.Code != http.StatusNotModified {
		t.Errorf("revalidation = %d, want 304", rec.Code)
	}
	// Another base path is other bytes: the old tag no longer matches.
	rec = serve(h, "/x", "X-Base", "/other", "If-None-Match", tag)
	if rec.Code != 200 {
		t.Errorf("other base = %d, want 200", rec.Code)
	}
}
