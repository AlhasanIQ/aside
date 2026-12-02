// Aside connects cooperating processes owned by one OS user through a bounded room journal.
package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	maxBody     = 8192
	maxLifetime = 7 * 24 * time.Hour
)

var roomID = regexp.MustCompile(`^r-[a-f0-9]{12}$`)
var handle = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`)

// A participant that is not a provider session (an agent space, a service): one stable seat across processes.
var participantName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,63}$`)

type member struct {
	Opening string `json:"opening,omitempty"`
	ID      string `json:"id"`
	Name    string `json:"name"`
	Thread  string `json:"thread,omitempty"`
	Seen    int    `json:"seen"`
	Done    bool   `json:"done,omitempty"`
}
type event struct {
	Seq     int       `json:"seq"`
	Time    time.Time `json:"time"`
	From    string    `json:"from"`
	Kind    string    `json:"kind"`
	Text    string    `json:"text,omitempty"`
	ReplyTo int       `json:"reply_to,omitempty"`
	Key     string    `json:"key,omitempty"`
	To      []string  `json:"to,omitempty"`
}
type room struct {
	Phase   string    `json:"phase,omitempty"`
	ID      string    `json:"room"`
	Goal    string    `json:"goal"`
	Owner   string    `json:"owner"`
	Expires time.Time `json:"expires"`
	Limit   int       `json:"limit"`
	Posts   int       `json:"posts"`
	Closed  bool      `json:"closed,omitempty"`
	Members []member  `json:"members"`
	Events  []event   `json:"events"`
}
type store struct{ root, actor, thread string }

func localStore() (*store, error) {
	root := os.Getenv("ASIDE_HOME")
	if root == "" {
		dir := os.Getenv("XDG_STATE_HOME")
		if dir == "" {
			user, err := os.UserHomeDir()
			if err != nil {
				return nil, err
			}
			dir = filepath.Join(user, ".local", "state")
		}
		root = filepath.Join(dir, "aside")
	}
	thread := os.Getenv("T3CODE_THREAD_ID")
	var identity string
	for _, entry := range []struct{ k, v string }{
		{"t3", thread}, {"codex", os.Getenv("CODEX_THREAD_ID")}, {"claude", os.Getenv("CLAUDE_CODE_SESSION_ID")},
	} {
		if entry.v != "" {
			identity = entry.k + ":" + entry.v
			break
		}
	}
	if p := os.Getenv("ASIDE_PARTICIPANT"); p != "" {
		// The same identity as a bare ASIDE_ACTOR outside any provider session, whatever session runs the call:
		// a process that hosts the participant and a session acting for it share one seat and one unread cursor.
		if !participantName.MatchString(p) {
			return nil, errors.New("ASIDE_PARTICIPANT must be 1–64 letters, numbers, dots, colons, underscores or hyphens")
		}
		identity = "participant:" + p
		thread = ""
	} else if alias := os.Getenv("ASIDE_ACTOR"); alias != "" {
		if identity == "" {
			identity = "participant:" + alias
		} else {
			// Environment strings cannot contain NUL, so namespace boundaries are unambiguous.
			identity = "seat:" + identity + "\x00" + alias
		}
		// A local alias has an inbox, but the enclosing T3 thread is not its address.
		thread = ""
	}
	if identity == "" {
		sid, err := unix.Getsid(0)
		if err != nil {
			return nil, fmt.Errorf("identify terminal session (set ASIDE_ACTOR for a script): %w", err)
		}
		identity = fmt.Sprintf("terminal:%d", sid)
	}
	s := &store{root: root, actor: actorOf(identity), thread: thread}
	for _, dir := range []string{root, filepath.Join(root, "bindings"), filepath.Join(root, "rooms"), filepath.Join(root, "seats")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
		info, err := os.Lstat(dir)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
			return nil, fmt.Errorf("room storage must be a private directory (0700): %s", dir)
		}
	}
	return s, nil
}

func actorOf(identity string) string {
	h := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(h[:])
}

// participantActor is the seat identity ASIDE_PARTICIPANT=p produces.
func participantActor(p string) (string, error) {
	if !participantName.MatchString(p) {
		return "", fmt.Errorf("invalid participant %q", p)
	}
	return actorOf("participant:" + p), nil
}

func atomicFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (s *store) bind(id string) error {
	return atomicFile(filepath.Join(s.root, "bindings", s.actor), []byte(id))
}
func (s *store) resolve(id string) (string, error) {
	if id == "" {
		id = os.Getenv("ASIDE_ROOM")
	}
	if id == "" {
		data, err := os.ReadFile(filepath.Join(s.root, "bindings", s.actor))
		if errors.Is(err, os.ErrNotExist) {
			return "", errors.New("no room bound to this session; use aside open or aside join ROOM NAME")
		}
		if err != nil {
			return "", err
		}
		id = string(data)
	}
	return checkedRoomID(id)
}

func checkedRoomID(id string) (string, error) {
	if !roomID.MatchString(id) {
		return "", fmt.Errorf("invalid room ID %q", id)
	}
	return id, nil
}
func (s *store) dir(id string) string { return filepath.Join(s.root, "rooms", id) }
func (s *store) load(id string) (*room, error) {
	data, err := os.ReadFile(filepath.Join(s.dir(id), "room.json"))
	if err != nil {
		return nil, fmt.Errorf("read room %s: %w", id, err)
	}
	var r room
	if err = json.Unmarshal(data, &r); err != nil {
		return nil, err
	}
	return &r, nil
}
func (s *store) save(r *room) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return atomicFile(filepath.Join(s.dir(r.ID), "room.json"), b)
}

