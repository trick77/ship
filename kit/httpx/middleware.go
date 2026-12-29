package httpx

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/trick77/ship/kit/logging"
)

// RequestIDHeader is AccessLog's default request id header.
const RequestIDHeader = "X-Request-Id"

// requestIDRE bounds a caller-supplied id: untrusted input must not become an indexed log field (newlines, huge
// strings).
var requestIDRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

type requestIDKey struct{}

// RequestID is the id AccessLog assigned to the request ctx belongs to, "" outside one.
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

type logAttrsKey struct{}

// lineAttrs collects LogAttrs' fields for one request's access-log line.
type lineAttrs struct {
	mu    sync.Mutex
	attrs []slog.Attr
	done  bool // the line is written
}

// take returns the fields and closes la to further LogAttrs.
func (la *lineAttrs) take() []slog.Attr {
	la.mu.Lock()
	defer la.mu.Unlock()
	la.done = true
	return la.attrs
}

// LogAttrs adds fields to the "http_request" line AccessLog writes for the request ctx belongs to: an account id a
// handler deep in the chain resolved, which AccessLogOptions.Attrs (outside, on the outer request) cannot see. Safe
// from several goroutines; a no-op outside AccessLog, and after the line is written. logging.With, by contrast, puts
// a field on every line the handler logs, not on the access-log line. Keys are not checked: one AccessLog writes
// itself (status, ip, path) duplicates it.
func LogAttrs(ctx context.Context, attrs ...slog.Attr) {
	la, _ := ctx.Value(logAttrsKey{}).(*lineAttrs)
	if la == nil {
		return
	}
	la.mu.Lock()
	defer la.mu.Unlock()
	if !la.done {
		la.attrs = append(la.attrs, attrs...)
	}
}

func newRequestID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// StatusWriter records the status a handler sent, for a middleware that logs or counts it (AccessLog and Recover
// here; a service's own). Flush and Hijack keep the http.Flusher and http.Hijacker assertions working through it;
// Unwrap keeps the rest of http.ResponseController (deadlines). It has no ReadFrom of its own, so a type that embeds
// it and overrides Write (a byte counter, gzip) sees every byte; such a type passes itself on and gives up sendfile.
// Behind AccessLog and Recover the next handler gets a wrapper that keeps sendfile, not a *StatusWriter: assert
// http.ResponseController's interfaces, never the concrete type.
type StatusWriter struct {
	http.ResponseWriter
	status   int
	hijacked bool
	// interrupted is MarkInterrupted's mark.
	interrupted bool
}

// NewStatusWriter wraps w.
func NewStatusWriter(w http.ResponseWriter) *StatusWriter { return &StatusWriter{ResponseWriter: w} }

// Status is the status sent, 0 before any header or body (net/http sends 200 then, when the handler returns).
func (w *StatusWriter) Status() int { return w.status }

// final reports whether a status ends the header, as net/http has it: any but an informational 1xx, and 101 Switching
// Protocols, which is final.
func final(code int) bool {
	return code < 100 || code > 199 || code == http.StatusSwitchingProtocols
}

