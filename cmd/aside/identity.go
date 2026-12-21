package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"github.com/AlhasanIQ/aside/internal/hub"
)

// A seat is a room and a name, written ROOM/NAME. Its credential is an HMAC of
// that text under this installation's key, so the same seat works from any
// shell on this machine with no state to carry, and a caller on another
// machine cannot produce it. On a remote hub the hub's identity is part of the
// text, so the credentials one hub sees are of no use on another.
//
// Some harnesses give every shell call a session id. Aside uses one only to
// remember which seat the session took, so --seat can be left out. Nothing
// about the session is sent to the hub except a short harness label.

// sessionVars are the environment variables a harness sets for the commands its agent runs.
var sessionVars = []struct{ env, via string }{
	{"ASIDE_SESSION", ""},
	{"CLAUDE_CODE_SESSION_ID", "claude-code"},
	{"CODEX_THREAD_ID", "codex"},
	{"PI_SESSION_ID", "pi"},
	{"DSH_SESSION_ID", "dsh"},
	{"GROK_SESSION_ID", "grok"},
}

// harnessVars name the harness when it sets no session id for shell commands.
var harnessVars = []struct{ env, via string }{
	{"CLAUDECODE", "claude-code"},
	{"PI_CODING_AGENT", "pi"},
	{"DSH_SHELL", "dsh"},
}

