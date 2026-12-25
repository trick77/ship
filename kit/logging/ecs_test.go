package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/slogtest"
	"time"
)

func newECS(t *testing.T) (*slog.Logger, *bytes.Buffer) {
	t.Helper()
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })
	var buf bytes.Buffer
	l, err := Setup(Options{Format: ECS, Writer: &buf, Service: "svc", Version: "1.2.3"})
	if err != nil {
		t.Fatal(err)
	}
	return l, &buf
}

func labels(t *testing.T, m map[string]any) map[string]any {
	t.Helper()
	l, _ := m["labels"].(map[string]any)
	return l
}

func TestECSLine(t *testing.T) {
	log, buf := newECS(t)
	ctx := With(context.Background(), "request_id", "r1")
	log.WarnContext(ctx, "flush failed", "buffer_depth", 42, "took", 1532*time.Millisecond, "area", "client",
		"ip", "192.0.2.1", "user", "jan", Err(errors.New("i/o timeout")), slog.Group("db", "pool", 3, "err", "x"))
	line := buf.String()
	if !strings.HasPrefix(line, `{"@timestamp":"`) || !strings.Contains(line,
		`Z","log.level":"warn","message":"flush failed","ecs.version":"1.6.0","service.name":"svc","service.version":"1.2.3"`) {
		t.Errorf("field order: %s", line)
	}
	m := decode(t, line)
	for k, want := range map[string]any{"log.logger": "client", "error.message": "i/o timeout", "trace.id": "r1",
		"client.ip": "192.0.2.1", "user.name": "jan", "log.origin.file.name": "logging/ecs_test.go"} {
		if m[k] != want {
			t.Errorf("%s = %v, want %v", k, m[k], want)
		}
	}
	if n, _ := m["log.origin.file.line"].(float64); n <= 0 {
		t.Errorf("line = %v", m["log.origin.file.line"])
	}
	got := labels(t, m)
	want := map[string]any{"buffer_depth": 42.0, "took_ms": 1532.0, "db_pool": 3.0, "db_err": "x"}
	if len(got) != len(want) {
		t.Errorf("labels = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("labels.%s = %v, want %v", k, got[k], v)
		}
	}
}

func TestECSInfoHasNoOriginAndNoEmptyLabels(t *testing.T) {
	log, buf := newECS(t)
	log.Info("started")
	m := decode(t, buf.String())
	if m["log.origin.file.name"] != nil || m["labels"] != nil {
		t.Errorf("line = %v", m)
	}
}

func TestECSSharedFieldFirstWins(t *testing.T) {
	log, buf := newECS(t)
	log.Info("x", "run_id", "job-1", "request_id", "r1", "err", "a", "err", "b")
	m := decode(t, buf.String())
	if m["trace.id"] != "job-1" || labels(t, m)["request_id"] != "r1" || m["error.message"] != "a" {
		t.Errorf("line = %v", m)
	}
}

// Elasticsearch rejects the whole document over a client.ip that is no address.
func TestECSClientIPIsAnAddress(t *testing.T) {
	for _, tt := range []struct {
		ip           any
		field, label any
	}{
		{"192.0.2.1", "192.0.2.1", nil},
		{"2001:db8::1", "2001:db8::1", nil},
		{netip.MustParseAddr("192.0.2.1"), "192.0.2.1", nil},
		{"not-an-ip", nil, "not-an-ip"},
		{"192.0.2.1:443", nil, "192.0.2.1:443"},
		{"fe80::1%en0", nil, "fe80::1%en0"},
		{7, nil, 7.0},
		{"", nil, nil},
	} {
		log, buf := newECS(t)
		log.Info("x", "ip", tt.ip)
		m := decode(t, buf.String())
		if m["client.ip"] != tt.field || labels(t, m)["ip"] != tt.label {
			t.Errorf("ip %v: %s", tt.ip, buf.String())
		}
		if _, ok := labels(t, m)["ip"]; ok && tt.label == nil {
			t.Errorf("ip %v left a label: %s", tt.ip, buf.String())
		}
	}
}