// WriteHeader records the first final status. An informational 1xx (103 Early Hints) is forwarded and not recorded:
// the response's status follows it. The rest is net/http's (a second final one is superfluous there too).
func (w *StatusWriter) WriteHeader(code int) {
	if w.status == 0 && final(code) {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

// Write records 200 when no header went first, as net/http sends it.
func (w *StatusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// statusReaderFrom is the StatusWriter AccessLog and Recover hand on. Its ReadFrom hands src to the wrapped writer's
// ReadFrom: net/http's is sendfile for an *os.File (http.ServeContent of a video), lost to a plain copy behind a
// wrapper. Before a header, the head goes through Write (headNeed), so 200 is recorded only once something is sent.
// Sendfile survives only while every writer between this one and net/http forwards ReadFrom as well: a service's own
// wrapper that lacks it turns the copy back into a userspace one. It stays off the exported StatusWriter: a type embedding
// that would inherit a ReadFrom that goes around its own Write.
type statusReaderFrom struct{ *StatusWriter }

func (w statusReaderFrom) ReadFrom(src io.Reader) (int64, error) {
	return headThenReadFrom(w, w.ResponseWriter, headNeed(w.status != 0, w.Header()), src)
}

// headNeed is how much of src goes through Write before the rest takes ReadFrom: nothing once the header is out; a
// full sniffLen while net/http sniffs (its own ReadFrom reads as much before it sends), so a hook below decides on
// the head net/http sniffs; one read otherwise, so a typed stream is not held back.
func headNeed(sent bool, h http.Header) int {
	switch {
	case sent:
		return 0
	case sniffs(h):
		return sniffLen
	}
	return 1
}

// headThenReadFrom copies src into inner by its ReadFrom (sendfile), or by its Write when it has none (HTTP/2's).
// First, unless need is 0, at least need bytes of src (up to sniffLen; all of it when shorter) go through w's Write:
// a wrapper's Write, which records the status or fires its hook on them. Only a clean io.EOF ends that head early, as io.Copy
// has it: a wrapped one is a truncation.
func headThenReadFrom(w io.Writer, inner http.ResponseWriter, need int, src io.Reader) (int64, error) {
	var n int64
	if need > 0 {
		buf := make([]byte, sniffLen)
		m, err := readAtLeast(src, buf, need)
		if m > 0 {
			k, werr := w.Write(buf[:m])
			n = int64(k)
			if werr != nil {
				return n, werr
			}
		}
		if err == io.EOF { //nolint:errorlint // the clean end alone, as io.Copy
			return n, nil
		}
		if err != nil {
			return n, err
		}
	}
	var rest int64
	var err error
	if rf, ok := inner.(io.ReaderFrom); ok {
		rest, err = rf.ReadFrom(src)
	} else {
		rest, err = io.Copy(inner, src)
	}
	return n + rest, err
}

// sniffLen is what http.DetectContentType reads, and net/http sniffs from.
const sniffLen = 512

// maxEmptyReads bounds a reader that returns (0, nil) without end, as bufio does.
const maxEmptyReads = 100

// readAtLeast reads into buf until need bytes, an error or io.EOF. io.ReadAtLeast spins on a reader that returns
// (0, nil) for ever; this one gives up with io.ErrNoProgress.
func readAtLeast(src io.Reader, buf []byte, need int) (int, error) {
	n, empty := 0, 0
	for n < need {
		m, err := src.Read(buf[n:])
		n += m
		if err != nil {
			return n, err
		}
		if m == 0 {
			if empty++; empty >= maxEmptyReads {
				return n, io.ErrNoProgress
			}
		}
	}
	return n, nil
}

// Unwrap is the wrapped writer, for http.ResponseController.
func (w *StatusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *StatusWriter) setInterrupted(v bool) { w.interrupted = v }

// MarkInterrupted says that the 5xx the handler is about to write is an interrupted wait, a call given up because the
// request's context ended, and not a fault: AccessLog then logs it as StatusClientClosedRequest, if that context was
// cancelled. Only the handler knows why it failed; a hung dependency's 504 looks the same from outside once the client
// has left. ServerError marks by itself. Call it from the handler's goroutine, before it returns.
//
// The mark reaches AccessLog through the writers' Unwrap methods. Behind a wrapper without one (http.TimeoutHandler's),
// or without AccessLog, it is a no-op: the line stays a 5xx at error, the safe side.
func MarkInterrupted(w http.ResponseWriter) { setInterrupted(w, true) }

// setInterrupted sets the mark on every StatusWriter in w's chain: Recover's wraps AccessLog's.
func setInterrupted(w http.ResponseWriter, v bool) {
	for {
		if m, ok := w.(interface{ setInterrupted(bool) }); ok {
			m.setInterrupted(v)
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = u.Unwrap()
	}
}

// FlushError is what http.ResponseController.Flush calls. A flush sends the header: 200 unless one was written. A
// writer that cannot flush (http.ErrNotSupported) sent nothing, so nothing is recorded; a failed write did commit the
// header in net/http.
func (w *StatusWriter) FlushError() error {
	err := http.NewResponseController(w.ResponseWriter).Flush()
	if w.status == 0 && !errors.Is(err, http.ErrNotSupported) {
		w.status = http.StatusOK
	}
	return err
}

// Flush serves the http.Flusher assertion an SSE handler makes behind the access log.
func (w *StatusWriter) Flush() { _ = w.FlushError() }

// FlushPassesThrough marks Flush as the wrapped writer's: kit/sse looks past it to see whether a flush can succeed.
func (w *StatusWriter) FlushPassesThrough() {}

// Hijack serves the http.Hijacker assertion (websockets).
// Hijack records a taken connection: Recover must not answer on it.
func (w *StatusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.hijacked = true
	}
	return c, rw, err
}

// DefaultProbePaths are the paths Health mounts, AccessLog's default ProbePaths. A func, so no caller can change
// every other caller's default.
func DefaultProbePaths() []string { return []string{"/healthz", "/readyz"} }

// AccessLogOptions shapes AccessLog. The zero value logs every request under a freshly generated request id.
type AccessLogOptions struct {
	// RequestIDHeader names the header the id is echoed on, and read from when TrustRequestID is set. Empty means
	// RequestIDHeader.
	RequestIDHeader string
	// TrustRequestID adopts a well-formed incoming id, so one id follows a request across hops. Off by default: a
	// header named like a request id can carry a secret (lens's gateway sends a TOTP credential in X-Request-ID), so
	// an untrusted incoming value is never logged, echoed or bound; the request gets its own id instead. Set it only
	// when the proxy in front owns the header.
	TrustRequestID bool
	// NoRequestID turns ids off: the header is neither read nor written, no request_id is logged or bound, and
	// RequestID returns "".
	NoRequestID bool
	// ClientIP resolves the logged ip; nil means ClientIP(r, 0), the TCP peer.
	ClientIP func(*http.Request) string
	// Path is what the line logs as the path; nil logs r.URL.Path. For a secret in a path segment (a share token, a
	// signed link): the handler, Quiet, ProbePaths and Skip see the real path, the line a masked one. The query
	// string is never logged either way.
	Path func(*http.Request) string
	// Quiet paths are not logged while they succeed (polled endpoints), and run no OnRecord; a failing one still is
	// logged and recorded.
	Quiet []string
	// ProbePaths are not logged, whatever the status, and run no OnRecord: the orchestrator hits them every few
	// seconds, and Health logs readiness when it changes, so a 503 line per probe is noise. A 404 there is no probe
	// but a caller Health refused, logged like any 404. nil means
	// DefaultProbePaths (where Health mounts them); an app mounting the probes elsewhere names its paths, and an
	// empty non-nil slice logs probes like any path.
	ProbePaths []string
	// Skip drops a request's line, and its OnRecord, when it returns true. Quiet is the common case of it.
	Skip func(r *http.Request, status int) bool
	// Attrs appends fields to the line. It sees the request as AccessLog got it; a handler further in adds its own
	// with LogAttrs, which land after these.
	Attrs func(r *http.Request, status int) []slog.Attr
	// OnRecord runs after every request's line, even one the logger's level drops, with the ip the line logged
	// (ClientIP resolves it once per request), the status it logged (StatusClientClosedRequest for a cancelled
	// request's marked 5xx) and the duration: a visitor list, a metric.
	OnRecord func(r *http.Request, ip string, status int, dur time.Duration)
	// RoutineLevel is the level of a routine line (StatusLevel); nil means slog.LevelDebug, so the
	// family's default LOG_LEVEL=info hides them and LOG_LEVEL=debug shows them. A service that wants every request
	// at info sets slog.LevelInfo. A Leveler, not a Level, because the zero Level is info. Unused when Level is set.
	RoutineLevel slog.Leveler
	// Level picks a line's level from its logged status (StatusClientClosedRequest, not the 5xx, for a cancelled
	// request's marked one), replacing the whole default rule (StatusLevel); RoutineLevel is then unused. nil means
	// StatusLevel(status, RoutineLevel). A service that moves one status keeps the rest by falling back to
	// StatusLevel: a 409 handshake at debug is
	//
	//	func(s int) slog.Level {
	//		if s == http.StatusConflict {
	//			return slog.LevelDebug
	//		}
	//		return httpx.StatusLevel(s, slog.LevelDebug)
	//	}
	//
	// A routine level that changes at runtime (*slog.LevelVar) is read inside Level.
	Level func(status int) slog.Level
}

// StatusClientClosedRequest is nginx's code for a client that closed the request before the answer; net/http has none.
// AccessLog logs it in place of a cancelled request's marked 5xx (MarkInterrupted); nothing sends it.
const StatusClientClosedRequest = 499

// StatusLevel is AccessLog's default level for a status: 5xx error, other 4xx warn, routine lines (status < 400,
// 401 for a signed-out browser, 404 for bots and scanners, 499 for an interrupted wait) routine.
func StatusLevel(status int, routine slog.Level) slog.Level {
	switch {
	case status >= 500:
		return slog.LevelError
	// 401 (a signed-out browser) and 404 (bots and scanners, most of a public site's traffic) are routine: at warn
	// they would bury the 4xx that point at a real problem. So is 499: a wait was cut short, nothing broke, and
	// a browser reload aborts every request in flight.
	case status >= 400 && status != http.StatusUnauthorized && status != http.StatusNotFound &&
		status != StatusClientClosedRequest:
		return slog.LevelWarn
	}
	return routine
}

// AccessLog writes one "http_request" line per request: request_id, ip, method, path (never the query, which carries
// OIDC codes and tokens), proto, status, duration_ms and user_agent. The id is echoed on the response and bound to
// the request context (logging.With), so every line the handler logs with that context carries it too; see
// AccessLogOptions for where it comes from.
//
// Level follows the status (StatusLevel): routine lines log at RoutineLevel, debug by default, so the access log is
// not noise at info. AccessLogOptions.Level replaces the rule. A handler adds its own fields to the line with
// LogAttrs. A service that does not wire AccessLog has no access log at all.
//
// A 5xx the handler marked as an interrupted wait (MarkInterrupted; ServerError does it) is logged as
// StatusClientClosedRequest with cancelled=true when the request's context is cancelled. Usually the client left. The
// server cancels the same way (a base context ended at shutdown, Serve's Close after a drain overrun): that lands here
// too, and its client may still have received the 5xx. An unmarked 5xx, a panic and a deadline the server set stay a
// 5xx.
func AccessLog(log *slog.Logger, opts AccessLogOptions) func(http.Handler) http.Handler {
	if log == nil {
		log = slog.Default()
	}
	header := opts.RequestIDHeader
	if header == "" {
		header = RequestIDHeader
	}
	clientIP := opts.ClientIP
	if clientIP == nil {
		clientIP = func(r *http.Request) string { return ClientIP(r, 0) }
	}
	level := opts.Level
	if level == nil {
		var routine slog.Leveler = slog.LevelDebug
		if opts.RoutineLevel != nil {
			routine = opts.RoutineLevel
		}
		// routine.Level() per request: a *slog.LevelVar may change at runtime.
		level = func(status int) slog.Level { return StatusLevel(status, routine.Level()) }
	}
	// Copies: a caller changing its slice later would race the requests.
	quiet, probe := slices.Clone(opts.Quiet), slices.Clone(opts.ProbePaths)
	if probe == nil {
		probe = DefaultProbePaths()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			var id string
			if !opts.NoRequestID {
				if opts.TrustRequestID {
					id = r.Header.Get(header)
				}
				if !requestIDRE.MatchString(id) {
					id = newRequestID()
				}
				w.Header().Set(header, id)
				ctx = context.WithValue(ctx, requestIDKey{}, id)
				ctx = logging.With(ctx, "request_id", id)
			}
			la := &lineAttrs{}
			ctx = context.WithValue(ctx, logAttrsKey{}, la)
			sw := NewStatusWriter(w)
			start := time.Now()
			defer func() {
				// A response dropped on its way out (Recover's ErrAbortHandler after a write, a ReverseProxy whose
				// client left) is marked aborted; the panic goes on to net/http untouched.
				p := recover()
				if p != nil {
					defer panic(p)
				}
				err, _ := p.(error)
				aborted := errors.Is(err, http.ErrAbortHandler)
				dur := time.Since(start)
				extra := la.take()
				// A handler that wrote nothing still answered 200: net/http sends it when the handler returns. A
				// hijacked connection left HTTP (a websocket's handshake goes out raw): 101, not a 200 never sent. A
				// panic net/http will answer by dropping the connection is a 500, not a success.
				status := sw.status
				switch {
				case status != 0:
				case sw.hijacked:
					status = http.StatusSwitchingProtocols
				case p != nil && !aborted:
					status = http.StatusInternalServerError
				default:
					status = http.StatusOK
				}
				// The context alone does not tell an interrupted wait from a fault the client did not stay for, so the
				// handler must have marked it. A panic is a fault, whatever was marked before it (Recover drops the
				// mark for the 500 it writes); a deadline is the server's own.
				cancelled := sw.interrupted && p == nil && status >= 500 &&
					errors.Is(r.Context().Err(), context.Canceled)
				if cancelled {
					status = StatusClientClosedRequest
				}
				if (slices.Contains(probe, r.URL.Path) && status != http.StatusNotFound) ||
					(slices.Contains(quiet, r.URL.Path) && status < 400) || (opts.Skip != nil && opts.Skip(r, status)) {
					return
				}
				lvl := level(status)
				ms := float64(dur.Microseconds()) / 1000
				ip := clientIP(r)
				path := r.URL.Path
				if opts.Path != nil {
					path = opts.Path(r)
				}
				attrs := make([]slog.Attr, 0, 8+len(extra))
				// The id goes in explicitly, on the unbound context: any handler shows it, none shows it twice.
				if id != "" {
					attrs = append(attrs, slog.String("request_id", id))
				}
				attrs = append(attrs,
					slog.String("ip", ip),
					slog.String("method", r.Method),
					slog.String("path", path),
					slog.String("proto", r.Proto),
					slog.Int("status", status),
					slog.Float64("duration_ms", math.Round(ms*10)/10),
					slog.String("user_agent", r.UserAgent()),
				)
				if opts.Attrs != nil {
					attrs = append(attrs, opts.Attrs(r, status)...)
				}
				if aborted {
					attrs = append(attrs, slog.Bool("aborted", true))
				}
				if cancelled {
					attrs = append(attrs, slog.Bool("cancelled", true))
				}
				attrs = append(attrs, extra...)
				log.LogAttrs(r.Context(), lvl, "http_request", attrs...)
				if opts.OnRecord != nil {
					opts.OnRecord(r, ip, status, dur)
				}
			}()
			next.ServeHTTP(statusReaderFrom{sw}, r.WithContext(ctx))
		})
	}
}

// Chain wraps h in mws, the first one outermost: Chain(h, a, b) is a(b(h)), so the list reads in request order.
func Chain(h http.Handler, mws ...func(http.Handler) http.Handler) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h
}

