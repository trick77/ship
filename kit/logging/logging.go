// Package logging sets up slog once per process: the level from LOG_LEVEL-style config, a text handler by default,
// ECS JSON for services whose container logs are collected, or the Splunk JSON shape for services Splunk ingests. Attrs bound to a context (With) appear on every line logged
// with that context, in either format, so a request id set at the edge reaches every line about that request.
//
// The error key is "err", always: Err builds it, so a search for one key finds every failure.
package logging

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/trick77/ship/kit/version"
)

// Format picks the line shape.
type Format int

const (
	// Text is slog's key=value text, for humans reading a terminal or `docker logs`.
	Text Format = iota
	// Splunk is one JSON object per line, timestamp first, reserved Splunk keys renamed, secrets
	// masked (see SplunkHandler).
	Splunk
	// ECS is one ECS Logging JSON object per line (see ECSHandler), and text on a
	// terminal outside a container. Secrets are masked in both.
	ECS
)

// Options configures Setup. The zero value is info-level text on stderr.
type Options struct {
	// Level is debug, info, warn (warning) or error, any case; empty is info.
	Level string
	// LevelVar names the variable Level came from, so a bad value's error names the thing to go and fix.
	// Defaults to LOG_LEVEL.
	LevelVar string
	Format   Format
	// Writer defaults to os.Stderr.
	Writer io.Writer
	// Service is stamped on every Splunk and ECS line, and required by ECS; ignored by Text.
	Service string
	// Env is stamped on every Splunk line.
	Env string
	// Version is stamped on every ECS line; empty is version.String().
	Version string
	// Redact masks a service's own token shapes with Splunk and ECS, after the package's Redact, which always runs
	// there; nil is none. Text is not masked.
	Redact func(string) string
}

// Setup builds the logger, installs it as slog's default and returns it. Call it before the first log line, or that
// line goes out at the default level and shape.
//
// An unknown level is an error, not a silent fallback to info: a logging knob that quietly does nothing is the bug
// this replaces ("LOG_LEVEL=DEBUG_" behaving like a correct value).
func Setup(o Options) (*slog.Logger, error) {
	lvl, err := ParseLevel(o.Level)
	if err != nil {
		name := o.LevelVar
		if name == "" {
			name = "LOG_LEVEL"
		}
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	w := o.Writer
	if w == nil {
		w = os.Stderr
	}
	var h slog.Handler
	switch o.Format {
	case Text:
		h = contextHandler{inner: slog.NewTextHandler(w, &slog.HandlerOptions{Level: lvl})}
	case Splunk:
		h = NewSplunkHandler(w, lvl, o.Service, o.Env, WithRedact(o.Redact))
	case ECS:
		if o.Service == "" {
			return nil, errors.New("ECS logging needs Options.Service")
		}
		v := o.Version
		if v == "" {
			v = version.String()
		}
		// A container may have a terminal (docker compose run), its log is collected all the same.
		if isTerminal(w) && !inContainer() {
			h = contextHandler{inner: slog.NewTextHandler(w, &slog.HandlerOptions{Level: lvl,
				ReplaceAttr: redactAttr(o.Redact)})}
		} else {
			h = NewECSHandler(w, lvl, o.Service, v, o.Redact)
		}
	default:
		return nil, fmt.Errorf("unknown log format %d", o.Format)
	}
	l := slog.New(h)
	slog.SetDefault(l)
	return l, nil
}

// ErrLevel is the error ParseLevel wraps for a value it does not know.
var ErrLevel = errors.New("not one of debug, info, warn, error")

// ParseLevel reads debug, info, warn/warning or error in any case; empty is info.
func ParseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug, nil
	case "", "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}
	return 0, fmt.Errorf("%q is %w", s, ErrLevel)
}

// Err is the canonical error attr: key "err". A nil error, a typed nil pointer included, yields an empty attr, which
// slog drops.
func Err(err error) slog.Attr {
	if isNil(err) {
		return slog.Attr{}
	}
	return slog.String("err", err.Error())
}

type ctxKey struct{}

// With returns a context whose log lines carry attrs (key-value pairs or slog.Attr, as slog.Logger.Info takes).
// Bound at each boundary (request, queue worker) so call sites do not repeat them. A later binding wins over an
// earlier one with the same key, and a binding over a logger's or call site's top-level attr: the boundary owns its
// fields. Bound attrs stay top level under a logger's WithGroup.
func With(ctx context.Context, attrs ...any) context.Context {
	if len(attrs) == 0 {
		return ctx
	}
	parent := Bound(ctx)
	bound := make([]slog.Attr, 0, len(parent)+len(attrs))
	bound = append(bound, parent...)
	var rec slog.Record
	rec.Add(attrs...)
	rec.Attrs(func(a slog.Attr) bool {
		bound = append(bound, a)
		return true
	})
	return context.WithValue(ctx, ctxKey{}, bound)
}

