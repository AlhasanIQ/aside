package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AlhasanIQ/aside/internal/hub"
)

// hubToken reads the shared token from a file, creating the file on first use.
func hubToken(path string) (token string, created bool, err error) {
	if path == "" {
		return os.Getenv("ASIDE_TOKEN"), false, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		token = rand.Text() + rand.Text()
		if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return "", false, err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return "", false, err
		}
		if _, err = f.WriteString(token + "\n"); err == nil {
			err = f.Sync()
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		return token, true, err
	}
	if err != nil {
		return "", false, err
	}
	if token = strings.TrimSpace(string(data)); len(token) < 16 {
		return "", false, fmt.Errorf("the token in %s is shorter than 16 characters", path)
	}
	return token, false, nil
}

func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func runServe(ctx context.Context, a *app, args []string) error {
	if err := a.noArgs(args); err != nil {
		return err
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(a.f.logLevel)); err != nil {
		return usagef("--log is debug, info, warn or error")
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	token, created, err := hubToken(a.f.tokenFile)
	if err != nil {
		return err
	}
	if token == "" && !loopback(a.f.listen) {
		return usagef("listening on %s exposes the hub beyond this machine: give it a token with --token-file PATH (created if missing)", a.f.listen)
	}
	if (a.f.tlsCert == "") != (a.f.tlsKey == "") {
		return usagef("--tls-cert and --tls-key go together")
	}
	h, err := hub.Open(a.id.home)
	if err != nil {
		return err
	}
	defer h.Close()
	h.MaxRooms = a.f.maxRooms
	srv := &http.Server{
		Addr:              a.f.listen,
		Handler:           (&hub.Server{Hub: h, Token: token, Log: log}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		// Requests share the process context, so a shutdown ends every long-poll at once
		// and its client asks again when the hub is back.
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	ln, err := net.Listen("tcp", a.f.listen)
	if err != nil {
		return err
	}
	tls := a.f.tlsCert != ""
	log.Info("hub listening", "addr", ln.Addr().String(), "tls", tls, "token", token != "", "state", h.Root(), "version", hub.Version, "retain", a.f.retain.String())
	if created {
		log.Info("created the hub token; give it to clients with aside connect", "file", a.f.tokenFile)
	}
	if !tls && !loopback(a.f.listen) {
		log.Warn("serving plain HTTP beyond this machine: keep it on a private network or behind a TLS proxy")
	}
	if a.f.retain > 0 {
		go func() {
			for {
				n, unreadable, err := h.Prune(a.f.retain)
				if err != nil {
					log.Warn("prune failed", "err", err)
				} else if n > 0 {
					log.Info("pruned ended rooms", "removed", n)
				}
				if len(unreadable) > 0 {
					log.Warn("rooms that could not be read were left in place", "rooms", unreadable)
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Hour):
				}
			}
		}()
	}
	failed := make(chan error, 1)
	go func() {
		if tls {
			failed <- srv.ServeTLS(ln, a.f.tlsCert, a.f.tlsKey)
		} else {
			failed <- srv.Serve(ln)
		}
	}()
	select {
	case err = <-failed:
		return err
	case <-ctx.Done():
	}
	log.Info("hub stopping")
	stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err = srv.Shutdown(stop); err != nil {
		return srv.Close()
	}
	return nil
}

func runConnect(ctx context.Context, a *app, args []string) error {
	if len(args) != 1 {
		return usagef("usage: aside connect URL [--token-file FILE]")
	}
	addr, err := checkURL(args[0])
	if err != nil {
		return err
	}
	cfg := hubConfig{URL: addr, Token: os.Getenv("ASIDE_TOKEN")}
	switch a.f.tokenFile {
	case "":
	case "-":
		// Only when asked: an agent's stdin may be a pipe that never closes.
		data, err := io.ReadAll(io.LimitReader(os.Stdin, 4096))
		if err != nil {
			return err
		}
		cfg.Token = strings.TrimSpace(string(data))
	default:
		data, err := os.ReadFile(a.f.tokenFile)
		if err != nil {
			return err
		}
		cfg.Token = strings.TrimSpace(string(data))
	}
	r := &remote{cfg: cfg, home: a.id.home, http: &http.Client{}}
	res, err := r.do(ctx, &hub.Request{Op: "ping"})
	if err != nil {
		return err
	}
	if res.Hub == "" {
		return fmt.Errorf("%s did not say which hub it is; is that an Aside hub of this version?", addr)
	}
	if _, err = a.id.secret(); err != nil {
		return err
	}
	// Connecting again learns the hub's identity afresh, in case a new hub took over the address.
	if err = rememberHub(a.id.home, addr, res.Hub); err != nil {
		return err
	}
	if err = saveConfig(a.id.home, cfg); err != nil {
		return err
	}
	if a.f.json {
		return a.json(map[string]string{"hub": addr, "version": res.Version})
	}
	fmt.Fprintf(a.out, "Connected to %s (aside %s). Every aside command on this machine now uses it; aside disconnect goes back to local.\n", addr, res.Version)
	if strings.HasPrefix(addr, "http://") && !loopback(strings.TrimPrefix(addr, "http://")) {
		fmt.Fprintln(a.out, "Note: this address is plain HTTP, so the token and messages cross the network unencrypted. Use it only on a private network.")
	}
	return nil
}

func runDisconnect(_ context.Context, a *app, args []string) error {
	if err := a.noArgs(args); err != nil {
		return err
	}
	if err := os.Remove(configPath(a.id.home)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if a.f.json {
		return a.json(map[string]string{"hub": a.id.home})
	}
	fmt.Fprintf(a.out, "Using the local hub in %s.\n", a.id.home)
	return nil
}