// Recover turns a handler panic into a logged stack and a 500, so one bad request never takes the process down. The
// 500 carries the header as it was when Recover's handler started: what the outer middleware set (security headers,
// the request id) stays, what the panicking handler set or changed is undone. So is what middleware inside Recover
// set: one whose header must reach the 500 (CORS) goes outside it. A handler's own http.ErrAbortHandler passes
// through, and a panic after the handler wrote becomes one, after the log line: net/http drops the response rather
// than end a cut-off body as a complete one (a body already whole goes too, as without Recover).
// Wrap it inside AccessLog, so the panic's line and the 500 carry the request id. RecoverWith takes the options.
func Recover(log *slog.Logger) func(http.Handler) http.Handler {
	return RecoverWith(log, RecoverOptions{})
}

// RecoverOptions shapes RecoverWith. The zero value is Recover.
type RecoverOptions struct {
	// Path is what the panic's line logs as the path; nil logs r.URL.Path. The same masker as
	// AccessLogOptions.Path: a secret in a path segment is kept out of this line too.
	Path func(*http.Request) string
}

// RecoverWith is Recover with o.
func RecoverWith(log *slog.Logger, o RecoverOptions) func(http.Handler) http.Handler {
	if log == nil {
		log = slog.Default()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sw := NewStatusWriter(w)
			// The header as the outer middleware left it: the 500 must not carry what the handler set before it
			// panicked (a CSV's Content-Disposition, its Cache-Control).
			snap := w.Header().Clone()
			defer func() {
				rec := recover()
				if rec == nil {
					return
				}
				if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
					panic(rec)
				}
				path := r.URL.Path
				if o.Path != nil {
					path = o.Path(r)
				}
				log.ErrorContext(r.Context(), "panic recovered", "panic", rec, "path", path,
					"stack", string(debug.Stack()))
				// Headers already sent: a 500 now would be a superfluous WriteHeader and an error body glued to the
				// handler's output, and returning would let net/http end the cut-off body as a complete response.
				// ErrAbortHandler aborts it (no closing chunk, an RST_STREAM) without net/http's own stack dump. A
				// hijacked connection has left HTTP: no 500 can go on it either.
				if sw.status != 0 || sw.hijacked {
					panic(http.ErrAbortHandler)
				}
				h := w.Header()
				clear(h)
				maps.Copy(h, snap)
				// This 500 is the panic's, not the interrupted wait the handler may have marked before it.
				setInterrupted(w, false)
				WriteError(w, http.StatusInternalServerError, "internal server error")
			}()
			next.ServeHTTP(statusReaderFrom{sw}, r)
		})
	}
}

