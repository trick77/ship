package logging

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/slogtest"
	"time"
)

func TestParseLevel(t *testing.T) {
	for _, tt := range []struct {
		in      string
		want    slog.Level
		wantErr bool
	}{
		{"", slog.LevelInfo, false},
		{"DEBUG", slog.LevelDebug, false},
		{" info ", slog.LevelInfo, false},
		{"Warning", slog.LevelWarn, false},
		{"warn", slog.LevelWarn, false},
		{"error", slog.LevelError, false},
		{"DEBUG_", 0, true},
	} {
		got, err := ParseLevel(tt.in)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("ParseLevel(%q) = %v, %v", tt.in, got, err)
		}
		if tt.wantErr && !errors.Is(err, ErrLevel) {
			t.Errorf("ParseLevel(%q) error %v is not ErrLevel", tt.in, err)
		}
	}
}

func TestSetupRejectsUnknownLevelNamingTheVar(t *testing.T) {
	_, err := Setup(Options{Level: "loud", LevelVar: "BACKEND_LOG_LEVEL"})
	if err == nil || !strings.Contains(err.Error(), "BACKEND_LOG_LEVEL") {
		t.Fatalf("err = %v, want it to name BACKEND_LOG_LEVEL", err)
	}
	if _, err := Setup(Options{Level: "loud"}); err == nil || !strings.HasPrefix(err.Error(), "LOG_LEVEL") {
		t.Fatalf("err = %v, want LOG_LEVEL default name", err)
	}
	if _, err := Setup(Options{Format: Format(9)}); err == nil {
		t.Fatal("unknown format accepted")
	}
}

func TestSetupTextCarriesBoundAttrs(t *testing.T) {
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })
	var buf bytes.Buffer
	l, err := Setup(Options{Level: "warn", Writer: &buf})
	if err != nil {
		t.Fatal(err)
	}
	if slog.Default() != l {
		t.Error("Setup did not install the default")
	}
	ctx := With(context.Background(), "request_id", "r1", "team", "a")
	ctx = With(ctx, "team", "b")
	l.InfoContext(ctx, "dropped")
	l.With("k", "v").WarnContext(ctx, "kept", Err(errors.New("boom")), "x", 1)
	l.WithGroup("g").Warn("grouped", Err(errors.New("boom")))
	out := buf.String()
	if strings.Contains(out, "dropped") {
		t.Errorf("info logged at warn level: %s", out)
	}
	for _, want := range []string{"msg=kept", "k=v", "err=boom", "g.err=boom", "request_id=r1", "team=b"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %s", want, out)
		}
	}
	if strings.Contains(out, "team=a") {
		t.Errorf("overridden binding leaked: %s", out)
	}
}

func TestErrNil(t *testing.T) {
	if a := Err(nil); !a.Equal(slog.Attr{}) {
		t.Errorf("Err(nil) = %v, want empty attr", a)
	}
	var none *nilErr // its Error would panic
	if a := Err(none); !a.Equal(slog.Attr{}) {
		t.Errorf("Err(typed nil) = %v, want empty attr", a)
	}
	if a := Err(errors.New("x")); a.Key != "err" || a.Value.String() != "x" {
		t.Errorf("Err = %v", a)
	}
}

func TestWithNoAttrs(t *testing.T) {
	ctx := context.Background()
	if With(ctx) != ctx {
		t.Error("With() without attrs must return ctx unchanged")
	}
	if Bound(nil) != nil { //nolint:staticcheck // nil context is the case under test
		t.Error("Bound(nil) not nil")
	}
}

func newSplunk(level slog.Level) (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	fixed := func() time.Time { return time.Date(2026, 9, 19, 10, 0, 0, 0, time.UTC) }
	return slog.New(NewSplunkHandler(&buf, level, "svc", "test", WithClock(fixed))), &buf
}

func decode(t *testing.T, line string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("not JSON: %q: %v", line, err)
	}
	return m
}

