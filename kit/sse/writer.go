// Package sse is server-sent events: a Writer that frames and flushes events on one response, and a Hub that fans
// values out to every open stream. net/http only; it works behind httpx's middleware, whose writers flush through.
//
// A handler refuses what it must refuse (a subscriber cap, nothing to stream) before Open: Open sends the 200, and
// after it every failure is an event or a closed stream, never a status. Mount the hub's Close on shutdown
// (srv.RegisterOnShutdown(hub.Close)): an open stream is never idle, so Shutdown would otherwise wait out its timeout.
//
// A handler's loop selects on the request context, its hub channel and the Writer's Done: a client that leaves
// behind a proxy may never cancel the request, and a failed write (a keepalive, most often) is how the stream finds
// out.
package sse

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ErrNoFlush is Open's refusal of a writer that cannot flush: every event would sit in a buffer, a slow way of
// delivering nothing. Nothing is sent, so the caller can still answer 500.
var ErrNoFlush = errors.New("sse: response writer cannot flush")

// ErrClosed is a write to a stream after Close, or after a write failed.
var ErrClosed = errors.New("sse: stream closed")

// ErrEventName is Send's refusal of an event name with a newline, which would end the event's field early, and
// HeartbeatEvent's of that or an empty name.
var ErrEventName = errors.New("sse: bad event name")

// WriteTimeout bounds each write and its flush. httpx.NewServer sets no WriteTimeout (it would cut every stream),
// so without this a client that stops reading but keeps the connection open blocks a write, and the handler, for
// good. A write that runs past it fails and ends the stream. The deadline is cleared once the write is through:
// HTTP/2 resets a stream whose deadline passes even with nothing pending, so one left armed would cut every stream
// that stays quiet that long, and on HTTP/1.1 it would outlive the response on a keep-alive connection.
const WriteTimeout = 10 * time.Second

// Writer is one event stream. Its writes are serialized: the handler, a heartbeat and a goroutine the handler started
// may all send. Close it when the handler returns (defer): a write to a response whose handler has returned races
// net/http's own cleanup, so after Close every write is refused with ErrClosed instead. The first failed write closes
// the stream too, and Done says so.
type Writer struct {
	w       http.ResponseWriter
	rc      *http.ResponseController
	mu      sync.Mutex
	closed  bool
	done    chan struct{} // closed with the stream
	last    time.Time     // the last write, which holds the heartbeat off
	stop    chan struct{} // the heartbeat's, nil when none runs
	stopped chan struct{}
}

