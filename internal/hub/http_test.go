package hub

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func serve(t *testing.T, token string) (*Hub, *httptest.Server) {
	t.Helper()
	h := newHub(t)
	srv := httptest.NewServer((&Server{Hub: h, Token: token, Slice: 80 * time.Millisecond}).Handler())
	t.Cleanup(srv.Close)
	return h, srv
}

func call(t *testing.T, srv *httptest.Server, token, path string, q Request) (*http.Response, []byte) {
	t.Helper()
	body, _ := json.Marshal(q)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+path, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	return res, data
}

func TestHTTPRequiresTheToken(t *testing.T) {
	_, srv := serve(t, "a-long-shared-token")
	for _, token := range []string{"", "wrong"} {
		if res, _ := call(t, srv, token, "/v1/do", Request{Op: "ping"}); res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("token %q: %s", token, res.Status)
		}
	}
	if res, data := call(t, srv, "a-long-shared-token", "/v1/do", Request{Op: "ping"}); res.StatusCode != 200 || !strings.Contains(string(data), "version") {
		t.Fatalf("ping: %s %s", res.Status, data)
	}
	res, err := http.Get(srv.URL + "/healthz")
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("health needs no token: %v", err)
	}
	res.Body.Close()
	if res, err = http.Get(srv.URL + "/metrics"); err != nil || res.StatusCode != http.StatusUnauthorized {
		t.Fatal("metrics must need the token")
	}
	res.Body.Close()
}

func TestHTTPErrorsCarryCodes(t *testing.T) {
	_, srv := serve(t, "")
	res, data := call(t, srv, "", "/v1/do", Request{Op: "status", Room: "r-000000000000"})
	var failure struct {
		Error Error `json:"error"`
	}
	if json.Unmarshal(data, &failure); res.StatusCode != http.StatusNotFound || failure.Error.Code != NotFound {
		t.Fatalf("%s %s", res.Status, data)
	}
	if res, _ = call(t, srv, "", "/v1/do", Request{Op: "open", Text: "no credential"}); res.StatusCode != http.StatusForbidden {
		t.Fatalf("missing credential: %s", res.Status)
	}
	big := Request{Op: "ping", Text: strings.Repeat("x", maxBody)}
	if res, _ = call(t, srv, "", "/v1/do", big); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized body: %s", res.Status)
	}
}

func TestHTTPLongPollIsSliced(t *testing.T) {
	h, srv := serve(t, "")
	room := do(t, h, Request{Op: "open", Actor: who("host"), Text: "goal"}).Room.Room
	do(t, h, Request{Op: "join", Actor: who("peer"), Room: room, Name: "peer"})
	began := time.Now()
	_, data := call(t, srv, "", "/v1/do", Request{Op: "read", Actor: who("peer"), Room: room, WaitMS: 60000})
	var out Response
	if json.Unmarshal(data, &out); out.Inbox == nil || out.Inbox.Status != "waiting" || time.Since(began) > 5*time.Second {
		t.Fatalf("a long wait should come back as a slice: %s after %s", data, time.Since(began))
	}
	// A wait that fits in one slice is the caller's whole wait and reports a timeout.
	_, data = call(t, srv, "", "/v1/do", Request{Op: "read", Actor: who("peer"), Room: room, WaitMS: 30})
	if json.Unmarshal(data, &out); out.Inbox.Status != "timeout" {
		t.Fatalf("short wait: %s", data)
	}
	_, data = call(t, srv, "", "/metrics", Request{})
	if res, _ := http.Get(srv.URL + "/metrics"); res != nil {
		data, _ = io.ReadAll(res.Body)
		res.Body.Close()
	}
	if !strings.Contains(string(data), `aside_requests_total{op="read"} 2`) || !strings.Contains(string(data), "aside_rooms 1") {
		t.Fatalf("metrics: %s", data)
	}
}

func TestHTTPStreamEndsExplicitly(t *testing.T) {
	h, srv := serve(t, "")
	room := do(t, h, Request{Op: "open", Actor: who("host"), Text: "goal"}).Room.Room
	body, _ := json.Marshal(Request{Op: "watch", Room: room})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/stream", bytes.NewReader(body))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	lines := bufio.NewScanner(res.Body)
	next := func() string {
		for lines.Scan() {
			if text := strings.TrimSpace(lines.Text()); text != "" {
				return text
			}
		}
		return ""
	}
	if line := next(); !strings.Contains(line, `"kind":"open"`) {
		t.Fatalf("first line: %s", line)
	}
	time.Sleep(200 * time.Millisecond) // long enough for a keep-alive line, which next skips
	do(t, h, Request{Op: "close", Actor: who("host"), Room: room})
	if line := next(); !strings.Contains(line, `"kind":"close"`) {
		t.Fatalf("close line: %s", line)
	}
	if line := next(); line != `{"end":true}` {
		t.Fatalf("a finished stream must say so: %q", line)
	}
	if _, data := call(t, srv, "", "/v1/stream", Request{Op: "watch", Room: "r-000000000000"}); !strings.Contains(string(data), NotFound) {
		t.Fatalf("a stream that cannot start: %s", data)
	}
}