func TestECSEmptyKeyGetsAName(t *testing.T) {
	log, buf := newECS(t)
	log.Info("x", slog.String("", "v"))
	got := labels(t, decode(t, buf.String()))
	if len(got) != 1 || got["!BADKEY"] != "v" {
		t.Errorf("labels = %v, want !BADKEY=v", got)
	}
}

func TestECSLabelValuesAreScalars(t *testing.T) {
	log, buf := newECS(t)
	log.Info("x", "list", []int{1, 2}, "addr", netip.MustParseAddr("192.0.2.1"), "nan", math.NaN(), "none", nil,
		"bad", badJSON{}, "wait_ms", 2*time.Second, "a.b*c", true)
	got := labels(t, decode(t, buf.String()))
	want := map[string]any{"list": "[1 2]", "addr": "192.0.2.1", "nan": "NaN", "bad": "{}", "wait_ms": 2000.0, "a_b_c": true}
	if len(got) != len(want) {
		t.Errorf("labels = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("labels.%s = %#v, want %#v", k, got[k], v)
		}
	}
}

func TestECSReadsPointersAsWhatTheyPointTo(t *testing.T) {
	log, buf := newECS(t)
	s, n, ok, took := "ghp_hunter2", 7, false, 2*time.Second
	var none *string
	id, i32, i64, f := 42, int32(3), int64(4), 1.5
	hidden := hiddenText("hunter2")
	log.Info("x", "s", &s, "n", &n, "ok", &ok, "none", none, "took", &took, "i32", &i32, "i64", &i64, "f", &f,
		"hidden", &hidden, "run_id", &id)
	m := decode(t, buf.String())
	if m["trace.id"] != "42" {
		t.Errorf("trace.id = %v", m["trace.id"])
	}
	got := labels(t, m)
	want := map[string]any{"s": Redacted, "n": 7.0, "ok": false, "took_ms": 2000.0, "i32": 3.0, "i64": 4.0, "f": 1.5,
		"hidden": "***"}
	if len(got) != len(want) {
		t.Errorf("labels = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("labels.%s = %#v, want %#v", k, got[k], v)
		}
	}
}

// hiddenText hides itself behind its pointer only.
type hiddenText string

func (*hiddenText) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte("***")) }

func TestECSMasksSecretsEverywhere(t *testing.T) {
	var buf bytes.Buffer
	own := func(s string) string { return strings.ReplaceAll(s, "own-token", Redacted) }
	log := slog.New(NewECSHandler(&buf, slog.LevelInfo, "svc", "", own))
	log.Error("clone https://u:hunter2@example.com/x", "err", "Authorization: Bearer hunter2", "stack", "ghp_hunter2",
		"k", "own-token", "any", []string{"https://u:hunter2@example.com"})
	if out := buf.String(); strings.Contains(out, "hunter2") || strings.Contains(out, "own-token") ||
		strings.Count(out, Redacted) != 5 {
		t.Errorf("line = %s", out)
	}
}

func TestRedactLeavesOrdinaryTextAlone(t *testing.T) {
	for _, s := range []string{"sk-short", "https://example.com:8080/a@b", "http://[::1]:8080/a@b", "https://h:8080 jan@example.com", "https://h:80,jan@example.com",
		"the bearer", "xghp_abc", "eyJ without dots"} {
		if got := Redact(s); got != s {
			t.Errorf("Redact(%q) = %q", s, got)
		}
	}
	if got := Redact("t=eyJhbGci.eyJzdWIi.c2ln."); got != "t="+Redacted+"." {
		t.Errorf("jwt = %q", got)
	}
}