func TestSplunkTimestampFirstAndSchema(t *testing.T) {
	log, buf := newSplunk(slog.LevelInfo)
	log.Info("hello", "team", "platform")
	line := strings.TrimSuffix(buf.String(), "\n")
	if !strings.HasPrefix(line, `{"timestamp":"`) {
		t.Errorf("timestamp must be the first key: %s", line)
	}
	m := decode(t, line)
	for k, want := range map[string]any{"msg": "hello", "log_level": "info", "service": "svc", "env": "test", "team": "platform"} {
		if m[k] != want {
			t.Errorf("%s = %v, want %v", k, m[k], want)
		}
	}
}

func TestSplunkLevelNames(t *testing.T) {
	log, buf := newSplunk(slog.LevelDebug)
	log.Debug("d")
	log.Info("i")
	log.Warn("w")
	log.Error("e")
	var got []string
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		got = append(got, decode(t, line)["log_level"].(string))
	}
	if strings.Join(got, ",") != "debug,info,warning,error" {
		t.Errorf("levels = %v", got)
	}
}

func TestSplunkReservedKeysRenamed(t *testing.T) {
	log, buf := newSplunk(slog.LevelInfo)
	log.Info("x", "source", "jenkins", "host", "h", "event", "e", "timestamp", "fake", "msg", "fake")
	m := decode(t, buf.String())
	if m["splunk_source"] != "jenkins" || m["splunk_host"] != "h" || m["splunk_event"] != "e" {
		t.Errorf("reserved keys not renamed: %v", m)
	}
	if m["splunk_timestamp"] != "fake" || m["msg"] != "x" || m["splunk_msg"] != "fake" {
		t.Errorf("own keys overridden: %v", m)
	}
	if _, ok := m["source"]; ok {
		t.Error("reserved key survived")
	}
}

func TestSplunkBoundLatestWinsAndRecordNeverOverrides(t *testing.T) {
	log, buf := newSplunk(slog.LevelInfo)
	ctx := With(context.Background(), "team", "a")
	ctx = With(ctx, "request_id", "r1", "team", "b")
	log.InfoContext(ctx, "x", "team", "c")
	m := decode(t, buf.String())
	if m["team"] != "b" || m["request_id"] != "r1" {
		t.Errorf("bound = %v", m)
	}
}

func TestSplunkValueKindsGroupsAndDisabled(t *testing.T) {
	log, buf := newSplunk(slog.LevelInfo)
	log.Debug("hidden")
	log.With("a", 1).WithGroup("g").WithGroup("").Info("x",
		"dur", 1500*time.Millisecond, "at", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		"u", uint64(7), "f", 1.5, "b", true, "e", errors.New("boom"),
		slog.Group("grp", "k", "v"), "any", []int{1})
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("lines = %d, want 1 (debug disabled)", len(lines))
	}
	m := decode(t, lines[0])
	want := map[string]any{"a": 1.0, "g.dur": "1.5s", "g.at": "2026-01-02T03:04:05Z", "g.u": 7.0, "g.f": 1.5,
		"g.b": true, "g.e": "boom"}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %#v, want %#v", k, m[k], v)
		}
	}
	if m["g.grp.k"] != "v" {
		t.Errorf("group value not flattened: %v", m)
	}
	// An inline group (empty key) keeps the open group's prefix, no empty segment.
	buf.Reset()
	log.WithGroup("db").With(slog.Group("", "p", 1)).Info("z", slog.Group("", "x", 2))
	if m := decode(t, buf.String()); m["db.x"] != 2.0 || m["db.p"] != 1.0 {
		t.Errorf("inline group under WithGroup = %v", m)
	}
	// WithGroup twice nests with dots.
	buf.Reset()
	log.WithGroup("a").WithGroup("b").With("c", 1).Info("y")
	if m := decode(t, buf.String()); m["a.b.c"] != 1.0 {
		t.Errorf("nested group = %v", m)
	}
}

func TestSplunkViaSetup(t *testing.T) {
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })
	var buf bytes.Buffer
	l, err := Setup(Options{Format: Splunk, Writer: &buf, Service: "s", Env: "prod"})
	if err != nil {
		t.Fatal(err)
	}
	l.Info("x")
	if m := decode(t, buf.String()); m["service"] != "s" || m["env"] != "prod" {
		t.Errorf("line = %v", m)
	}
}

