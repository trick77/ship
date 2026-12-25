package logging

import (
	"bytes"
	"context"
	"encoding"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"reflect"
	"regexp"
	"sync"
	"time"
)

// Field names Splunk treats as built-in input metadata are renamed to splunk_<key> rather than dropped: as JSON keys
// Splunk silently overwrites them with the forwarder's (source, host, index, sourcetype, time/_time/_raw) or
// double-extracts them (event).
var splunkReserved = map[string]bool{
	"source": true, "sourcetype": true, "host": true, "index": true,
	"time": true, "_time": true, "_raw": true, "event": true,
}

// Keys the handler writes itself; an attr with one of these names would collide, so it is renamed the same way.
var ownKeys = map[string]bool{
	"timestamp": true, "msg": true, "log_level": true, "service": true, "env": true,
}

// SplunkHandler writes one JSON object per line: timestamp, msg, log_level, service, env, then the context's bound
// attrs, the handler's own and the record's. Groups, WithGroup's and slog.Group values alike, flatten to dotted keys
// (a group with an empty key inlines, an empty group is dropped). Secrets are masked (Redact), in the strings of lists
// and objects too; a []byte attr is written as text, but one inside another value stays base64, unmasked. Safe for
// concurrent use.
type SplunkHandler struct {
	mu      *sync.Mutex
	w       io.Writer
	level   slog.Leveler
	service string
	env     string
	now     func() time.Time
	redact  func(string) string
	attrs   []slog.Attr
	group   string
}

// SplunkOption tunes a SplunkHandler.
type SplunkOption func(*SplunkHandler)

// WithClock injects the timestamp source for records without one; tests pin it.
func WithClock(now func() time.Time) SplunkOption { return func(h *SplunkHandler) { h.now = now } }

// WithRedact runs redact over every string after Redact, for a service's own token shapes; nil is none.
func WithRedact(redact func(string) string) SplunkOption {
	return func(h *SplunkHandler) { h.redact = redactor(redact) }
}

// NewSplunkHandler writes to w at level, stamping service and env on every line.
func NewSplunkHandler(w io.Writer, level slog.Leveler, service, env string, opts ...SplunkOption) *SplunkHandler {
	h := &SplunkHandler{mu: &sync.Mutex{}, w: w, level: level, service: service, env: env, now: time.Now, redact: Redact}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Enabled reports whether l is at or above the handler's level.
func (h *SplunkHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level.Level() }

// WithAttrs returns a handler that adds attrs to every line.
func (h *SplunkHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	c := *h
	c.attrs = appendGrouped(h.attrs, h.group, attrs)
	return &c
}

// appendGrouped returns have plus attrs, as one group under the dotted group name when one is open: eachField
// flattens it like any group value.
func appendGrouped(have []slog.Attr, group string, attrs []slog.Attr) []slog.Attr {
	out := append([]slog.Attr(nil), have...)
	if group == "" {
		return append(out, attrs...)
	}
	return append(out, slog.Attr{Key: group, Value: slog.GroupValue(attrs...)})
}

// WithGroup returns a handler that prefixes later keys with name.
func (h *SplunkHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	c := *h
	c.group = qualifyKey(h.group, name)
	return &c
}

// qualifyKey flattens a group into dotted keys: Splunk fields are flat, and a nested object hides a field from the
// extractor.
func qualifyKey(group, key string) string {
	if group == "" {
		return key
	}
	return group + "." + key
}

func levelName(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return "error"
	case l >= slog.LevelWarn:
		return "warning"
	case l >= slog.LevelInfo:
		return "info"
	default:
		return "debug"
	}
}

// Handle renders one line. Key order is deliberate: Splunk's timestamp search only looks 128 chars into the event
// and falls back to index time when it misses, so timestamp comes first, before any bound field.
func (h *SplunkHandler) Handle(ctx context.Context, r slog.Record) error {
	var buf bytes.Buffer
	buf.WriteByte('{')
	ts := r.Time
	if ts.IsZero() {
		ts = h.now()
	}
	writeField(&buf, "timestamp", ts.UTC().Format("2006-01-02T15:04:05.000000Z"), true)
	writeField(&buf, "msg", h.redact(r.Message), false)
	writeField(&buf, "log_level", levelName(r.Level), false)
	writeField(&buf, "service", h.service, false)
	writeField(&buf, "env", h.env, false)

	seen := map[string]bool{}
	eachField(ctx, h.attrs, h.group, r, func(key string, v slog.Value) {
		key = h.redact(key)
		if splunkReserved[key] || ownKeys[key] {
			key = "splunk_" + key
		}
		if seen[key] {
			return
		}
		seen[key] = true
		writeField(&buf, key, maskedValue(v, h.redact), false)
	})
	buf.WriteString("}\n")

	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := h.w.Write(buf.Bytes())
	return err
}

