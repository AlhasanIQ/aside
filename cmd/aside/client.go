package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AlhasanIQ/aside/internal/hub"
)

// A client reaches a hub: the state directory on this machine, or a daemon.
// Both speak hub.Request, so every command behaves the same either way.
type client interface {
	do(ctx context.Context, q *hub.Request) (*hub.Response, error)
	stream(ctx context.Context, q *hub.Request, emit func(any) error) error
	where() string
	close()
}

type hubConfig struct {
	URL   string `json:"url"`
	Token string `json:"token,omitempty"`
}

func configPath(home string) string { return filepath.Join(home, "hub.json") }

// loadConfig returns the remote hub to use, or nil for the local one.
// ASIDE_URL overrides a saved connection; ASIDE_URL=local forces the local hub.
func loadConfig(home string) (*hubConfig, error) {
	if env := os.Getenv("ASIDE_URL"); env != "" {
		if env == "local" {
			return nil, nil
		}
		return &hubConfig{URL: strings.TrimRight(env, "/"), Token: os.Getenv("ASIDE_TOKEN")}, nil
	}
	data, err := os.ReadFile(configPath(home))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c hubConfig
	if err = json.Unmarshal(data, &c); err != nil || c.URL == "" {
		return nil, fmt.Errorf("%s is not a valid hub connection; run aside connect URL again", configPath(home))
	}
	if env := os.Getenv("ASIDE_TOKEN"); env != "" {
		c.Token = env
	}
	return &c, nil
}

func newClient(home string) (client, error) {
	cfg, err := loadConfig(home)
	if err != nil {
		return nil, err
	}
	if cfg != nil {
		return &remote{cfg: *cfg, http: &http.Client{}}, nil
	}
	return &local{home: home}, nil
}

type local struct {
	home string
	hub  *hub.Hub
}

func (l *local) open() (*hub.Hub, error) {
	if l.hub == nil {
		h, err := hub.Open(l.home)
		if err != nil {
			return nil, fmt.Errorf("cannot use the state directory %s: %w\n%s", l.home, err, sandboxHint)
		}
		l.hub = h
	}
	return l.hub, nil
}

func (l *local) where() string { return l.home }

func (l *local) close() {
	if l.hub != nil {
		l.hub.Close()
	}
}

func (l *local) do(ctx context.Context, q *hub.Request) (*hub.Response, error) {
	h, err := l.open()
	if err != nil {
		return nil, err
	}
	return h.Do(ctx, q)
}

func (l *local) stream(ctx context.Context, q *hub.Request, emit func(any) error) error {
	h, err := l.open()
	if err != nil {
		return err
	}
	return h.Stream(ctx, q, emit)
}

type remote struct {
	cfg  hubConfig
	http *http.Client
}

func (r *remote) where() string { return r.cfg.URL }
func (r *remote) close()        { r.http.CloseIdleConnections() }

func token() string { return rand.Text()[:16] }

func (r *remote) post(ctx context.Context, path string, q *hub.Request) (*http.Response, error) {
	body, err := json.Marshal(q)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.cfg.URL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if r.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+r.cfg.Token)
	}
	res, err := r.http.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode == http.StatusOK {
		return res, nil
	}
	defer res.Body.Close()
	var failure struct {
		Error *hub.Error `json:"error"`
	}
	data, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if json.Unmarshal(data, &failure) == nil && failure.Error != nil {
		return nil, failure.Error
	}
	return nil, &hub.Error{Code: hub.Unavailable, Msg: fmt.Sprintf("%s answered %s; is that an Aside hub?", r.cfg.URL, res.Status)}
}

// retryable reports whether a failed request may be sent again. Every
// operation but open is safe to repeat: posts carry a retry key and reads a
// nonce. An open is repeated only if it never left this machine.
func retryable(q *hub.Request, err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var he *hub.Error
	if errors.As(err, &he) {
		return he.Code == hub.Unavailable
	}
	if q.Op != "open" {
		return true
	}
	var ne *net.OpError
	return errors.As(err, &ne) && ne.Op == "dial"
}

