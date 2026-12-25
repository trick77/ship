package logging

import (
	"bytes"
	"context"
	"encoding"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"path"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ecsVersion is the ECS version the lines follow, the one Elastic's own ECS loggers write.
const ecsVersion = "1.6.0"

// maxLine is the longest line, newline included: Docker cuts a longer one into pieces that are no JSON any more.
const maxLine = 16 << 10

// maxStack is the most a line keeps of a stack trace, and so of any value.
const maxStack = 6 << 10

// maxKey is the longest label key, a number against duplicates not counted.
const maxKey = 128

// badKey names a label without a key, slog's own name for a value logged without one.
const badKey = "!BADKEY"

// ecsNames are the attrs with an ECS field of their own, read at the top level only (a grouped "db.err" is a label).
// Names sharing a field: the first one on the line takes it, a later one stays a label.
var ecsNames = map[string]string{
	"err": "error.message", "error": "error.message", "panic": "error.message",
	"stack":      "error.stack_trace",
	"area":       "log.logger",
	"request_id": "trace.id", "run_id": "trace.id",
	"ip":   "client.ip",
	"user": "user.name",
}

// ecsOrder is the order the ECS fields follow the fixed ones in; labels come last.
var ecsOrder = []string{"log.logger", "error.message", "trace.id", "client.ip", "user.name", "error.stack_trace"}

// labelKey replaces what ECS does not allow in a label's key.
var labelKey = strings.NewReplacer(".", "_", "*", "_", `\`, "_")

// ECSHandler writes one ECS Logging JSON object per line (https://www.elastic.co/docs/reference/ecs/logging/intro):
// @timestamp, log.level, message, ecs.version, service.name, service.version, then the attrs ecsNames maps, the
// source position from warn up, and every other attr under labels. Groups flatten to group_key. A time.Duration is
// written in milliseconds under key_ms, so it can be compared. Secrets are masked (Redact), and a line never exceeds
// maxLine: long values are cut first, then labels dropped from the end, and labels.truncated says so. Safe for
// concurrent use.
type ECSHandler struct {
	mu      *sync.Mutex
	w       io.Writer
	level   slog.Leveler
	service string
	version string
	redact  func(string) string
	attrs   []slog.Attr
	group   string
}

// NewECSHandler writes to w at level, stamping service and version on every line. redact runs over every string after
// Redact, for a service's own token shapes; nil is none.
func NewECSHandler(w io.Writer, level slog.Leveler, service, version string, redact func(string) string) *ECSHandler {
	return &ECSHandler{mu: &sync.Mutex{}, w: w, level: level, service: service, version: version, redact: masker(redact)}
}

// redactor is Redact, then own when there is one.
func redactor(own func(string) string) func(string) string {
	if own == nil {
		return Redact
	}
	return func(s string) string { return own(Redact(s)) }
}

// masker is redactor for a line of limited length.
func masker(own func(string) string) func(string) string {
	mask := redactor(own)
	return func(s string) string {
		// Masking costs about 60 ms per MB, and a line's worth is mostly more than render keeps of any value.
		if len(s) > maxLine {
			head := s[:maxLine]
			// The last word may be half a secret, which no pattern knows any more.
			if i := strings.LastIndexAny(head, " \t\r\n"); i > maxLine/2 {
				head = head[:i]
			}
			// Still too long for render, which cuts it and says so. Shorter, and the rest of s would be lost unmarked.
			if head = mask(head); len(head) > maxStack {
				return head
			}
		}
		return mask(s)
	}
}

// Enabled reports whether l is at or above the handler's level.
func (h *ECSHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level.Level() }

// WithAttrs returns a handler that adds attrs to every line.
func (h *ECSHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	c := *h
	c.attrs = appendGrouped(h.attrs, h.group, attrs)
	return &c
}

// WithGroup returns a handler that prefixes later keys with name.
func (h *ECSHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	c := *h
	c.group = qualifyKey(h.group, name)
	return &c
}

type field struct {
	key string
	val any
}

// ecsLine is a record sorted into its fields, before any cutting.
type ecsLine struct {
	head   []field
	ecs    map[string]any
	origin []field
	labels []field
	// dropped is set once labels were left out: what follows could not fit the line anyway.
	dropped bool
}

// Handle renders one line.
func (h *ECSHandler) Handle(ctx context.Context, r slog.Record) error {
	l := h.line(ctx, r)
	b := l.render(4<<10, maxStack, false)
	// Too long: shorter values, the stack trace first to go, then fewer labels.
	for _, c := range []struct{ val, stack int }{{1 << 10, 2 << 10}, {256, 0}} {
		if len(b) > maxLine {
			b = l.render(c.val, c.stack, true)
		}
	}
	for len(b) > maxLine && len(l.labels) > 0 {
		l.labels = l.labels[:len(l.labels)/2]
		b = l.render(256, 0, true)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := h.w.Write(b)
	return err
}

func (h *ECSHandler) line(ctx context.Context, r slog.Record) *ecsLine {
	ts := r.Time
	if ts.IsZero() {
		ts = time.Now()
	}
	level := levelName(r.Level)
	if level == "warning" {
		level = "warn"
	}
	l := &ecsLine{ecs: map[string]any{}, head: []field{
		{"@timestamp", ts.UTC().Format("2006-01-02T15:04:05.000000Z")},
		{"log.level", level},
		{"message", h.redact(r.Message)},
		{"ecs.version", ecsVersion},
		{"service.name", h.service},
	}}
	if h.version != "" {
		l.head = append(l.head, field{"service.version", h.version})
	}
	seen := map[string]bool{}                  // attr keys
	used := map[string]bool{"truncated": true} // label keys; render writes truncated itself
	keys := 0
	eachField(ctx, h.attrs, h.group, r, func(key string, v slog.Value) {
		name, mapped := ecsNames[key]
		mapped = mapped && l.ecs[name] == nil
		if !mapped && keys > maxLine {
			l.dropped = true
			return
		}
		v = deref(v)
		val := ecsValue(v)
		if val == nil || seen[key] {
			return
		}
		seen[key] = true
		if s, ok := val.(string); ok {
			val = h.redact(s)
		}
		if mapped {
			text, ok := val.(string)
			if !ok {
				text = v.String()
			}
			if name != "client.ip" || isIP(text) {
				l.ecs[name] = text
				return
			}
			if text == "" {
				return
			}
		}
		if v.Kind() == slog.KindDuration && !strings.HasSuffix(key, "_ms") {
			key += "_ms"
		}
		key = labelKey.Replace(h.redact(key))
		if len(key) > maxKey {
			key = strings.ToValidUTF8(key[:maxKey], "")
		}
		if key == "" {
			key = badKey
		}
		// db.err and db_err are two attrs: the later one gets a number rather than lost.
		name = key
		for n := 2; used[name]; n++ {
			name = key + "_" + strconv.Itoa(n)
		}
		used[name] = true
		keys += len(name)
		l.labels = append(l.labels, field{name, val})
	})
	if r.Level >= slog.LevelWarn && r.PC != 0 {
		f, _ := runtime.CallersFrames([]uintptr{r.PC}).Next()
		// The file with its package's directory: enough to find it, without the build machine's path.
		name := path.Join(path.Base(path.Dir(f.File)), path.Base(f.File))
		l.origin = []field{{"log.origin.file.name", name}, {"log.origin.file.line", f.Line}}
	}
	return l
}

// render writes the line with every string cut to val bytes and the stack trace to stack (0 leaves it out).
// truncated marks it as cut even if no value is, a label dropped before.
func (l *ecsLine) render(val, stack int, truncated bool) []byte {
	truncated = truncated || l.dropped
	cut := func(v any, limit int) any {
		if s, ok := v.(string); ok && len(s) > limit {
			truncated = true
			return strings.ToValidUTF8(s[:limit], "")
		}
		return v
	}
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, f := range l.head {
		writeField(&buf, f.key, cut(f.val, val), i == 0)
	}
	for _, name := range ecsOrder {
		limit := val
		if name == "error.stack_trace" {
			limit = stack
		}
		if v := l.ecs[name]; v != nil {
			if v = cut(v, limit); v != "" || limit > 0 {
				writeField(&buf, name, v, false)
			}
		}
	}
	for _, f := range l.origin {
		writeField(&buf, f.key, f.val, false)
	}
	var labels bytes.Buffer
	for i, f := range l.labels {
		writeField(&labels, f.key, cut(f.val, val), i == 0)
	}
	if truncated {
		writeField(&labels, "truncated", true, labels.Len() == 0)
	}
	if labels.Len() > 0 {
		buf.WriteString(`,"labels":{`)
		buf.Write(labels.Bytes())
		buf.WriteByte('}')
	}
	buf.WriteString("}\n")
	return buf.Bytes()
}

// isIP reports whether s fits client.ip: Elasticsearch rejects the whole document over anything but an address, one
// with a zone (fe80::1%eth0) included. An ip that does not fit stays a label.
func isIP(s string) bool {
	a, err := netip.ParseAddr(s)
	return err == nil && a.Zone() == ""
}

// ecsValue is an attr's value: a number, a bool or text, for ECS takes no objects or lists in a label. nil, a nil error
// among them, leaves the attr out.
func ecsValue(v slog.Value) any {
	switch v.Kind() {
	case slog.KindDuration:
		return float64(v.Duration().Microseconds()) / 1000
	case slog.KindInt64, slog.KindUint64, slog.KindFloat64, slog.KindBool, slog.KindTime:
		return attrValue(v)
	case slog.KindAny:
		a := v.Any()
		if isNil(a) {
			return nil
		}
		return anyText(a)
	}
	return v.String()
}

// deref is the value behind an optional *string, *int and the like: fmt prints where it lies, not what it says. These
// types only: a service's own type may hide its content (LogValue, Format), which unwrapping would undo.
func deref(v slog.Value) slog.Value {
	if v.Kind() != slog.KindAny {
		return v
	}
	switch p := v.Any().(type) {
	case *string:
		return valueAt(p, v)
	case *bool:
		return valueAt(p, v)
	case *int:
		return valueAt(p, v)
	case *int32:
		return valueAt(p, v)
	case *int64:
		return valueAt(p, v)
	case *float64:
		return valueAt(p, v)
	case *time.Duration:
		return valueAt(p, v)
	}
	return v
}

// valueAt is what p points to, v if it is nil.
func valueAt[T any](p *T, v slog.Value) slog.Value {
	if p == nil {
		return v
	}
	return slog.AnyValue(*p)
}

// anyText is a as slog's text handler prints it: plain text, so Redact sees a secret as it was written, and errors or
// Stringers inside a list keep their text. fmt catches a panicking String or Error by itself.
func anyText(a any) (s string) {
	switch t := a.(type) {
	case error, fmt.Stringer:
		return fmt.Sprintf("%+v", a)
	case encoding.TextMarshaler:
		defer func() {
			if p := recover(); p != nil {
				s = fmt.Sprintf("!PANIC: %v", p)
			}
		}()
		if b, err := t.MarshalText(); err == nil {
			return string(b)
		}
	}
	if rv := reflect.ValueOf(a); rv.Kind() == reflect.Slice && rv.Type().Elem().Kind() == reflect.Uint8 {
		return string(rv.Bytes())
	}
	return fmt.Sprintf("%+v", a)
}

// redactAttr is a text handler's ReplaceAttr that masks every key and value with redactor(own), whole: a terminal has
// no line limit. slog does not show it a group's name.
func redactAttr(own func(string) string) func([]string, slog.Attr) slog.Attr {
	mask := redactor(own)
	return func(_ []string, a slog.Attr) slog.Attr {
		a.Key = mask(a.Key)
		if _, ok := a.Value.Any().(slog.Level); ok {
			return a
		}
		a.Value = deref(a.Value)
		if k := a.Value.Kind(); k == slog.KindString || k == slog.KindAny {
			if s, ok := ecsValue(a.Value).(string); ok {
				a.Value = slog.StringValue(mask(s))
			}
		}
		return a
	}
}

// inContainer reports whether the process runs in a Docker or Podman container.
func inContainer() bool {
	for _, p := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

// isTerminal reports whether w is a terminal a person reads.
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}
