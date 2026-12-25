package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestAllowFrom(t *testing.T) {
	list := []netip.Prefix{netip.MustParsePrefix("203.0.113.9/32"), netip.MustParsePrefix("2001:db8::/64")}
	for _, tc := range []struct {
		name  string
		allow []netip.Prefix
		xff   []string
		auth  string
		want  int
	}{
		{"no list", nil, []string{"198.51.100.1"}, bearer, http.StatusOK},
		{"listed v4", list, []string{"203.0.113.9"}, bearer, http.StatusOK},
		{"listed v4, mapped", list, []string{"::ffff:203.0.113.9"}, bearer, http.StatusOK},
		{"listed v6 network", list, []string{"2001:db8::77"}, bearer, http.StatusOK},
		{"listed, wrong token", list, []string{"203.0.113.9"}, "Bearer nope", http.StatusUnauthorized},
		{"not listed", list, []string{"198.51.100.1"}, bearer, http.StatusForbidden},
		{"not listed, no token", list, []string{"198.51.100.1"}, "", http.StatusForbidden},
		// The caller's own header stands left of the address the proxy appends.
		{"forged header", list, []string{"203.0.113.9, 198.51.100.1"}, bearer, http.StatusForbidden},
		{"forged header, own line", list, []string{"203.0.113.9", "198.51.100.1"}, bearer, http.StatusForbidden},
		{"no address", list, []string{"unknown"}, bearer, http.StatusForbidden},
		{"no proxy, peer not listed", list, nil, bearer, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := Handler(Options{Token: token, Inventory: targets(), Deploys: &fakeDeploys{}, AllowFrom: tc.allow})
			r := httptest.NewRequest("GET", "/v1/inventory", nil)
			for _, v := range tc.xff {
				r.Header.Add("X-Forwarded-For", v)
			}
			if tc.auth != "" {
				r.Header.Set("Authorization", tc.auth)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("status %d, want %d: %s", w.Code, tc.want, w.Body)
			}
		})
	}
}

func TestAllowFromEveryRoute(t *testing.T) {
	d := &fakeDeploys{}
	h := Handler(Options{Token: token, Inventory: targets(), Deploys: d,
		AllowFrom: []netip.Prefix{netip.MustParsePrefix("203.0.113.9/32")}, Ready: func(context.Context) error { return nil }})
	for _, route := range []string{"GET /v1/inventory", "POST /v1/deploys", "GET /v1/deploys/d1"} {
		method, path, _ := strings.Cut(route, " ")
		r := httptest.NewRequest(method, path, strings.NewReader(`{"project":"web","service":"app"}`))
		r.Header.Set("Authorization", bearer)
		r.Header.Set("X-Forwarded-For", "198.51.100.1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s: status %d", route, w.Code)
		}
	}
	if len(d.starts) != 0 {
		t.Errorf("started %v", d.starts)
	}
	// The container's own healthcheck is not on the list and must pass.
	r := httptest.NewRequest("GET", "/healthz", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("healthz: status %d", w.Code)
	}
}
