// Package httpx is the HTTP plumbing every service repeats: JSON responses and bounded JSON request bodies, the
// logged 500, ETag revalidation, health probes, the server lifecycle, the container healthcheck and the middleware
// chain (access log with request id, panic recovery, cross-origin protection, security headers, a body limit).
// net/http only.
package httpx

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/trick77/ship/kit/logging"
)

// WriteJSON writes v as JSON with status. Never cached: API bodies describe state that a cached copy would misreport,
// and some carry freshly minted secrets. A v that JSON cannot hold (NaN, a channel) is logged and answered with a 500.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		slog.Error("encode response", "value_type", fmt.Sprintf("%T", v), logging.Err(err))
		WriteError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}

// WriteError writes the canonical error body, {"error": msg}. msg reaches the client: an internal detail belongs in
// the log, the client gets a fixed phrase.
func WriteError(w http.ResponseWriter, status int, msg string) {
	WriteJSON(w, status, map[string]string{"error": msg})
}

// SetRetryAfter sets the Retry-After header to d in whole seconds, rounded up and never below one. Rounded up, because
// a client obeying 179 for a 179.5 s block comes back early into a second 429; never below one, because
// "Retry-After: 0" reads as "retry now". Call it before WriteHeader, for a 429 or 503 with a body of your own.
func SetRetryAfter(w http.ResponseWriter, d time.Duration) {
	secs := max(int64(math.Ceil(d.Seconds())), 1)
	w.Header().Set("Retry-After", strconv.FormatInt(secs, 10))
}

// TooManyRequests writes a 429 with SetRetryAfter's Retry-After. The body is WriteError's, "rate limited".
func TooManyRequests(w http.ResponseWriter, retryAfter time.Duration) {
	SetRetryAfter(w, retryAfter)
	WriteError(w, http.StatusTooManyRequests, "rate limited")
}