// Open starts the stream: the event-stream headers, the 200, and a flush, so the client's EventSource (or fetch
// reader) opens at once. Only ErrNoFlush comes before the 200; any other error is a failed flush after it, and the
// handler just returns. Cache-Control is no-store, as for every API body: a stream describes live state.
// X-Accel-Buffering: no turns off nginx's response buffering, which would batch events; Traefik does not buffer a
// response unless a buffering middleware is configured, and must not be for a stream.
func Open(w http.ResponseWriter) (*Writer, error) {
	if !canFlush(w) {
		return nil, ErrNoFlush
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	s := &Writer{w: w, rc: http.NewResponseController(w), done: make(chan struct{}), last: time.Now()}
	s.arm()
	w.WriteHeader(http.StatusOK)
	err := s.rc.Flush()
	s.disarm()
	if err != nil {
		return nil, err
	}
	return s, nil
}

// canFlush reports whether a flush through w can succeed, checked before anything is sent. It takes the first writer
// in the Unwrap chain that flushes by itself, as http.ResponseController does. httpx's wrappers (FlushPassesThrough)
// only hand the flush down, so their Flush proves nothing: over a writer that cannot flush the 200 would go out and
// only the first flush fail.
func canFlush(w http.ResponseWriter) bool {
	for w != nil {
		_, passes := w.(interface{ FlushPassesThrough() })
		if !passes {
			switch w.(type) {
			case http.Flusher, interface{ FlushError() error }:
				return true
			}
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return false
		}
		w = u.Unwrap()
	}
	return false
}

// arm sets WriteTimeout for the write about to run, disarm clears it after. A writer without deadlines (a test
// recorder) has nothing to set.
func (s *Writer) arm()    { _ = s.rc.SetWriteDeadline(time.Now().Add(WriteTimeout)) }
func (s *Writer) disarm() { _ = s.rc.SetWriteDeadline(time.Time{}) }

// Send writes one event and flushes it. event "" sends an unnamed one (the client's "message"). data may hold
// newlines: each line goes out as its own data: field, which the client joins back with "\n"; a bare newline in a
// single field would end the event early. An event name with a newline is refused with ErrEventName.
func (s *Writer) Send(event, data string) error {
	return s.SendEvents([]Event{{Name: event, Data: data}})
}

// Event is one event of SendEvents, framed as Send frames its arguments.
type Event struct {
	Name string
	Data string
}

// SendEvents writes events in one write and one flush: a backlog (a client catching up on a stream it reattached to)
// arrives at once instead of as one network write, and one client render, per event. The batch shares one
// WriteTimeout, so a caller bounds its size for the slowest link it serves. An event name with a newline refuses the
// whole batch with ErrEventName, nothing sent; an empty batch sends nothing.
func (s *Writer) SendEvents(events []Event) error {
	if len(events) == 0 {
		return nil
	}
	var b strings.Builder
	for _, e := range events {
		if strings.ContainsAny(e.Name, "\r\n") {
			return ErrEventName
		}
		if e.Name != "" {
			b.WriteString("event: " + e.Name + "\n")
		}
		data := strings.ReplaceAll(e.Data, "\r\n", "\n")
		data = strings.ReplaceAll(data, "\r", "\n")
		for line := range strings.SplitSeq(data, "\n") {
			b.WriteString("data: " + line + "\n")
		}
		b.WriteString("\n")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.write(b.String())
}

// SendJSON sends v marshalled as the event's data.
func (s *Writer) SendJSON(event string, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.Send(event, string(body))
}

// write sends frame and flushes it, s.mu held. A failure closes the stream: the connection is no longer one an event
// can follow on.
func (s *Writer) write(frame string) error {
	if s.closed {
		return ErrClosed
	}
	s.arm()
	_, err := s.w.Write([]byte(frame))
	if err == nil {
		err = s.rc.Flush()
	}
	s.disarm()
	if err != nil {
		s.shut()
		return err
	}
	s.last = time.Now()
	return nil
}

// shut marks the stream closed and closes Done, s.mu held.
func (s *Writer) shut() {
	if !s.closed {
		s.closed = true
		close(s.done)
	}
}

// Done is closed when the stream is: by Close, or by a failed write, the heartbeat's included. A handler selects on
// it to learn that its reader left.
func (s *Writer) Done() <-chan struct{} { return s.done }

// Heartbeat sends a comment line (": keepalive") whenever the stream has been silent for interval, until the stream
// closes. Proxies drop a connection that stays quiet too long (a load balancer's idle timeout), and a write to a
// client that is gone fails, which closes the stream (Done): how a stream with nothing to send learns its reader
// left. A stream that sends more often than interval never gets one. A second call, a non-positive interval or a
// closed stream starts nothing.
func (s *Writer) Heartbeat(interval time.Duration) {
	s.heartbeat(interval, ": keepalive\n\n")
}

// HeartbeatEvent is Heartbeat with a named event of empty data ("event: <name>" and an empty data field) in place
// of the comment. EventSource never shows a comment to the page, so a client that watches its stream for silence
// (a proxy that buffers the response passes the 200 and then nothing) needs an event it can listen to. The empty
// data field still dispatches: the spec's data buffer is then a newline, not empty.
//
// Like Heartbeat it fires only after interval of silence: a busy stream never sends one, so the client's silence
// timer resets on every event, not on this name alone. A fetch reader that hands every event to one callback
// skips this name before it parses the data.
//
// An empty name (the client's "message", which a page parses as data) or one with a newline is refused with
// ErrEventName, nothing started; a second call, a non-positive interval or a closed stream starts nothing.
func (s *Writer) HeartbeatEvent(interval time.Duration, name string) error {
	if name == "" || strings.ContainsAny(name, "\r\n") {
		return ErrEventName
	}
	s.heartbeat(interval, "event: "+name+"\ndata:\n\n")
	return nil
}

func (s *Writer) heartbeat(interval time.Duration, frame string) {
	if interval <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.stop != nil {
		return
	}
	s.stop, s.stopped = make(chan struct{}), make(chan struct{})
	go s.beat(interval, frame, s.stop, s.stopped)
}

// beat sleeps until interval after the last write, so the silence never exceeds interval (a fixed ticker would let
// it run to nearly twice that), and stops with the stream.
func (s *Writer) beat(interval time.Duration, frame string, stop <-chan struct{}, stopped chan<- struct{}) {
	defer close(stopped)
	t := time.NewTimer(interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		s.mu.Lock()
		if since := time.Since(s.last); since < interval {
			t.Reset(interval - since)
			s.mu.Unlock()
			continue
		}
		err := s.write(frame)
		s.mu.Unlock()
		if err != nil {
			return
		}
		t.Reset(interval)
	}
}

// Close shuts the stream to further writes and stops the heartbeat, returning once it has stopped: every caller
// waits, so no keepalive is still writing when a handler returns. Safe to call more than once, concurrently, and
// after a failed write.
func (s *Writer) Close() {
	s.mu.Lock()
	s.shut()
	stop, stopped := s.stop, s.stopped
	s.stop = nil // stopped stays, for a later caller to wait on
	s.mu.Unlock()
	if stop != nil {
		close(stop)
	}
	if stopped != nil {
		<-stopped
	}
}
