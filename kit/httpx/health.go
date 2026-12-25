package httpx

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/trick77/ship/kit/logging"
)

// Check is one readiness dependency: a database ping, an upstream that must answer. Name is what the 503 body and
// the log report.
type Check struct {
	Name string
	Run  func(context.Context) error
}

// CheckTimeout bounds one readiness run across all checks: a dependency that hangs must fail the probe, not hold
// it until the orchestrator's own timeout reports something vaguer.
const CheckTimeout = 5 * time.Second

// Health registers the probes on mux.
//
// GET /healthz is liveness: 200 "ok" while the process serves. It checks nothing, because a dependency outage is not
// fixed by a restart, and a liveness probe that fails on one restarts every replica into the same outage.
//
// GET /readyz is readiness: every check in order, 503 at the first failure with the check's name. The error itself
// goes to log.
//
// Both answer only a direct caller on this host: the peer is loopback and the request carries no X-Forwarded-For,
// X-Forwarded-Host, X-Forwarded-Proto, Forwarded, X-Real-IP or Via. Anyone else gets 404, as for a
// path that does not exist. The probes are the orchestrator's, which probes from inside (Healthcheck, an exec probe);
// nobody else needs to know they exist. A proxy in the same network namespace (a sidecar) connects from loopback too,
// its header refuses it; one that sets none of them passes for a direct caller and has to keep both paths to itself.
//
// The log reports transitions, not probes: an orchestrator probes every few seconds, so a line per failing probe
// buries the log for as long as a dependency is down. One warn when a check starts failing (its name and error),
// one info when the probe passes again; the same check failing again stays silent, a different one warns anew.
// AccessLog leaves both paths out (AccessLogOptions.ProbePaths): this log is their record.
func Health(mux *http.ServeMux, log *slog.Logger, checks ...Check) {
	if log == nil {
		log = slog.Default()
	}
	rd := &readiness{checks: checks, log: log}
	mux.HandleFunc("GET /healthz", local(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte("ok\n"))
	}))
	mux.HandleFunc("GET /readyz", local(rd.serve))
}

// local serves h to a direct caller on this host only, 404 to anyone else (see Health).
func local(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !isLocal(r) {
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}
}

// proxyHeaders, in canonical form, are what a proxy adds to a request it passes on.
var proxyHeaders = []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "Forwarded", "X-Real-Ip", "Via"}

// isLocal: the TCP peer is loopback and nothing says a proxy forwarded the request. A proxy's header only ever
// refuses, so a caller cannot add one to get in.
func isLocal(r *http.Request) bool {
	for _, h := range proxyHeaders {
		if _, ok := r.Header[h]; ok {
			return false
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

// readiness runs the checks for /readyz and remembers the last state for the transition log.
type readiness struct {
	checks []Check
	log    *slog.Logger

	mu      sync.Mutex
	down    bool   // the last logged transition was a failure
	failing string // the check it named
}

func (rd *readiness) serve(w http.ResponseWriter, r *http.Request) {
	// Not the client's cancel: a prober whose timeout is below CheckTimeout would cut a hanging check short every
	// time, and the log would never name it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), CheckTimeout)
	defer cancel()
	var (
		check string
		err   error
	)
	for _, c := range rd.checks {
		if err = c.Run(ctx); err != nil {
			check = c.Name
			break
		}
	}
	rd.transition(ctx, check, err)
	if err != nil {
		WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "check": check})
		return
	}
	WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// transition logs a change of state. A nil err is ready.
func (rd *readiness) transition(ctx context.Context, check string, err error) {
	rd.mu.Lock()
	defer rd.mu.Unlock()
	switch {
	case err != nil && (!rd.down || check != rd.failing):
		rd.log.WarnContext(ctx, "readiness check failed", "check", check, logging.Err(err))
	case err == nil && rd.down:
		rd.log.InfoContext(ctx, "readiness restored", "check", rd.failing)
	}
	rd.down, rd.failing = err != nil, check
}
