package hub

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Server exposes a Hub over HTTP.
//
//	POST /v1/do      one Request, one Response
//	POST /v1/stream  one Request, then one JSON value per line, ending with {"end":true}
//	GET  /healthz    liveness, no credentials
//	GET  /metrics    Prometheus text
//
// A wait longer than Slice is answered with status "waiting" after Slice, and
// the client asks again. No request outlives a proxy's idle timeout, and a
// client that vanished is noticed within one slice.
type Server struct {
	Hub        *Hub
	Token      string        // shared hub token; empty admits every caller
	Slice      time.Duration // longest single long-poll; default 50s
	MaxWaiters int64         // blocked requests and the participants they follow; default 4096
	// WriteWindow is how long a client may take to accept one write before its request is dropped; default 30s.
	WriteWindow time.Duration
	Log         *slog.Logger

	held atomic.Int64 // waiting slots in use
}

const maxBody = 64 << 10

// admit reserves n waiting slots, or reports that the hub is full. Each blocked
// request holds a connection, a goroutine and a file watch, and each participant
// a listener follows holds one more open file.
func (s *Server) admit(n int64) (release func(), ok bool) {
	if s.held.Add(n) > s.MaxWaiters {
		s.held.Add(-n)
		return nil, false
	}
	return func() { s.held.Add(-n) }, true
}

// Handler returns the server's routes.
func (s *Server) Handler() http.Handler {
	if s.Slice <= 0 {
		s.Slice = 50 * time.Second
	}
	if s.MaxWaiters <= 0 {
		s.MaxWaiters = 4096
	}
	if s.WriteWindow <= 0 {
		s.WriteWindow = 30 * time.Second
	}
	if s.Log == nil {
		s.Log = slog.New(slog.DiscardHandler)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	mux.HandleFunc("GET /metrics", s.auth(s.metrics))
	mux.HandleFunc("POST /v1/do", s.auth(s.do))
	mux.HandleFunc("POST /v1/stream", s.auth(s.stream))
	return mux
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.Token != "" {
			got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(s.Token)) != 1 {
				writeError(w, http.StatusUnauthorized, fail(Denied, "this hub requires its token; run aside connect URL with the token"))
				return
			}
		}
		next(w, r)
	}
}

func statusOf(err error) int {
	var e *Error
	if !errors.As(err, &e) {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return http.StatusServiceUnavailable
		}
		return http.StatusInternalServerError
	}
	switch e.Code {
	case Invalid:
		return http.StatusBadRequest
	case NotFound:
		return http.StatusNotFound
	case Denied:
		return http.StatusForbidden
	case Conflict:
		return http.StatusConflict
	case Gone:
		return http.StatusGone
	case Limit:
		return http.StatusTooManyRequests
	case Unavailable:
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

func writeError(w http.ResponseWriter, status int, err error) {
	var e *Error
	if !errors.As(err, &e) {
		e = &Error{Code: "internal", Msg: "the hub could not complete the request"}
		if status == http.StatusServiceUnavailable {
			e = &Error{Code: Unavailable, Msg: "the hub is restarting; try again"}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]*Error{"error": e})
}

func (s *Server) decode(w http.ResponseWriter, r *http.Request) (*Request, bool) {
	var q Request
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&q); err != nil {
		writeError(w, http.StatusBadRequest, fail(Invalid, "the request body is not a valid operation"))
		return nil, false
	}
	return &q, true
}