func (r *remote) once(ctx context.Context, q *hub.Request) (*hub.Response, error) {
	res, err := r.post(ctx, "/v1/do", q)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var out hub.Response
	if err = json.NewDecoder(res.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("unreadable reply from %s: %w", r.cfg.URL, err)
	}
	return &out, nil
}

func (r *remote) do(ctx context.Context, q *hub.Request) (*hub.Response, error) {
	if q.Op == "post" && q.Key == "" {
		q.Key = token()
	}
	if (q.Op == "read" || q.Op == "join") && q.Nonce == "" && !q.Again {
		q.Nonce = token()
	}
	wait := time.Duration(q.WaitMS) * time.Millisecond
	end := time.Now().Add(wait)
	backoff := 200 * time.Millisecond
	for attempt := 1; ; attempt++ {
		if wait > 0 {
			q.WaitMS = max(time.Until(end).Milliseconds(), 1)
		}
		res, err := r.once(ctx, q)
		switch {
		case err == nil:
			// The hub answers a long wait in slices; keep asking until this caller's own deadline.
			sliced := (res.Inbox != nil && res.Inbox.Status == "waiting") || (q.Op == "seats" && q.Unread && wait > 0 && len(res.Seats) == 0)
			if !sliced {
				return res, nil
			}
			if !time.Now().Before(end) {
				if res.Inbox != nil {
					res.Inbox.Status = "timeout"
				}
				return res, nil
			}
			attempt, backoff = 0, 200*time.Millisecond
			continue
		case !retryable(q, err):
			return nil, err
		case wait > 0 && time.Now().Before(end):
			// A hub that restarts mid-wait is waited out.
		case attempt >= 4:
			return nil, fmt.Errorf("cannot reach the hub at %s: %w", r.cfg.URL, err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*3, 10*time.Second)
	}
}

func (r *remote) stream(ctx context.Context, q *hub.Request, emit func(any) error) error {
	backoff := time.Second
	connected := false
	for {
		res, err := r.post(ctx, "/v1/stream", q)
		if err == nil {
			connected, backoff = true, time.Second
			err = r.consume(res, q, emit)
			if err == nil {
				return nil
			}
		}
		var he *hub.Error
		var stop stopStream
		if errors.As(err, &stop) {
			return stop.err
		}
		if errors.Is(err, context.Canceled) || (errors.As(err, &he) && he.Code != hub.Unavailable) || !connected {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 15*time.Second)
	}
}

// stopStream carries an error from the consumer of a stream, which ends it for good.
type stopStream struct{ err error }

func (s stopStream) Error() string { return s.err.Error() }

func (r *remote) consume(res *http.Response, q *hub.Request, emit func(any) error) error {
	defer res.Body.Close()
	lines := bufio.NewReaderSize(res.Body, 64<<10)
	for {
		line, err := lines.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var control struct {
				Error *hub.Error `json:"error"`
				End   bool       `json:"end"`
			}
			if json.Unmarshal(line, &control) == nil {
				if control.Error != nil {
					return control.Error
				}
				if control.End {
					return nil
				}
			}
			var v any
			if q.Op == "watch" {
				var e hub.Event
				if json.Unmarshal(line, &e) != nil {
					continue
				}
				q.After, v = e.Seq, e // a reconnect resumes after the last event seen
			} else {
				var s hub.Seat
				if json.Unmarshal(line, &s) != nil {
					continue
				}
				v = s
			}
			if eerr := emit(v); eerr != nil {
				return stopStream{eerr}
			}
		}
		if errors.Is(err, io.EOF) {
			return io.ErrUnexpectedEOF // the hub ends a finished stream with an end line; this one was cut
		}
		if err != nil {
			return err
		}
	}
}

func saveConfig(home string, c hubConfig) error {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(c, "", "  ")
	return os.WriteFile(configPath(home), append(data, '\n'), 0o600)
}

func checkURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", usagef("a hub address looks like https://host:7433 or http://127.0.0.1:7433; got %q", raw)
	}
	return strings.TrimRight(u.String(), "/"), nil
}