func TestRedactURLPasswords(t *testing.T) {
	for in, want := range map[string]string{
		"postgres://u:p@ssw0rd@db/x failed":       "postgres://" + Redacted + "@db/x failed",
		"postgres://u:pa/ss?w#d@db":               "postgres://" + Redacted + "@db",
		"smtp://jan@example.com:hunter2@mail:587": "smtp://" + Redacted + "@mail:587",
		"postgres://u:123/abc@db":                 "postgres://" + Redacted + "@db",
		"postgres://u:se'cr<et@h":                 "postgres://" + Redacted + "@h",
		"HTTPS://u:pw@h":                          "HTTPS://" + Redacted + "@h",
		"https://h/a:b@c":                         "https://h/a:b@c",
		"http://u:12345@h":                        "http://" + Redacted + "@h",
		`Post "http://u:pw@h/a": jan@x`:           `Post "http://` + Redacted + `@h/a": jan@x`,
		"http://h:80/x,https://u:pw@g then a@b":   "http://h:80/x,https://" + Redacted + "@g then a@b",
	} {
		if got := Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRedactPasswordsWithSpaces(t *testing.T) {
	const masked = "postgres://" + Redacted
	for in, want := range map[string]string{
		"postgres://user:p@ss word@db:5432/app":                 masked + "@db:5432/app",
		"postgres://u:pass word@db:5432/app":                    masked + "@db:5432/app",
		"postgres://u:pass word@db/app failed":                  masked + "@db/app failed",
		"postgres://u:pass word@[::1]:5432/app":                 masked + "@[::1]:5432/app",
		"postgres://user:p@ a\tb c@db:5432 failed":              masked + "@db:5432 failed",
		`open "postgres://u:p@ss word@db/app": bob@example.com`: `open "` + masked + `@db/app": bob@example.com`,
		"postgres://u:p@s w@db/app smtp://j:p w@mail:25":        masked + "@db/app smtp://" + Redacted + "@mail:25",
		"postgres://u:p@s w@db/app\nmail bob@example.com":       masked + "@db/app\nmail bob@example.com",
		// A bare host may as well be an address in the text.
		"postgres://user:pass word@db": "postgres://user:pass word@db",
		// Nothing past a URL that is complete, or has no password.
		"postgres://u:pw@db:5432/app: ask bob@example.com": masked + "@db:5432/app: ask bob@example.com",
		"postgres://u:pw@db:5432: ask bob@example.com":     masked + "@db:5432: ask bob@example.com",
		"see http://a.example and mail bob@example.com":    "see http://a.example and mail bob@example.com",
		"http://u:pw@h then mail: bob@example.com":         "http://" + Redacted + "@h then mail: bob@example.com",
		"redis://db:6379 down, mail bob@example.com":       "redis://db:6379 down, mail bob@example.com",
		"tcp://db: no such host, mail bob@example.com":     "tcp://db: no such host, mail bob@example.com",
		"redis://db down: mail bob@example.com":            "redis://db down: mail bob@example.com",
		"postgres://db/app down: mail bob@example.com":     "postgres://db/app down: mail bob@example.com",
		"postgres://app:secret@db/app: pq: password authentication failed, contact dba@example.com": masked +
			"@db/app: pq: password authentication failed, contact dba@example.com",
		"postgres://app:secret@db/app?sslmode=disable failed (retry 2 @ 5s)": masked +
			"@db/app?sslmode=disable failed (retry 2 @ 5s)",
		"postgres://u:pw@db/app failed for bob@example.com": masked + "@db/app failed for bob@example.com",
		"postgres://u:pw@db/app failed for bob@mail:25":     masked + "@db/app failed for bob@mail:25",
		// An address in the text is no host of the DSN.
		"postgres://u:pw@db failed for bob@example.com":            masked + "@db failed for bob@example.com",
		"sqlite://file:data.db?x=1 failed: tell admin@example.com": "sqlite://file:data.db?x=1 failed: tell admin@example.com",
		"tcp://svc:http refused, tell admin@example.com.":          "tcp://svc:http refused, tell admin@example.com.",
		"tcp://svc:http refused, admin@example.com: help":          "tcp://svc:http refused, admin@example.com: help",
	} {
		if got := Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestECSKeysAreMaskedCutAndUnique(t *testing.T) {
	log, buf := newECS(t)
	k := strings.Repeat("k", maxKey)
	log.Info("x", k+"a", 1, k+"b", 2, "ghp_hunter2", 3, "truncated", "mine", "long", strings.Repeat("v", 5000))
	got := labels(t, decode(t, buf.String()))
	for key, v := range map[string]any{k: 1.0, k + "_2": 2.0, Redacted: 3.0, "truncated": true, "truncated_2": "mine"} {
		if got[key] != v {
			t.Errorf("labels.%s = %v, want %v", key, got[key], v)
		}
	}
}

func TestECSErrorSurvivesManyLabels(t *testing.T) {
	log, buf := newECS(t)
	attrs := make([]any, 0, 8002)
	for i := range 4000 {
		attrs = append(attrs, "key_"+strconv.Itoa(i), i)
	}
	log.Error("x", append(attrs, "err", "IMPORTANT")...)
	if m := decode(t, buf.String()); m["error.message"] != "IMPORTANT" || buf.Len() > maxLine {
		t.Errorf("error.message = %v in %d bytes", m["error.message"], buf.Len())
	}
}

func TestECSCutsNoSecretInHalf(t *testing.T) {
	log, buf := newECS(t)
	log.Info("x", "v", strings.Repeat("w ", maxLine/2-8)+"postgres://u:hunter2@h")
	if strings.Contains(buf.String(), "hunter2") {
		t.Error("half a URL password got through")
	}
}

type rawBody []byte

type nilErr struct{ msg string }

func (e *nilErr) Error() string { return e.msg }

type badText struct{}

func (badText) MarshalText() ([]byte, error) { panic("no text") }

func TestECSReadsValuesLikeText(t *testing.T) {
	log, buf := newECS(t)
	var none *nilErr
	u, err := url.Parse("https://example.com/a")
	if err != nil {
		t.Fatal(err)
	}
	log.Info("x", "err", none, "error", errors.New("real"), "cause", none, "stack", []byte("goroutine 1"),
		"sig", syscall.SIGTERM, "url", u, "errs", []error{errors.New("boom"), errors.New("bang")}, "bad", badText{}, "body", rawBody("bad gateway"),
		"mac", net.HardwareAddr{1, 2, 3, 4, 5, 6},
		"out", []string{"a\nghp_hunter2", "<sk-" + strings.Repeat("hunter2", 3) + ">"})
	m := decode(t, buf.String())
	if m["error.message"] != "real" || m["error.stack_trace"] != "goroutine 1" {
		t.Errorf("line = %v", m)
	}
	got := labels(t, m)
	want := map[string]any{"sig": "terminated", "url": "https://example.com/a", "errs": "[boom bang]",
		"bad": "!PANIC: no text", "body": "bad gateway", "mac": "01:02:03:04:05:06", "out": "[a\n" + Redacted + " <" + Redacted + ">]"}
	if len(got) != len(want) {
		t.Errorf("labels = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("labels.%s = %#v, want %#v", k, got[k], v)
		}
	}
}

func TestECSCollidingLabelsAllSurvive(t *testing.T) {
	log, buf := newECS(t)
	log.Info("x", "took", 2*time.Second, "took_ms", 5, slog.Group("db", "err", "one"), "db_err", "two", "took_ms", 6)
	got := labels(t, decode(t, buf.String()))
	want := map[string]any{"took_ms": 2000.0, "took_ms_2": 5.0, "db_err": "one", "db_err_2": "two"}
	if len(got) != len(want) {
		t.Errorf("labels = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("labels.%s = %v, want %v", k, got[k], v)
		}
	}
}

func TestTerminalTextIsMaskedToo(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{ReplaceAttr: redactAttr(nil)}))
	log.Warn("ghp_hunter2", "err", errors.New("Bearer hunter2"), slog.Group("g", "u", "https://u:hunter2@h"), "n", 1,
		"level", "Bearer hunter2", "ghp_hunter2", 1, "ghp_hunter2b", slog.LevelInfo, "opt", new(int))
	if out := buf.String(); strings.Contains(out, "hunter2") || !strings.Contains(out, "level=WARN") ||
		!strings.Contains(out, "n=1") || !strings.Contains(out, "opt=0\n") {
		t.Errorf("line = %s", out)
	}
}

// A terminal has no line limit: nothing is cut there, let alone silently.
func TestTerminalTextIsNotCut(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{ReplaceAttr: redactAttr(nil)}))
	long := strings.Repeat("v", 2*maxLine)
	log.Info("x", "v", long+" Bearer hunter2 end")
	if !strings.HasSuffix(buf.String(), long+" "+Redacted+` end"`+"\n") {
		t.Errorf("line of %d bytes ends %q", buf.Len(), tail(buf.String()))
	}
}