// CrossOrigin refuses cross-origin browser mutations (Go 1.25's CrossOriginProtection). SameSite=Lax still sends a
// session cookie on a form POST from a sibling subdomain, so the cookie alone is no CSRF defence. A request with
// neither Sec-Fetch-Site nor Origin (curl, an agent) passes: it is not a browser riding a cookie. GET and HEAD are
// never checked, so an OIDC callback is unaffected.
func CrossOrigin(h http.Handler) http.Handler {
	return http.NewCrossOriginProtection().Handler(h)
}

// DefaultCSP suits an app that loads nothing from elsewhere: own scripts and styles, inline styles (Vite injects
// some), data: images, no framing.
const DefaultCSP = "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; " +
	"frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

// SecurityHeaders sets the baseline headers on every response: no sniffing, same-origin referrers, no framing, and
// csp as the Content-Security-Policy ("" means DefaultCSP). SecurityHeadersWith takes the rest.
func SecurityHeaders(csp string) func(http.Handler) http.Handler {
	return SecurityHeadersWith(SecurityOptions{CSP: csp})
}

// SecurityOptions shapes SecurityHeadersWith. The zero value is SecurityHeaders(""): DefaultCSP and no framing on
// every response.
type SecurityOptions struct {
	// CSP is the Content-Security-Policy, "" means DefaultCSP.
	CSP string
	// HTMLOnly sends CSP, X-Frame-Options and COOP only on active content: text/html and XML a browser opens
	// (XHTML, SVG, any +xml, text/xml, application/xml: a document there runs its script). The type is the
	// Content-Type the handler set, else the one net/http sniffs from a full 512-byte head; a response with no type
	// and less to sniff (a short first write, a header flushed before any body, an encoded one) counts as a page,
	// fail-closed; a handler that writes nothing sends net/http's empty 200 untouched. JSON or a raster image renders
	// nothing a policy could restrict.
	HTMLOnly bool
	// COOP is the Cross-Origin-Opener-Policy ("same-origin"), none when empty.
	COOP string
	// PermissionsPolicy is the Permissions-Policy ("camera=(), microphone=(), geolocation=()"): the browser features
	// the page, and anything it embeds, may never ask for. None when empty; sent with CSP (HTMLOnly applies).
	PermissionsPolicy string
	// HSTS sends Strict-Transport-Security with this max-age (lens: two years); 0 sends none. Browsers ignore it over
	// plain http, so it is safe behind a TLS-terminating proxy. Opt-in: once sent, a browser refuses http to the
	// host for max-age. Whole seconds; a positive value below one second panics (it would be max-age=0).
	HSTS time.Duration
	// HSTSSubdomains adds includeSubDomains.
	HSTSSubdomains bool
	// NoIndex marks the paths it matches X-Robots-Tag "noindex, nofollow" (an API prefix, the probes); a handler
	// setting its own X-Robots-Tag replaces it.
	NoIndex func(path string) bool
}