func TestSplunkMasksSecretsEverywhere(t *testing.T) {
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })
	var buf bytes.Buffer
	own := func(s string) string { return strings.ReplaceAll(s, "own-token", Redacted) }
	l, err := Setup(Options{Format: Splunk, Writer: &buf, Service: "s", Env: "prod", Redact: own})
	if err != nil {
		t.Fatal(err)
	}
	const dsn, masked = "postgres://u:hunter2@h:5432/d", "postgres://" + Redacted + "@h:5432/d"
	type conn struct {
		URL string
		N   int
	}
	ctx := With(context.Background(), "bound", dsn)
	l.With("with", dsn).WithGroup("g").With("with", dsn).InfoContext(ctx, "sent Authorization: Bearer hunter2",
		"dsn", dsn, "err", errors.New("dial "+dsn), slog.Group("db", "dsn", dsn), "own", "own-token",
		"list", []string{"a", dsn}, "ptr", &conn{`"<` + dsn, 7}, "bad", leakyJSON{}, "ghp_hunter2", 1)
	if out := buf.String(); strings.Contains(out, "hunter2") || strings.Contains(out, "own-token") {
		t.Errorf("secret in line: %s", out)
	}
	m := decode(t, buf.String())
	for k, want := range map[string]any{"msg": "sent Authorization: " + Redacted, "bound": masked, "with": masked,
		"g.with": masked, "g.dsn": masked, "g.err": "dial " + masked, "g.db.dsn": masked, "g.own": Redacted,
		"g.list": []any{"a", masked}, "g.ptr": map[string]any{"URL": `"<` + masked, "N": 7.0}, "g." + Redacted: 1.0} {
		if !reflect.DeepEqual(m[k], want) {
			t.Errorf("%s = %#v, want %#v", k, m[k], want)
		}
	}
}

// Without a masker of its own a service still gets Redact, and a value of any length stays whole.
func TestSplunkMasksByDefaultWithoutCutting(t *testing.T) {
	log, buf := newSplunk(slog.LevelInfo)
	long := strings.Repeat("word ", maxLine)
	log.Info(long+"Bearer hunter2", "k", long+"ghp_hunter2", "n", json.RawMessage(`{"b":12345678901234567890,"a":"x"}`))
	if m := decode(t, buf.String()); m["msg"] != long+Redacted || m["k"] != long+Redacted {
		t.Errorf("msg ends %q, k ends %q", tail(m["msg"]), tail(m["k"]))
	}
	if !strings.Contains(buf.String(), `"n":{"b":12345678901234567890,"a":"x"}`) {
		t.Error("a value without a secret was rewritten")
	}
}

// textID is bytes that print themselves, as net.IP does: json asks MarshalText, not base64.
type textID []byte

func (textID) MarshalText() ([]byte, error) { return []byte("id-1"), nil }

func TestSplunkWritesBytesAsMaskedText(t *testing.T) {
	log, buf := newSplunk(slog.LevelInfo)
	const secret = "Authorization: Bearer hunter2"
	log.Info("upstream", "body", []byte(secret), "raw", rawBody(secret), "bad", []byte("a\xffb"), "none", []byte(nil),
		"id", textID{1})
	if out := buf.String(); strings.Contains(out, "hunter2") ||
		strings.Contains(out, base64.StdEncoding.EncodeToString([]byte(secret))) {
		t.Errorf("secret in line: %s", out)
	}
	m := decode(t, buf.String())
	for k, want := range map[string]any{"body": "Authorization: " + Redacted, "raw": "Authorization: " + Redacted,
		"bad": "a\ufffdb", "none": nil, "id": "id-1"} {
		if got, ok := m[k]; !ok || got != want {
			t.Errorf("%s = %#v (present %v), want %#v", k, got, ok, want)
		}
	}
}

func tail(v any) string {
	s, _ := v.(string)
	return s[max(0, len(s)-40):]
}

type leakyJSON struct{}

func (leakyJSON) MarshalJSON() ([]byte, error) { return nil, errors.New("Bearer hunter2") }

type badJSON struct{}

func (badJSON) MarshalJSON() ([]byte, error) { return nil, errors.New("nope") }

func TestSplunkUnmarshalableValue(t *testing.T) {
	log, buf := newSplunk(slog.LevelInfo)
	log.Info("x", "v", badJSON{})
	if m := decode(t, buf.String()); !strings.Contains(m["v"].(string), "nope") {
		t.Errorf("v = %v", m["v"])
	}
}

