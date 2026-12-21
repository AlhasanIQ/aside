// Package hub is the Aside engine: append-only room journals under one state
// directory, with seats, read cursors, sealed rounds and wake-ups.
//
// The CLI calls a Hub in-process. "aside serve" exposes the same operations
// over HTTP, so agents on other machines use an identical protocol. Every
// process that opens the same directory cooperates through file locks and
// file notifications; no process has to stay running.
package hub

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Version is the release, set at build time with -ldflags "-X .../internal/hub.Version=v1.2.3".
var Version = "dev"

const (
	MaxText      = 8192               // bytes in one post
	MaxLifetime  = 7 * 24 * time.Hour // longest room lifetime and longest single wait
	MaxPosts     = 1000               // largest post budget for a room
	MaxRetention = 10000              // most posts a board keeps
	DefaultPosts = 80
	DefaultKeep  = 1000
	DefaultTTL   = 2 * time.Hour

	roomSeats    = 32
	boardSeats   = 256
	boardCatchUp = 20       // posts a new board seat starts with
	batchBytes   = 16 << 10 // printed size of the posts one read returns; a single post is never split
	batchLines   = 1000     // printed lines of the posts one read returns
	batchEvents  = 64
	historyMax   = 1000      // events returned by one history request
	retryWindow  = 512 << 10 // bytes of journal tail searched for a retry key
	maxActors    = 256       // credentials in one seats or listen request
)

var (
	roomID    = regexp.MustCompile(`^r-[a-f0-9]{12}$`)
	boardName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,31}$`)
	handle    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`)
)

// Error is a failure a caller can act on. Code is stable; Msg says what to do next.
type Error struct {
	Code string `json:"code"`
	Msg  string `json:"message"`
}

func (e *Error) Error() string { return e.Msg }

// Error codes.
const (
	Invalid     = "invalid"     // the request is malformed
	NotFound    = "not_found"   // no such room, board or seat
	Denied      = "denied"      // this caller may not do that
	Conflict    = "conflict"    // it collides with existing state
	Gone        = "gone"        // the room is closed or expired
	Limit       = "limit"       // a budget or capacity is exhausted
	Unavailable = "unavailable" // try again
)

func fail(code, format string, a ...any) *Error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, a...)}
}

// Event is one line of a room journal.
type Event struct {
	Seq     int       `json:"seq"`
	Time    time.Time `json:"time"`
	From    string    `json:"from"`
	Kind    string    `json:"kind"` // open join say ready done round answer close
	Text    string    `json:"text,omitempty"`
	ReplyTo int       `json:"reply_to,omitempty"`
	To      []string  `json:"to,omitempty"`
	Private bool      `json:"private,omitempty"`
	Key     string    `json:"key,omitempty"`
}

// delivered reports whether a kind reaches other seats' inboxes.
func delivered(kind string) bool {
	switch kind {
	case "say", "ready", "done", "round", "answer":
		return true
	}
	return false
}

// counted reports whether a kind spends the room's post budget.
func counted(kind string) bool {
	return kind == "say" || kind == "ready" || kind == "round" || kind == "answer"
}

// visible reports whether a seat (or, with an empty name, an observer) may read e.
func visible(e *Event, name string) bool {
	if !e.Private {
		return true
	}
	if name == "" {
		return false
	}
	return e.From == name || named(e, name)
}

func named(e *Event, name string) bool {
	for _, n := range e.To {
		if n == name {
			return true
		}
	}
	return false
}

// Member is one seat as others see it.
type Member struct {
	Name   string    `json:"name"`
	About  string    `json:"about,omitempty"`
	Via    string    `json:"via,omitempty"`
	State  string    `json:"state"` // active, waiting, done
	Unread int       `json:"unread"`
	Seen   int       `json:"seen"`
	Active time.Time `json:"active,omitzero"`
}

// View describes a room or board.
type View struct {
	Room      string    `json:"room"`
	Board     bool      `json:"board,omitempty"`
	Goal      string    `json:"goal"`
	Status    string    `json:"status"`               // open, closed, expired
	Phase     string    `json:"phase,omitempty"`      // blind, discussion, incomplete
	Pending   []string  `json:"pending,omitempty"`    // seats that still owe a sealed answer
	OpenSeats int       `json:"open_seats,omitempty"` // sealed-round seats nobody has joined yet
	Round     int       `json:"round,omitempty"`      // the post that asked the latest sealed round's question
	Gen       string    `json:"gen,omitempty"`        // random, set when the room was created
	Seat      string    `json:"seat,omitempty"`       // the caller's seat
	Members   []Member  `json:"members"`
	Seats     int       `json:"seats,omitempty"` // boards listing: how many seats, in place of the members
	Posts     int       `json:"posts"`
	Limit     int       `json:"limit"`
	LastSeq   int       `json:"last_seq"`
	Expires   time.Time `json:"expires,omitzero"`
}