func (s *Server) do(w http.ResponseWriter, r *http.Request) {
	q, ok := s.decode(w, r)
	if !ok {
		return
	}
	began := time.Now()
	if wait := time.Duration(q.WaitMS) * time.Millisecond; wait > 0 {
		release, ok := s.admit(1 + int64(len(q.Actors)))
		if !ok {
			writeError(w, http.StatusServiceUnavailable, fail(Unavailable, "the hub has too many waiting requests; try again"))
			return
		}
		defer release()
		if wait > s.Slice {
			q.WaitMS, q.sliced = s.Slice.Milliseconds(), true
		}
	}
	res, err := s.Hub.Do(r.Context(), q)
	// A long-poll may have outlived any earlier deadline; give the answer its own.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(s.WriteWindow))
	if err != nil {
		status := statusOf(err)
		if status >= 500 && status != http.StatusServiceUnavailable {
			s.Log.Error("request failed", "op", q.Op, "room", q.Room, "err", err)
		}
		writeError(w, status, err)
		return
	}
	s.Log.Debug("request", "op", q.Op, "room", q.Room, "ms", time.Since(began).Milliseconds())
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	q, ok := s.decode(w, r)
	if !ok {
		return
	}
	release, ok := s.admit(1 + int64(len(q.Actors)))
	if !ok {
		writeError(w, http.StatusServiceUnavailable, fail(Unavailable, "the hub has too many waiting requests; try again"))
		return
	}
	defer release()
	rc := http.NewResponseController(w)
	var mu sync.Mutex
	started, finished := false, false
	line := func(v any) error {
		mu.Lock()
		defer mu.Unlock()
		if finished {
			return context.Canceled // the handler has returned; the writer is no longer ours
		}
		if !started {
			w.Header().Set("Content-Type", "application/x-ndjson")
			started = true
		}
		// A client that stops reading must not hold the stream, and its slot, for ever.
		_ = rc.SetWriteDeadline(time.Now().Add(s.WriteWindow))
		var err error
		if v == nil {
			_, err = w.Write([]byte("\n"))
		} else {
			err = json.NewEncoder(w).Encode(v)
		}
		if err == nil {
			err = rc.Flush()
		}
		// The deadline bounds one write. Left armed, it would end a healthy idle stream.
		_ = rc.SetWriteDeadline(time.Time{})
		return err
	}
	// A blank line every slice keeps idle proxies from closing the stream and finds dead clients.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		t := time.NewTicker(s.Slice)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if line(nil) != nil {
					cancel()
					return
				}
			}
		}
	}()
	err := s.Hub.Stream(ctx, q, line)
	mu.Lock()
	defer mu.Unlock()
	finished = true
	_ = rc.SetWriteDeadline(time.Now().Add(s.WriteWindow))
	var e *Error
	switch {
	case err == nil:
		// An explicit end line tells a finished stream from a cut connection.
		_ = json.NewEncoder(w).Encode(map[string]bool{"end": true})
	case errors.Is(err, context.Canceled):
	case !started:
		writeError(w, statusOf(err), err)
	case errors.As(err, &e):
		_ = json.NewEncoder(w).Encode(map[string]*Error{"error": e})
	default:
		_ = json.NewEncoder(w).Encode(map[string]*Error{"error": {Code: "internal", Msg: "the stream failed"}})
	}
}

func (s *Server) metrics(w http.ResponseWriter, _ *http.Request) {
	st := &s.Hub.Stats
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintf(w, "# TYPE aside_build_info gauge\naside_build_info{version=%q} 1\n", Version)
	fmt.Fprintf(w, "# TYPE aside_uptime_seconds gauge\naside_uptime_seconds %d\n", int(time.Since(st.start).Seconds()))
	fmt.Fprintf(w, "# TYPE aside_waiters gauge\naside_waiters %d\n", st.waiters.Load())
	rooms, boards := 0, 0
	if list, err := os.ReadDir(s.Hub.dir("")); err == nil {
		for _, e := range list {
			if ValidBoard(e.Name()) {
				boards++
			} else if ValidRoom(e.Name()) {
				rooms++
			}
		}
	}
	fmt.Fprintf(w, "# TYPE aside_rooms gauge\naside_rooms %d\n# TYPE aside_boards gauge\naside_boards %d\n", rooms, boards)
	fmt.Fprintf(w, "# TYPE aside_errors_total counter\naside_errors_total %d\n# TYPE aside_requests_total counter\n", st.errors.Load())
	ops := st.Ops()
	names := make([]string, 0, len(ops))
	for op := range ops {
		names = append(names, op)
	}
	sort.Strings(names)
	for _, op := range names {
		fmt.Fprintf(w, "aside_requests_total{op=%q} %d\n", op, ops[op])
	}
}