// A typed nil error is null like an untyped nil, not a panic out of the log call.
func TestSplunkNilErrorPointer(t *testing.T) {
	log, buf := newSplunk(slog.LevelInfo)
	var none *nilErr
	log.Info("x", "err", none, "cause", nil, "real", &nilErr{"boom"})
	m := decode(t, buf.String())
	for k, want := range map[string]any{"err": nil, "cause": nil, "real": "boom"} {
		if got, ok := m[k]; !ok || got != want {
			t.Errorf("%s = %v (present %v), want %v", k, got, ok, want)
		}
	}
}

// wrapErr is not nil, but its Error is a nil error's.
type wrapErr struct{ error }

type panicJSON struct{}

func (panicJSON) MarshalJSON() ([]byte, error) { panic("Bearer hunter2") }

// A log call never panics into its caller, as with slog's own handlers.
func TestSplunkPanickingValue(t *testing.T) {
	log, buf := newSplunk(slog.LevelInfo)
	log.Info("x", "err", wrapErr{}, "v", panicJSON{}, "kept", 1)
	m := decode(t, buf.String())
	if s, _ := m["err"].(string); !strings.HasPrefix(s, "!PANIC: ") {
		t.Errorf("err = %v", m["err"])
	}
	if m["v"] != "!PANIC: "+Redacted || m["kept"] != 1.0 {
		t.Errorf("line = %v", m)
	}
}

func TestSplunkFloatsWithoutAJSONNumber(t *testing.T) {
	log, buf := newSplunk(slog.LevelInfo)
	log.Info("x", "nan", math.NaN(), "inf", math.Inf(1), "neg", math.Inf(-1), "f", 1.5)
	m := decode(t, buf.String())
	for k, want := range map[string]any{"nan": "NaN", "inf": "+Inf", "neg": "-Inf", "f": 1.5} {
		if m[k] != want {
			t.Errorf("%s = %v, want %v", k, m[k], want)
		}
	}
}

// The members of an inline group are bound like attrs of their own, in every format.
func TestBoundInlineGroups(t *testing.T) {
	ctx := With(context.Background(), slog.Group("", "a", 1, "b", 1, slog.Group("", "n", 1)))
	ctx = With(ctx, slog.Group("", "b", 2, "c", 2))
	ctx = With(ctx, Err(nil), "c", 3)
	var text, splunk, ecs bytes.Buffer
	for _, h := range []slog.Handler{contextHandler{inner: slog.NewTextHandler(&text, nil)},
		NewSplunkHandler(&splunk, slog.LevelInfo, "s", "e"), NewECSHandler(&ecs, slog.LevelInfo, "s", "", nil)} {
		slog.New(h).InfoContext(ctx, "x", "a", 9, slog.String("", "v"))
	}
	inText := map[string]any{}
	for k, v := range parseText(t, text.String()) {
		inText[k] = v
	}
	for name, got := range map[string]map[string]any{"text": inText, "splunk": decode(t, splunk.String()),
		"ecs": labels(t, decode(t, ecs.String()))} {
		for k, want := range map[string]string{"a": "1", "b": "2", "c": "3", "n": "1"} {
			if fmt.Sprint(got[k]) != want {
				t.Errorf("%s: %s = %v, want %s", name, k, got[k], want)
			}
		}
	}
	if strings.Count(text.String(), " a=") != 1 || !strings.Contains(text.String(), `""=v`) {
		t.Errorf("text = %s", text.String())
	}
}

func TestSplunkClockForZeroTime(t *testing.T) {
	var buf bytes.Buffer
	h := NewSplunkHandler(&buf, slog.LevelInfo, "s", "e",
		WithClock(func() time.Time { return time.Date(2026, 9, 19, 10, 0, 0, 0, time.UTC) }))
	if err := h.Handle(context.Background(), slog.NewRecord(time.Time{}, slog.LevelInfo, "x", 0)); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(buf.String(), `{"timestamp":"2026-09-19T10:00:00.000000Z"`) {
		t.Errorf("line = %s", buf.String())
	}
}