// Masking may leave little of what was looked at: the text behind a huge secret counts, and a cut in it is marked.
func TestECSKeepsTheTextBehindAHugeSecret(t *testing.T) {
	token := "Bearer " + strings.Repeat("t", maxLine+1000)
	for in, want := range map[string]string{
		token + " upstream said 500": Redacted + " upstream said 500",
		// No space to cut at: half the password must not get through either.
		"ghp_" + strings.Repeat("t", maxLine-20) + ",postgres://u:hunter2@h/d": Redacted + ",postgres://" + Redacted + "@h/d",
	} {
		log, buf := newECS(t)
		log.Info("x", "err", in)
		if m := decode(t, buf.String()); m["error.message"] != want || m["labels"] != nil {
			t.Errorf("error.message = %.80v, labels %v, want %q", m["error.message"], m["labels"], want)
		}
	}
	log, buf := newECS(t)
	log.Info("x", "err", token+strings.Repeat(" more", maxLine))
	if m := decode(t, buf.String()); labels(t, m)["truncated"] != true {
		t.Errorf("a cut value is not marked: %v", m["labels"])
	}
}

// Docker cuts a line over 16 KiB, so none may get there, whatever it carries and however far escaping blows it up.
func TestECSLineNeverExceedsLimit(t *testing.T) {
	long := strings.Repeat("ü\x01", 20_000)
	many := make([]any, 0, 4000)
	for i := range 2000 {
		many = append(many, strings.Repeat("k", 200)+string(rune('a'+i%26))+time.Duration(i).String(), long)
	}
	for name, attrs := range map[string][]any{
		"stack":  {"stack", long, "kept", 1},
		"value":  {"v", long, "kept", 1},
		"fields": {"err", long, "area", long, "request_id", long, "ip", long, "user", long, "stack", long},
		"labels": append([]any{"kept", 1}, many...),
	} {
		t.Run(name, func(t *testing.T) {
			log, buf := newECS(t)
			log.Error(long, attrs...)
			if buf.Len() > maxLine {
				t.Errorf("line of %d bytes, limit %d", buf.Len(), maxLine)
			}
			got := labels(t, decode(t, strings.TrimSuffix(buf.String(), "\n")))
			if got["truncated"] != true || (name != "fields" && got["kept"] != 1.0) {
				t.Errorf("truncated = %v, kept = %v", got["truncated"], got["kept"])
			}
		})
	}
}