// SecurityHeadersWith sets the headers o describes. HTMLOnly's are added when the handler writes its header, so they
// see the Content-Type it set.
func SecurityHeadersWith(o SecurityOptions) func(http.Handler) http.Handler {
	if o.CSP == "" {
		o.CSP = DefaultCSP
	}
	hsts := ""
	if o.HSTS > 0 && o.HSTS < time.Second {
		// max-age counts seconds: this would send max-age=0, which tells the browser to forget HSTS.
		panic("httpx.SecurityHeadersWith: HSTS below one second (a unitless number is nanoseconds; use time.Hour*…)")
	}
	if o.HSTS > 0 {
		hsts = "max-age=" + strconv.FormatInt(int64(o.HSTS/time.Second), 10)
		if o.HSTSSubdomains {
			hsts += "; includeSubDomains"
		}
	}
	html := func(h http.Header) {
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", o.CSP)
		if o.COOP != "" {
			h.Set("Cross-Origin-Opener-Policy", o.COOP)
		}
		if o.PermissionsPolicy != "" {
			h.Set("Permissions-Policy", o.PermissionsPolicy)
		}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("Referrer-Policy", "same-origin")
			if hsts != "" {
				h.Set("Strict-Transport-Security", hsts)
			}
			// Set up front, so a handler's own (stricter) X-Robots-Tag replaces it.
			if o.NoIndex != nil && o.NoIndex(r.URL.Path) {
				h.Set("X-Robots-Tag", "noindex, nofollow")
			}
			if !o.HTMLOnly {
				html(h)
				next.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(&headerHook{ResponseWriter: w, hook: func(h http.Header, body []byte) {
				ct := h.Get("Content-Type")
				switch {
				// net/http sniffs an unset type from the first sniffLen bytes it buffers, which a handler may write
				// in pieces: only a head that long sniffs the same here. A shorter one may be the start of a page,
				// so it is decided as one; the headers cost a non-page nothing.
				case ct == "" && sniffs(h) && len(body) >= sniffLen:
					ct = http.DetectContentType(body)
				// No full head (headers flushed first, a short write, an encoded body): the type is unknown, so
				// assume a page.
				case ct == "":
					html(h)
					return
				}
				if active(ct) {
					html(h)
				}
			}}, r)
		})
	}
}