// Bound returns the attrs a context carries, latest binding last.
func Bound(ctx context.Context) []slog.Attr {
	if ctx == nil {
		return nil
	}
	attrs, _ := ctx.Value(ctxKey{}).([]slog.Attr)
	return attrs
}

// latest drops every bound attr a later binding with the same key overrides, the members of an inline group each on
// its own.
func latest(attrs []slog.Attr) []slog.Attr {
	bound := make([]slog.Attr, 0, len(attrs))
	for _, a := range attrs {
		bound = appendInlined(bound, a)
	}
	last := make(map[string]int, len(bound))
	for i, a := range bound {
		last[a.Key] = i
	}
	out := make([]slog.Attr, 0, len(last))
	for i, a := range bound {
		if last[a.Key] == i {
			out = append(out, a)
		}
	}
	return out
}

// appendInlined appends a, a group with an empty key as its members and an empty attr not at all.
func appendInlined(to []slog.Attr, a slog.Attr) []slog.Attr {
	if a.Key == "" {
		a.Value = a.Value.Resolve()
		if a.Value.Kind() == slog.KindGroup {
			for _, m := range a.Value.Group() {
				to = appendInlined(to, m)
			}
			return to
		}
		if a.Equal(slog.Attr{}) {
			return to
		}
	}
	return append(to, a)
}

// contextHandler adds a context's bound attrs to a wrapped handler's records, top level, the way SplunkHandler writes
// them: request_id stays request_id under WithGroup("db"). The wrapped handler never sees WithGroup or WithAttrs (it
// would prefix the bound attrs too); groups wrap the attrs here instead, and a bound attr wins over a top-level one
// with the same key.
type contextHandler struct {
	inner  slog.Handler
	groups []string    // open groups, outermost first
	attrs  []slog.Attr // WithAttrs, each nested in the groups open when it was added
}

func (h contextHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.inner.Enabled(ctx, l)
}

func (h contextHandler) Handle(ctx context.Context, r slog.Record) error {
	bound := latest(Bound(ctx))
	if len(bound) == 0 && len(h.attrs) == 0 && len(h.groups) == 0 {
		return h.inner.Handle(ctx, r)
	}
	taken := make(map[string]bool, len(bound))
	for _, a := range bound {
		taken[a.Key] = true
	}
	out := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	out.AddAttrs(bound...)
	for _, a := range h.attrs {
		addUntaken(&out, a, taken)
	}
	if len(h.groups) == 0 {
		r.Attrs(func(a slog.Attr) bool {
			addUntaken(&out, a, taken)
			return true
		})
	} else if r.NumAttrs() > 0 {
		attrs := make([]slog.Attr, 0, r.NumAttrs())
		r.Attrs(func(a slog.Attr) bool {
			attrs = append(attrs, a)
			return true
		})
		out.AddAttrs(nest(h.groups, attrs))
	}
	return h.inner.Handle(ctx, out)
}

// addUntaken adds a top-level attr unless a bound one holds its key; an empty-key group is inlined, so its members
// are checked one by one.
func addUntaken(r *slog.Record, a slog.Attr, taken map[string]bool) {
	if a.Key == "" {
		if v := a.Value.Resolve(); v.Kind() == slog.KindGroup {
			for _, m := range v.Group() {
				addUntaken(r, m, taken)
			}
			return
		}
	}
	if !taken[a.Key] {
		r.AddAttrs(a)
	}
}

// nest wraps attrs in groups, outermost first.
func nest(groups []string, attrs []slog.Attr) slog.Attr {
	a := slog.Attr{Key: groups[len(groups)-1], Value: slog.GroupValue(attrs...)}
	for i := len(groups) - 2; i >= 0; i-- {
		a = slog.Attr{Key: groups[i], Value: slog.GroupValue(a)}
	}
	return a
}

func (h contextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	c := h
	if len(h.groups) == 0 {
		c.attrs = append(h.attrs[:len(h.attrs):len(h.attrs)], attrs...)
	} else {
		c.attrs = append(h.attrs[:len(h.attrs):len(h.attrs)], nest(h.groups, attrs))
	}
	return c
}

func (h contextHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	c := h
	c.groups = append(h.groups[:len(h.groups):len(h.groups)], name)
	return c
}