func TestTextBoundStayTopLevelAndWin(t *testing.T) {
	var buf bytes.Buffer
	l := slog.New(contextHandler{inner: slog.NewTextHandler(&buf, nil)})
	ctx := With(context.Background(), "request_id", "r1", "team", "b")
	l.With("team", "w", "k", "v").WithGroup("db").With("pool", 1).InfoContext(ctx, "q", "team", "c", "n", 2)
	m := parseText(t, buf.String())
	for k, want := range map[string]string{"request_id": "r1", "team": "b", "k": "v", "db.pool": "1", "db.team": "c",
		"db.n": "2"} {
		if m[k] != want {
			t.Errorf("%s = %q, want %q in %s", k, m[k], want, buf.String())
		}
	}
	if strings.Contains(buf.String(), "db.request_id") || strings.Count(buf.String(), " team=") != 1 {
		t.Errorf("bound attr grouped or not winning: %s", buf.String())
	}
	buf.Reset()
	l.InfoContext(ctx, "inline", slog.Group("", "team", "c", "x", 1))
	if m := parseText(t, buf.String()); m["team"] != "b" || m["x"] != "1" || strings.Count(buf.String(), "team=") != 1 {
		t.Errorf("inlined group: %s", buf.String())
	}
}

// parseText reads one slog text line into flat key -> unquoted value.
func parseText(t *testing.T, line string) map[string]string {
	t.Helper()
	m := map[string]string{}
	s := strings.TrimSuffix(line, "\n")
	for s != "" {
		eq := strings.IndexByte(s, '=')
		if eq < 0 {
			t.Fatalf("no '=' in %q", s)
		}
		key := s[:eq]
		s = s[eq+1:]
		var val string
		if strings.HasPrefix(s, `"`) {
			end := 1
			for ; end < len(s) && s[end] != '"'; end++ {
				if s[end] == '\\' {
					end++
				}
			}
			v, err := strconv.Unquote(s[:end+1])
			if err != nil {
				t.Fatalf("bad quoted value in %q: %v", line, err)
			}
			val, s = v, s[end+1:]
		} else if sp := strings.IndexByte(s, ' '); sp >= 0 {
			val, s = s[:sp], s[sp:]
		} else {
			val, s = s, ""
		}
		m[key] = val
		s = strings.TrimPrefix(s, " ")
	}
	return m
}

// unflatten turns dotted keys into the nested maps slogtest reads groups from.
func unflatten(flat map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range flat {
		parts := strings.Split(k, ".")
		m := out
		for _, p := range parts[:len(parts)-1] {
			sub, ok := m[p].(map[string]any)
			if !ok {
				sub = map[string]any{}
				m[p] = sub
			}
			m = sub
		}
		m[parts[len(parts)-1]] = v
	}
	return out
}

func TestTextSlogtest(t *testing.T) {
	var buf bytes.Buffer
	slogtest.Run(t, func(*testing.T) slog.Handler {
		buf.Reset()
		return contextHandler{inner: slog.NewTextHandler(&buf, nil)}
	}, func(t *testing.T) map[string]any {
		flat := map[string]any{}
		for k, v := range parseText(t, buf.String()) {
			flat[k] = v
		}
		return unflatten(flat)
	})
}

// TestSplunkSlogtest runs slog's handler conformance suite. The Splunk shape is mapped back to slog's names
// (timestamp, log_level) and dotted keys to nested groups. zero-time is the one documented departure: Splunk falls
// back to index time without a timestamp, so the handler stamps its clock instead of omitting the key.
func TestSplunkSlogtest(t *testing.T) {
	var buf bytes.Buffer
	slogtest.Run(t, func(*testing.T) slog.Handler {
		buf.Reset()
		return NewSplunkHandler(&buf, slog.LevelInfo, "svc", "test")
	}, func(t *testing.T) map[string]any {
		m := decode(t, buf.String())
		m[slog.TimeKey], m[slog.LevelKey] = m["timestamp"], m["log_level"]
		delete(m, "timestamp")
		delete(m, "log_level")
		if strings.HasSuffix(t.Name(), "/zero-time") {
			if m[slog.TimeKey] == nil {
				t.Error("zero-time record got no timestamp")
			}
			delete(m, slog.TimeKey)
		}
		return unflatten(m)
	})
}