func TestECSTextOnATerminalOnly(t *testing.T) {
	if isTerminal(&bytes.Buffer{}) {
		t.Error("a buffer is no terminal")
	}
	f, err := os.CreateTemp(t.TempDir(), "log")
	if err != nil {
		t.Fatal(err)
	}
	if isTerminal(f) {
		t.Error("a file is no terminal")
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if isTerminal(f) {
		t.Error("a closed file is no terminal")
	}
}

func TestSetupECSNeedsAService(t *testing.T) {
	if _, err := Setup(Options{Format: ECS, Writer: &bytes.Buffer{}}); err == nil {
		t.Error("ECS without a service accepted: its lines could not be told apart")
	}
}

// TestECSSlogtest runs slog's handler conformance suite, the ECS names mapped back to slog's and labels to groups.
// zero-time departs like Splunk's: the handler stamps the clock, ECS requires @timestamp.
func TestECSSlogtest(t *testing.T) {
	var buf bytes.Buffer
	slogtest.Run(t, func(*testing.T) slog.Handler {
		buf.Reset()
		return NewECSHandler(&buf, slog.LevelInfo, "svc", "", nil)
	}, func(t *testing.T) map[string]any {
		var m map[string]any
		if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		flat := map[string]any{slog.LevelKey: m["log.level"], slog.MessageKey: m["message"]}
		if !strings.HasSuffix(t.Name(), "/zero-time") {
			flat[slog.TimeKey] = m["@timestamp"]
		} else if m["@timestamp"] == nil {
			t.Error("zero-time record got no timestamp")
		}
		for k, v := range labels(t, m) {
			flat[strings.ReplaceAll(k, "_", ".")] = v
		}
		return unflatten(flat)
	})
}
