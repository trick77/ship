// Package api is the agent's HTTP API: the host's inventory, starting a deploy and its status, behind one bearer
// token.
package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"time"

	"github.com/trick77/ship/agent/internal/deploy"
	"github.com/trick77/ship/agent/internal/inventory"
	"github.com/trick77/ship/kit/httpx"
	"github.com/trick77/ship/kit/secret"
	"github.com/trick77/ship/kit/version"
)

// Inventory lists the host's compose services; inventory.Reader implements it.
type Inventory interface {
	List(ctx context.Context) ([]inventory.Target, error)
}

// Deploys starts and reports runs; *deploy.Runner implements it.
type Deploys interface {
	Start(ctx context.Context, req deploy.Request) (deploy.Deploy, error)
	Get(id string) (deploy.Deploy, bool)
	Last(project, service string) (deploy.Deploy, bool)
}

// Options configure Handler.
type Options struct {
	Token     string // the bearer token every API route wants
	Host      string // the host's name, echoed in the inventory
	Inventory Inventory
	Deploys   Deploys
	Log       *slog.Logger // nil → slog.Default()
	// AllowFrom names the callers let in, by the address the proxy saw; empty → everyone.
	AllowFrom []netip.Prefix
	// Ready is the readiness check behind /readyz; nil mounts no probes.
	Ready func(context.Context) error
}

const (
	requestLimit = 4 << 10
	bodyLimit    = 64 << 10
	// trustedHops is the one proxy in front of the agent: Traefik.
	trustedHops = 1
)

type server struct{ o Options }

// Handler serves the API.
func Handler(o Options) http.Handler {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	s := &server{o: o}
	mux := http.NewServeMux()
	mux.Handle("GET /v1/inventory", s.auth(s.inventory))
	mux.Handle("POST /v1/deploys", s.auth(s.start))
	mux.Handle("GET /v1/deploys/{id}", s.auth(s.get))
	if o.Ready != nil {
		httpx.Health(mux, o.Log, httpx.Check{Name: "docker", Run: o.Ready})
	}
	return httpx.Chain(mux,
		httpx.AccessLog(o.Log, httpx.AccessLogOptions{
			ClientIP: func(r *http.Request) string { return httpx.ClientIP(r, trustedHops) },
		}),
		httpx.Recover(o.Log),
		httpx.MaxBody(bodyLimit),
	)
}

func (s *server) auth(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Before the token: a refused address learns nothing about it.
		if !s.allowed(r) {
			httpx.WriteError(w, http.StatusForbidden, "address not allowed")
			return
		}
		got, ok := httpx.Bearer(r)
		if !ok || !secret.Match(got, s.o.Token) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			httpx.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		h(w, r)
	})
}

// allowed: no list, or the caller's address is on it. An address that cannot be read is refused.
func (s *server) allowed(r *http.Request) bool {
	if len(s.o.AllowFrom) == 0 {
		return true
	}
	ip, err := netip.ParseAddr(httpx.ClientIP(r, trustedHops))
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	return slices.ContainsFunc(s.o.AllowFrom, func(p netip.Prefix) bool { return p.Contains(ip) })
}

type lastDeploy struct {
	ID      string       `json:"id"`
	State   deploy.State `json:"state"`
	EndedAt *time.Time   `json:"ended_at,omitempty"`
}

type target struct {
	inventory.Target
	LastDeploy *lastDeploy `json:"last_deploy,omitempty"`
}

type inventoryResponse struct {
	Version string   `json:"version"`
	Host    string   `json:"host"`
	Targets []target `json:"targets"`
}

func (s *server) inventory(w http.ResponseWriter, r *http.Request) {
	ts, err := s.o.Inventory.List(r.Context())
	if err != nil {
		httpx.ServerError(w, r, err, "inventory failed")
		return
	}
	resp := inventoryResponse{Version: version.String(), Host: s.o.Host, Targets: make([]target, 0, len(ts))}
	for _, t := range ts {
		out := target{Target: t}
		if d, ok := s.o.Deploys.Last(t.Project, t.Service); ok {
			out.LastDeploy = &lastDeploy{ID: d.ID, State: d.State, EndedAt: d.EndedAt}
		}
		resp.Targets = append(resp.Targets, out)
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

type startRequest struct {
	Project       string `json:"project"`
	Service       string `json:"service"`
	ExpectVersion string `json:"expect_version"`
	RequestID     string `json:"request_id"`
}

const requestIDLimit = 128

// validRequestID: empty, or at most requestIDLimit bytes of printable ASCII without spaces.
func validRequestID(id string) bool {
	if len(id) > requestIDLimit {
		return false
	}
	for i := range len(id) {
		if id[i] <= ' ' || id[i] > '~' {
			return false
		}
	}
	return true
}

func (s *server) start(w http.ResponseWriter, r *http.Request) {
	var req startRequest
	if !httpx.DecodeJSON(w, r, &req, requestLimit) {
		return
	}
	if req.Project == "" || req.Service == "" {
		httpx.WriteError(w, http.StatusBadRequest, "project and service are required")
		return
	}
	if !validRequestID(req.RequestID) {
		httpx.WriteError(w, http.StatusBadRequest, "request_id must be at most 128 bytes of printable ASCII without spaces")
		return
	}
	d, err := s.o.Deploys.Start(r.Context(), deploy.Request{
		Project: req.Project, Service: req.Service, ExpectVersion: req.ExpectVersion, RequestID: req.RequestID,
		By: httpx.ClientIP(r, trustedHops),
	})
	if nd, ok := errors.AsType[*deploy.NotDeployableError](err); ok {
		httpx.WriteJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "not deployable", "reason": nd.Reason})
		return
	}
	switch {
	case err == nil && d.Replayed:
		httpx.WriteJSON(w, http.StatusOK, d)
	case err == nil:
		httpx.WriteJSON(w, http.StatusAccepted, d)
	case errors.Is(err, deploy.ErrUnknown):
		httpx.WriteError(w, http.StatusNotFound, "no such service")
	case errors.Is(err, deploy.ErrRequestReused):
		httpx.WriteError(w, http.StatusConflict, "request_id was used for another target")
	case errors.Is(err, deploy.ErrBusy):
		httpx.WriteError(w, http.StatusConflict, "a deploy of this project is in progress")
	default:
		httpx.ServerError(w, r, err, "deploy failed to start")
	}
}

func (s *server) get(w http.ResponseWriter, r *http.Request) {
	d, ok := s.o.Deploys.Get(r.PathValue("id"))
	if !ok {
		httpx.WriteError(w, http.StatusNotFound, "no such deploy")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, d)
}