// Batch is one read of a seat's inbox.
type Batch struct {
	Room    string  `json:"room"`
	Seat    string  `json:"seat"`
	Status  string  `json:"status"` // messages, timeout, closed, expired; waiting between long-poll slices
	Events  []Event `json:"events"`
	More    int     `json:"more,omitempty"` // unread posts that did not fit this batch
	Through int     `json:"through"`        // the seat's cursor after this read
	// Phase is "blind" while a sealed round is open, with the seats it waits for in Pending.
	Phase   string   `json:"phase,omitempty"`
	Pending []string `json:"pending,omitempty"`
	// Revealed marks a read that passed the publication of this seat's own sealed answer:
	// its round is over, whether or not another answer came with it.
	Revealed bool `json:"revealed,omitempty"`
}

// Seat is one participant's place in one room, read without moving its cursor.
type Seat struct {
	Participant string    `json:"participant,omitempty"`
	Room        string    `json:"room"`
	Name        string    `json:"name"`
	Goal        string    `json:"goal"`
	Status      string    `json:"status"` // open, closed, expired, done
	Seen        int       `json:"seen"`
	LastSeq     int       `json:"last_seq"`
	Unread      int       `json:"unread"`    // posts from other seats after the cursor
	Addressed   int       `json:"addressed"` // of those, posts for everyone or naming this seat
	Expires     time.Time `json:"expires,omitzero"`
	Board       bool      `json:"board,omitempty"`

	actor string
}

// Request is one operation. Unused fields stay empty.
type Request struct {
	Op     string   `json:"op"`
	Actor  string   `json:"actor,omitempty"`  // the caller's credential for a seat
	Actors []string `json:"actors,omitempty"` // seats, listen: several credentials at once
	Labels []string `json:"labels,omitempty"` // seats, listen: what to call each of them in the result

	Room     string   `json:"room,omitempty"`
	Board    string   `json:"board,omitempty"` // open: create a named board instead of a room
	Name     string   `json:"name,omitempty"`
	About    string   `json:"about,omitempty"`
	Via      string   `json:"via,omitempty"`
	Observer bool     `json:"observer,omitempty"` // join: take a seat that does not answer an open sealed round
	Resume   bool     `json:"resume,omitempty"`   // join: the caller already holds this seat and is coming back to it
	Kind     string   `json:"kind,omitempty"`
	Text     string   `json:"text,omitempty"`
	Key      string   `json:"key,omitempty"` // post, round, submit, reveal: repeating a request with its key applies it once
	To       []string `json:"to,omitempty"`
	Private  bool     `json:"private,omitempty"`
	ReplyTo  int      `json:"reply_to,omitempty"`

	Limit int   `json:"limit,omitempty"`
	TTLMS int64 `json:"ttl_ms,omitempty"`
	Peers int   `json:"peers,omitempty"` // open: start with a sealed round for this many peers

	WaitMS int64  `json:"wait_ms,omitempty"`
	Hold   bool   `json:"hold,omitempty"`   // read: wake for questions and evidence, not for peers' conclusions
	Direct bool   `json:"direct,omitempty"` // read: wake only for posts that name this seat
	Again  bool   `json:"again,omitempty"`  // read: repeat the previous batch
	Nonce  string `json:"nonce,omitempty"`  // read: the same nonce repeats a batch whose reply was lost

	After  int  `json:"after,omitempty"`
	Last   int  `json:"last,omitempty"`
	Thread int  `json:"thread,omitempty"`
	Unread bool `json:"unread,omitempty"`
	Show   bool `json:"show,omitempty"` // submit: return the caller's own sealed answer
	// Round names the question a submit or a reveal is for, by its post number. A request
	// that arrives after that round ended does not touch the one that followed it. Gen
	// names the room itself, as status reports it: a board created again under the name
	// of one that was removed is a different room.
	Round int    `json:"round,omitempty"`
	Gen   string `json:"gen,omitempty"`

	// sliced marks a wait the server cut short of the caller's deadline, so held posts stay held.
	sliced bool
}

// Response is the result of one operation.
type Response struct {
	Version string  `json:"version,omitempty"`
	Hub     string  `json:"hub,omitempty"` // ping: this hub's identity, which scopes the credentials used on it
	Room    *View   `json:"room,omitempty"`
	Rooms   []View  `json:"rooms,omitempty"`
	Sent    *Event  `json:"sent,omitempty"`
	Inbox   *Batch  `json:"inbox,omitempty"`
	Events  []Event `json:"events,omitempty"`
	More    int     `json:"more,omitempty"` // history: events left out of a bounded answer
	Seats   []Seat  `json:"seats,omitempty"`
	Text    string  `json:"text,omitempty"`
	Resumed bool    `json:"resumed,omitempty"` // join: the seat already existed for this caller
	Removed int     `json:"removed,omitempty"`
}