// active reports whether a browser may run script in a document of this type: HTML, and any XML opened directly
// (XHTML, SVG, +xml, text/xml and application/xml, which run script when their root is XHTML or SVG).
func active(contentType string) bool {
	mt, _, _ := strings.Cut(contentType, ";")
	mt = strings.ToLower(strings.TrimSpace(mt))
	return mt == "text/html" || mt == "text/xml" || mt == "application/xml" || strings.HasSuffix(mt, "+xml")
}

// headerHook runs hook once, just before the header is sent, with the first write's bytes when a write sends it.
// Flush sends the header too, so it fires the hook first: http.ResponseController and an http.Flusher assertion
// (server-sent events) both land there. An informational 1xx passes straight on: the decision waits for the final
// response. Hijack passes through: the connection leaves HTTP, no header is sent. Unwrap keeps the rest of
// http.ResponseController (deadlines) working.
type headerHook struct {
	http.ResponseWriter
	hook func(h http.Header, body []byte)
	done bool
}

// sniffs reports whether net/http types the response from its body: no Content-Type key (a nil value turns
// sniffing off), no Content-Encoding, no Transfer-Encoding.
func sniffs(h http.Header) bool {
	_, typed := h["Content-Type"]
	return !typed && h.Get("Content-Encoding") == "" && h.Get("Transfer-Encoding") == ""
}

