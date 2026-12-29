package httpx

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/trick77/ship/kit/logging"
)

// StatusClientClosedRequest is nginx's 499: the client left before the answer. It is there for the access log, where
// a 500 would read as a failure. Only a client that closed just its sending side and still reads gets to see it.
const StatusClientClosedRequest = 499

// ClientGone reports whether r's client left: its context was cancelled. For a service with an error body of its own;
// ServerError asks it already. A deadline the server set (a timeout middleware) is no client leaving. Serve's Close
// after a drain overrun cancels the same way a client does; Serve's own error reports that overrun.
func ClientGone(r *http.Request) bool {
	return errors.Is(r.Context().Err(), context.Canceled)
}

// ServerError logs err and answers 500 with msg, so the cause stays in the log and the client gets a fixed phrase.
// Every 500 a handler sends goes through it, so none is silent. The line is "request failed" at error, with
// client_message and err; it carries the request id (AccessLog binds it to r's context), which joins it to the
// access line, so it logs no path: that line has the masked one.
//
// A request whose client went away (ClientGone) fails on whatever it was waiting for, with an error that hides the
// cancel (a database driver's interrupt reads like corruption). That one is "request cancelled" at info, with the
// cancel's cause next to err, and StatusClientClosedRequest instead of 500: the client left, nothing broke.
//
// The line goes to slog.Default, which logging.Setup installs. err is logged as it is: a cause that may embed a URL
// with a token in its query is the caller's to redact first.
func ServerError(w http.ResponseWriter, r *http.Request, err error, msg string) {
	ctx := r.Context()
	if ClientGone(r) {
		slog.InfoContext(ctx, "request cancelled", "cause", context.Cause(ctx).Error(), "client_message", msg,
			logging.Err(err))
		WriteError(w, StatusClientClosedRequest, msg)
		return
	}
	slog.ErrorContext(ctx, "request failed", "client_message", msg, logging.Err(err))
	WriteError(w, http.StatusInternalServerError, msg)
}