// Hub owns one state directory.
type Hub struct {
	root   string
	notify notifier
	Stats  Stats

	// MaxRooms bounds the rooms and boards kept on disk; zero means no bound.
	MaxRooms int
	opening  sync.Mutex // serialises the count against MaxRooms with the creation it allows

	cut    func() bool // tests: stop a commit after the room is saved and before its events are appended
	joined func()      // tests: run between a join and the read that follows it
	stale  bool        // tests: a join cannot describe the room again after its read
}

// Open prepares a private state directory and returns its hub.
func Open(root string) (*Hub, error) {
	for _, dir := range []string{root, filepath.Join(root, "rooms"), filepath.Join(root, "seats")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		info, err := os.Lstat(dir)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
			return nil, fmt.Errorf("state directory must be private (mode 0700): %s", dir)
		}
	}
	h := &Hub{root: root}
	h.Stats.start = time.Now()
	return h, nil
}

// Close releases the hub's file watcher. Call it when no request is in flight.
func (h *Hub) Close() error { return h.notify.close() }

// Root is the state directory.
func (h *Hub) Root() string { return h.root }

// ID is this hub's identity, created on first use. Clients mix it into their
// seat credentials, so a credential presented to one hub is worthless on another.
func (h *Hub) ID() (string, error) {
	path := filepath.Join(h.root, "id")
	for range 2 {
		if data, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(data))) >= 16 {
			return strings.TrimSpace(string(data)), nil
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		// Publish a complete identity or none: write a private file, then link it into place.
		f, err := os.CreateTemp(h.root, ".id-")
		if err != nil {
			return "", err
		}
		_, err = f.WriteString(rand.Text() + "\n")
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			if err = os.Link(f.Name(), path); errors.Is(err, fs.ErrExist) {
				err = nil
			}
		}
		os.Remove(f.Name())
		if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("cannot create the hub identity in %s", h.root)
}

func checkKey(key string) error {
	if len(key) > 128 || strings.ContainsAny(key, "\r\n\x00") {
		return fail(Invalid, "a retry key is at most 128 bytes on one line")
	}
	return nil
}

// actorID is the stored form of a credential, so a copy of the state directory holds no credentials.
func actorID(secret string) string {
	if secret == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// ValidRoom reports whether id names a room or a board.
func ValidRoom(id string) bool { return roomID.MatchString(id) || ValidBoard(id) }

// ValidBoard reports whether name can name a board.
func ValidBoard(name string) bool {
	return boardName.MatchString(name) && !strings.HasPrefix(name, "r-")
}

// ValidName reports whether name can name a seat.
func ValidName(name string) bool { return handle.MatchString(name) }

func checkRoom(id string) error {
	if id == "" {
		return fail(Invalid, "a room is required")
	}
	if !ValidRoom(id) {
		return fail(Invalid, "invalid room %q: a room is r- and 12 hex digits, a board is 2-32 lowercase letters, digits or hyphens", id)
	}
	return nil
}

func checkName(name string) error {
	if !handle.MatchString(name) {
		return fail(Invalid, "invalid seat name %q: use 1-32 letters, digits, underscores or hyphens", name)
	}
	return nil
}

func checkText(t string) error {
	if len(t) == 0 || len(t) > MaxText || !utf8.ValidString(t) {
		return fail(Invalid, "text must be 1 to %d bytes of UTF-8 (this one is %d); split it or post a path to a file", MaxText, len(t))
	}
	for _, ch := range t {
		// Unicode line separators are refused with the control characters: a reader
		// could take what follows one for the start of another post.
		if (unicode.IsControl(ch) && ch != '\n' && ch != '\t') || ch == '\u2028' || ch == '\u2029' {
			return fail(Invalid, "text contains a control character")
		}
	}
	return nil
}

var viaLabel = regexp.MustCompile(`^[a-z0-9._-]{0,24}$`)

// checkSeat validates what a caller says about itself when it takes a seat.
func checkSeat(name, about, via string) error {
	if err := checkName(name); err != nil {
		return err
	}
	if !viaLabel.MatchString(via) {
		return fail(Invalid, "invalid harness label %q", via)
	}
	return checkLabel("about", about, 120)
}

// checkLabel validates a short single-line description such as a seat's "about".
func checkLabel(what, t string, max int) error {
	if len(t) > max || !utf8.ValidString(t) {
		return fail(Invalid, "%s must be at most %d bytes of UTF-8", what, max)
	}
	for _, ch := range t {
		if unicode.IsControl(ch) || ch == '\u2028' || ch == '\u2029' {
			return fail(Invalid, "%s must be a single line", what)
		}
	}
	return nil
}