func (w *headerHook) fire(body []byte) {
	if !w.done {
		w.done = true
		w.hook(w.Header(), body)
	}
}

func (w *headerHook) WriteHeader(code int) {
	if final(code) {
		w.fire(nil)
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *headerHook) Write(b []byte) (int, error) {
	if b == nil {
		b = []byte{}
	}
	w.fire(b)
	return w.ResponseWriter.Write(b)
}

// ReadFrom keeps the wrapped writer's ReadFrom (sendfile). Before the header, the first bytes go through Write, so
// the hook decides on them: a full sniffLen while net/http sniffs (it reads as much before it does), one read when
// it does not, so a typed stream is not held back.
func (w *headerHook) ReadFrom(src io.Reader) (int64, error) {
	return headThenReadFrom(w, w.ResponseWriter, headNeed(w.done, w.Header()), src)
}

// FlushError is what http.ResponseController.Flush calls.
func (w *headerHook) FlushError() error {
	w.fire(nil)
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// Flush serves the http.Flusher assertion.
func (w *headerHook) Flush() { _ = w.FlushError() }

// FlushPassesThrough: see StatusWriter's.
func (w *headerHook) FlushPassesThrough() {}

func (w *headerHook) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *headerHook) Unwrap() http.ResponseWriter { return w.ResponseWriter }