// Lock a separate inode so atomic replacement of the journal never splits the lock.
func (s *store) edit(id string, change func(*room) (bool, error)) (*room, error) {
	f, err := os.OpenFile(filepath.Join(s.dir(id), "lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX)
		if err != unix.EINTR {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	r, err := s.load(id)
	if err != nil {
		return nil, err
	}
	changed, err := change(r)
	if err != nil {
		return nil, err
	}
	if changed {
		if err = s.save(r); err != nil {
			return nil, err
		}
	}
	return r, nil
}
func (r *room) add(who, kind, body, key string, reply int) event {
	e := event{Seq: len(r.Events) + 1, Time: time.Now().UTC(), From: who, Kind: kind, Text: body, Key: key, ReplyTo: reply}
	r.Events = append(r.Events, e)
	return e
}
func (r *room) active() error {
	if r.Closed {
		return errors.New("room is closed")
	}
	if !time.Now().Before(r.Expires) {
		return errors.New("room has expired")
	}
	return nil
}
func (r *room) person(id string) *member {
	for i := range r.Members {
		if r.Members[i].ID == id {
			return &r.Members[i]
		}
	}
	return nil
}
func validText(t string) error {
	if len(t) == 0 || len(t) > maxBody || !utf8.ValidString(t) {
		return fmt.Errorf("text must be 1 to %d UTF-8 bytes", maxBody)
	}
	for _, ch := range t {
		if unicode.IsControl(ch) && ch != '\n' && ch != '\t' {
			return errors.New("text contains a terminal control character")
		}
	}
	return nil
}
func (s *store) create(goal string, limit int, ttl time.Duration, debate bool) (*room, error) {
	return s.createAs(goal, limit, ttl, debate, "host")
}

// createAs opens a room whose opener sits under name (default "host").
func (s *store) createAs(goal string, limit int, ttl time.Duration, debate bool, name string) (*room, error) {
	if err := validText(goal); err != nil {
		return nil, err
	}
	if !handle.MatchString(name) {
		return nil, errors.New("use a name of 1–32 letters, numbers, underscores or hyphens")
	}
	if limit < 1 || limit > 500 || ttl < time.Second || ttl > maxLifetime {
		return nil, errors.New("choose 1–500 posts and a lifetime between 1s and 168h")
	}
	if debate && limit < 2 {
		return nil, errors.New("a debate needs at least two posts for openings")
	}
	var nonce [6]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	id := "r-" + hex.EncodeToString(nonce[:])
	if err := os.Mkdir(s.dir(id), 0700); err != nil {
		return nil, err
	}
	r := &room{ID: id, Goal: goal, Owner: s.actor, Expires: time.Now().UTC().Add(ttl), Limit: limit, Members: []member{{ID: s.actor, Name: name, Thread: s.thread}}}
	if debate {
		r.Phase = "blind"
	}
	r.add(name, "open", goal, "", 0)
	if err := s.save(r); err != nil {
		return nil, err
	}
	if err := s.markSeat(id); err != nil {
		return nil, err
	}
	return r, s.bind(id)
}
func (s *store) join(id, name string) (*room, error) {
	if !handle.MatchString(name) {
		return nil, errors.New("use a name of 1–32 letters, numbers, underscores or hyphens")
	}
	r, err := s.edit(id, func(r *room) (bool, error) {
		if err := r.active(); err != nil {
			return false, err
		}
		if m := r.person(s.actor); m != nil {
			if m.Name != name {
				return false, fmt.Errorf("this session already joined as %s; use a distinct T3 thread or set ASIDE_ACTOR for the peer", m.Name)
			}
			if m.Done {
				return false, errors.New("this participant has finished in this room")
			}
			return false, nil
		}
		for _, m := range r.Members {
			if strings.EqualFold(m.Name, name) {
				return false, fmt.Errorf("name %s is taken", name)
			}
		}
		if r.Phase == "blind" && len(r.Members) >= 3 {
			return false, errors.New("both debate seats are occupied; use aside watch to observe")
		}
		if len(r.Members) >= 32 {
			return false, errors.New("room is full")
		}
		r.Members = append(r.Members, member{ID: s.actor, Name: name, Thread: s.thread})
		r.add(name, "join", "", "", 0)
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	if err = s.markSeat(id); err != nil {
		return nil, err
	}
	return r, s.bind(id)
}
func (s *store) post(id, kind, body, key string, reply int) (event, error) {
	return s.postTo(id, kind, body, key, reply, nil)
}

// postTo publishes a post addressed to some members by name. Every seat still reads it (the room is shared);
// the address tells a waking host whom it is for. No address means everyone.
func (s *store) postTo(id, kind, body, key string, reply int, to []string) (event, error) {
	var result event
	if kind != "done" || body != "" {
		if err := validText(body); err != nil {
			return result, err
		}
	}
	if len(key) > 128 || strings.ContainsAny(key, "\r\n\x00") {
		return result, errors.New("invalid retry key")
	}
	_, err := s.edit(id, func(r *room) (bool, error) {
		m := r.person(s.actor)
		if m == nil {
			return false, errors.New("join the room first")
		}
		names, err := r.addressees(m.Name, to)
		if err != nil {
			return false, err
		}
		if key != "" {
			for _, e := range r.Events {
				if e.From == m.Name && e.Key == key {
					if e.Kind != kind || e.Text != body || e.ReplyTo != reply || strings.Join(e.To, ",") != strings.Join(names, ",") {
						return false, errors.New("retry key already used with different content")
					}
					result = e
					return false, nil
				}
			}
		}
		if err := r.active(); err != nil {
			return false, err
		}
		if r.Phase == "blind" {
			return false, errors.New("blind openings pending; use aside submit from each peer seat")
		}
		if m.Done {
			return false, errors.New("this participant has finished")
		}
		if reply < 0 || reply > len(r.Events) {
			return false, errors.New("reply references an unknown message")
		}
		if kind != "done" {
			if r.Posts >= r.Limit {
				return false, errors.New("message budget reached; use aside done to record your conclusion")
			}
			r.Posts++
		} else {
			m.Done = true
		}
		result = r.add(m.Name, kind, body, key, reply)
		if len(names) > 0 {
			r.Events[len(r.Events)-1].To = names
			result.To = names
		}
		// A caught-up sender does not need another durable write to skip its own post.
		if m.Seen == result.Seq-1 {
			m.Seen = result.Seq
		}
		return true, nil
	})
	return result, err
}
// addressees resolves member names (case-insensitive) to their seat names, in the room's order, without the sender.
func (r *room) addressees(from string, to []string) ([]string, error) {
	if len(to) == 0 {
		return nil, nil
	}
	want := map[string]bool{}
	for _, n := range to {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		found := false
		for _, m := range r.Members {
			if strings.EqualFold(m.Name, n) {
				if m.Name == from {
					return nil, errors.New("a post cannot be addressed to its sender")
				}
				want[m.Name] = true
				found = true
			}
		}
		if !found {
			return nil, fmt.Errorf("no member named %s in this room", n)
		}
	}
	var names []string
	for _, m := range r.Members {
		if want[m.Name] {
			names = append(names, m.Name)
		}
	}
	return names, nil
}

func (s *store) closeRoom(id string) (*room, error) {
	return s.edit(id, func(r *room) (bool, error) {
		if s.actor != r.Owner {
			return false, errors.New("only the room opener can close it")
		}
		if r.Closed {
			return false, nil
		}
		r.Closed = true
		r.add("host", "close", "", "", 0)
		return true, nil
	})
}