// maskedValue is v for json.Marshal, masked. A panicking Error or MarshalJSON becomes text, as in slog's own handlers,
// rather than a panic out of the log call.
func maskedValue(v slog.Value, mask func(string) string) (out any) {
	defer func() {
		if p := recover(); p != nil {
			out = mask(fmt.Sprintf("!PANIC: %v", p))
		}
	}()
	return maskValue(attrValue(v), mask)
}

// jsonString is a string in valid JSON, a key or a value.
var jsonString = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// maskValue masks what attrValue returned: text as it is, any other value in the strings of its JSON, each decoded
// first, for an escape inside a secret hides it from the patterns.
func maskValue(v any, mask func(string) string) any {
	switch t := v.(type) {
	case nil, bool, int64, uint64, float64:
		return v
	case string:
		return mask(t)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return mask(err.Error())
	}
	return json.RawMessage(jsonString.ReplaceAllFunc(b, func(quoted []byte) []byte {
		var s string
		if json.Unmarshal(quoted, &s) != nil {
			return quoted
		}
		masked := mask(s)
		if masked == s {
			return quoted
		}
		out, _ := json.Marshal(masked)
		return out
	}))
}

// eachField calls f for every attr of a line, flattened to dotted keys and resolved: the context's bound attrs first,
// latest binding winning, then the handler's, then the record's under group. The first of a key counts, so a record
// attr never overrides a bound one: the boundary owns its fields.
func eachField(ctx context.Context, attrs []slog.Attr, group string, r slog.Record, f func(key string, v slog.Value)) {
	var walk func(prefix string, a slog.Attr)
	walk = func(prefix string, a slog.Attr) {
		a.Value = a.Value.Resolve()
		if a.Equal(slog.Attr{}) {
			return
		}
		if a.Value.Kind() == slog.KindGroup {
			// Empty key inlines the members under the same prefix; an empty group writes nothing.
			p := prefix
			if a.Key != "" {
				p = qualifyKey(prefix, a.Key)
			}
			for _, m := range a.Value.Group() {
				walk(p, m)
			}
			return
		}
		f(qualifyKey(prefix, a.Key), a.Value)
	}
	for _, a := range latest(Bound(ctx)) {
		walk("", a)
	}
	for _, a := range attrs {
		walk("", a)
	}
	r.Attrs(func(a slog.Attr) bool {
		walk(group, a)
		return true
	})
}

func writeField(buf *bytes.Buffer, key string, v any, first bool) {
	if !first {
		buf.WriteByte(',')
	}
	k, _ := json.Marshal(key)
	buf.Write(k)
	buf.WriteByte(':')
	b, err := json.Marshal(v)
	if err != nil {
		b, _ = json.Marshal(err.Error())
	}
	buf.Write(b)
}

// attrValue turns a slog value into what json.Marshal renders the way the format wants: durations as their string,
// errors and bytes as text, times in UTC, a nil pointer as null. Groups never get here: Handle flattens them.
func attrValue(v slog.Value) any {
	switch v.Kind() {
	case slog.KindString:
		return v.String()
	case slog.KindInt64:
		return v.Int64()
	case slog.KindUint64:
		return v.Uint64()
	case slog.KindFloat64:
		// JSON has no number for these.
		if f := v.Float64(); math.IsNaN(f) || math.IsInf(f, 0) {
			return v.String()
		}
		return v.Float64()
	case slog.KindBool:
		return v.Bool()
	case slog.KindDuration:
		return v.Duration().String()
	case slog.KindTime:
		return v.Time().UTC().Format(time.RFC3339Nano)
	default:
		a := v.Any()
		if isNil(a) {
			return nil
		}
		if err, ok := a.(error); ok {
			return err.Error()
		}
		if isBase64(a) {
			return anyText(a)
		}
		return a
	}
}

// isBase64 reports whether json renders a as base64, which hides a secret from the patterns: bytes without a JSON or
// text form of their own. nil bytes are null.
func isBase64(a any) bool {
	switch a.(type) {
	case json.Marshaler, encoding.TextMarshaler:
		return false
	}
	rv := reflect.ValueOf(a)
	return rv.Kind() == reflect.Slice && rv.Type().Elem().Kind() == reflect.Uint8 && !rv.IsNil()
}

// isNil reports whether a is nil or a nil pointer, whose Error or String method would mostly panic.
func isNil(a any) bool {
	rv := reflect.ValueOf(a)
	return !rv.IsValid() || rv.Kind() == reflect.Pointer && rv.IsNil()
}