var participantName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,63}$`)

type ident struct {
	home        string // client state directory
	participant string // ASIDE_PARTICIPANT: one identity across rooms, whatever session runs the call
	source      string // what identifies the session: a variable name, "terminal" or ""
	session     string // what identifies this session, for its remembered seats; "" when nothing does
	via         string // harness label shown to other seats
	key         []byte

	// scope names the hub in use: empty for the local one. It is asked for at most once.
	scope  func() (string, error)
	scoped *string
}

// hubScope is the hub this process talks to, as mixed into credentials and remembered seats.
func (id *ident) hubScope() (string, error) {
	if id.scoped != nil || id.scope == nil {
		if id.scoped == nil {
			return "", nil
		}
		return *id.scoped, nil
	}
	s, err := id.scope()
	if err != nil {
		return "", err
	}
	id.scoped = &s
	return s, nil
}

type seatRef struct{ room, name string }

func (s seatRef) String() string { return s.room + "/" + s.name }

func stateDir() (string, error) {
	if root := os.Getenv("ASIDE_HOME"); root != "" {
		return root, nil
	}
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "aside"), nil
}

func loadIdent() (*ident, error) {
	home, err := stateDir()
	if err != nil {
		return nil, err
	}
	id := &ident{home: home}
	var session string
	for _, v := range sessionVars {
		if value := os.Getenv(v.env); value != "" {
			id.source, id.via, session = v.env, v.via, v.env+":"+value
			break
		}
	}
	if p := os.Getenv("ASIDE_PARTICIPANT"); p != "" {
		if !participantName.MatchString(p) {
			return nil, usagef("ASIDE_PARTICIPANT must be 1-64 letters, digits, dots, colons, underscores or hyphens")
		}
		id.participant, id.source, session = p, "ASIDE_PARTICIPANT", "participant:"+p
	} else if session == "" && term.IsTerminal(int(os.Stdin.Fd())) {
		if sid, err := unix.Getsid(0); err == nil {
			id.source, id.via, session = "terminal", "terminal", fmt.Sprintf("terminal:%d", sid)
		}
	}
	if id.via == "" {
		for _, v := range harnessVars {
			if os.Getenv(v.env) != "" {
				id.via = v.via
				break
			}
		}
	}
	if id.via == "" {
		// AI_AGENT is a convention several harnesses follow: a name, sometimes followed by a version.
		name, _, _ := strings.Cut(os.Getenv("AI_AGENT"), "_")
		id.via = label(name)
	}
	id.session = session
	return id, nil
}

// label reduces a free-form harness name to something safe to show other agents.
func label(s string) string {
	var b strings.Builder
	for _, ch := range strings.ToLower(s) {
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '.' || ch == '_' {
			b.WriteRune(ch)
		}
		if b.Len() == 24 {
			break
		}
	}
	return b.String()
}

// secret returns this installation's key, creating it on first use.
func (id *ident) secret() ([]byte, error) {
	if id.key != nil {
		return id.key, nil
	}
	if env := os.Getenv("ASIDE_KEY"); env != "" {
		if len(env) < 32 {
			return nil, usagef("ASIDE_KEY must be at least 32 characters")
		}
		id.key = []byte(env)
		return id.key, nil
	}
	path := filepath.Join(id.home, "key")
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		// Publish a complete key or none: write a private file, then link it into place.
		if err = os.MkdirAll(id.home, 0o700); err == nil {
			var f *os.File
			if f, err = os.CreateTemp(id.home, ".key-"); err == nil {
				_, err = f.WriteString(rand.Text() + rand.Text() + "\n")
				if cerr := f.Close(); err == nil {
					err = cerr
				}
				if err == nil {
					if err = os.Link(f.Name(), path); errors.Is(err, fs.ErrExist) {
						err = nil
					}
				}
				os.Remove(f.Name())
			}
		}
		if err == nil {
			data, err = os.ReadFile(path)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("cannot create the installation key in %s: %w\n%s", id.home, err, sandboxHint)
	}
	id.key = []byte(strings.TrimSpace(string(data)))
	if len(id.key) < 32 {
		return nil, fmt.Errorf("the installation key %s is damaged; delete it to create a new one (existing seats stop working)", path)
	}
	return id.key, nil
}

const sandboxHint = "If this agent runs in a sandbox that blocks writes outside its workspace, either allow writes to that directory, or run `aside serve` and `aside connect URL` once outside the sandbox and set ASIDE_KEY for the agent."

func (id *ident) mac(text string) (string, error) {
	key, err := id.secret()
	if err != nil {
		return "", err
	}
	scope, err := id.hubScope()
	if err != nil {
		return "", err
	}
	m := hmac.New(sha256.New, key)
	if scope != "" {
		m.Write([]byte(scope + "\n"))
	}
	m.Write([]byte(text))
	return hex.EncodeToString(m.Sum(nil)), nil
}

// actor is the credential for a seat. A participant uses one credential in every room.
func (id *ident) actor(room, name string) (string, error) {
	if id.participant != "" {
		return id.mac("participant:" + id.participant)
	}
	return id.mac("seat:" + room + "/" + strings.ToLower(name))
}

// sessionDir is where this session's seats on the hub in use are remembered.
func (id *ident) sessionDir() (string, bool) {
	if id.session == "" {
		return "", false
	}
	scope, err := id.hubScope()
	if err != nil {
		return "", false
	}
	text := id.session
	if scope != "" {
		text += "\n" + scope
	}
	sum := sha256.Sum256([]byte(text))
	return filepath.Join(id.home, "sessions", hex.EncodeToString(sum[:16])), true
}

// remember records that this session took a seat. It reports whether later calls can omit --seat.
func (id *ident) remember(s seatRef) bool {
	dir, ok := id.sessionDir()
	if !ok || os.MkdirAll(dir, 0o700) != nil {
		return false
	}
	return os.WriteFile(filepath.Join(dir, s.room+"="+s.name), nil, 0o600) == nil
}

func (id *ident) forget(s seatRef) {
	if dir, ok := id.sessionDir(); ok {
		os.Remove(filepath.Join(dir, s.room+"="+s.name))
	}
}

// held lists the seats this session took, oldest first.
func (id *ident) held() []seatRef {
	dir, ok := id.sessionDir()
	if !ok {
		return nil
	}
	list, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	type aged struct {
		seatRef
		at int64
	}
	var all []aged
	for _, e := range list {
		room, name, ok := strings.Cut(e.Name(), "=")
		if !ok || !hub.ValidRoom(room) || !hub.ValidName(name) {
			continue
		}
		a := aged{seatRef: seatRef{room, name}}
		if info, err := e.Info(); err == nil {
			a.at = info.ModTime().UnixNano()
		}
		all = append(all, a)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].at < all[j].at })
	out := make([]seatRef, len(all))
	for i, a := range all {
		out[i] = a.seatRef
	}
	return out
}

func parseSeat(s string) (seatRef, error) {
	room, name, ok := strings.Cut(s, "/")
	if !ok || !hub.ValidRoom(room) || !hub.ValidName(name) {
		return seatRef{}, usagef("a seat is written ROOM/NAME, for example r-0123456789ab/alice; got %q", s)
	}
	return seatRef{room, name}, nil
}
