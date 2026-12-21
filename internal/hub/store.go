package hub

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// A room is a directory:
//
//	room.json   membership, sealed-round state and lifetime; replaced atomically, rarely
//	log         the journal, one JSON event per line, append-only
//	head        the last sequence number, post counts and log size; a cache of the log
//	lock        the writer lock
//	cur.NAME    one seat's read cursor, written only by that seat
//	rd.NAME     held (flock) while that seat's cursor is being read and moved
//	wait.NAME   held (flock) while that seat is blocked waiting
//
// A post appends one line and syncs it. Nothing rewrites the transcript, and a
// read costs only the bytes after the reader's cursor.
//
// A change to the room that also publishes events (a join, a reveal, a close)
// saves the room first, with those events recorded as pending, and appends
// them second. Whoever next takes the writer lock finishes an append that a
// crash cut short, so the room and its journal never disagree.

// roomFormat marks room.json. Release 0.2 wrote no marker and a different layout.
const roomFormat = 1

type room struct {
	Format  int       `json:"format"`
	ID      string    `json:"room"`
	Board   bool      `json:"board,omitempty"`
	Goal    string    `json:"goal"`
	Owner   string    `json:"owner"`
	Created time.Time `json:"created"`
	Gen     string    `json:"gen"` // random, set once: a board created again under the same name is another room
	Expires time.Time `json:"expires,omitzero"`
	Limit   int       `json:"limit"`
	Closed  time.Time `json:"closed,omitzero"`
	Members []member  `json:"members"`
	Round   *round    `json:"round,omitempty"`
	Keys    []string  `json:"keys,omitempty"`    // retry keys of recent round changes, oldest first
	Pending *pending  `json:"pending,omitempty"` // events this save is about to publish
}

// pending is the journal append that belongs to the saved state of a room.
type pending struct {
	After  int     `json:"after"` // the journal's last sequence number before these events
	Events []Event `json:"events"`
}

const keptKeys = 32

// applied reports whether a retried round change was already made, and remembers a new one.
// A key belongs to the caller and the operation that used it.
func (r *room) applied(actor, op, key string) bool {
	if key == "" {
		return false
	}
	sum := sha256.Sum256([]byte(actor + "\x00" + op + "\x00" + key))
	key = hex.EncodeToString(sum[:12])
	if slices.Contains(r.Keys, key) {
		return true
	}
	if r.Keys = append(r.Keys, key); len(r.Keys) > keptKeys {
		r.Keys = r.Keys[len(r.Keys)-keptKeys:]
	}
	return false
}

type member struct {
	ID     string    `json:"id"`
	Name   string    `json:"name"`
	About  string    `json:"about,omitempty"`
	Via    string    `json:"via,omitempty"`
	Done   bool      `json:"done,omitempty"`
	Joined time.Time `json:"joined"`
	Nonce  string    `json:"nonce,omitempty"` // of the join that created the seat, so its retry is recognised
}

// round is a sealed round: each listed seat submits one answer that nobody else
// can read until every answer is in.
type round struct {
	Seq    int               `json:"seq"`            // the event that asked the question
	Need   int               `json:"need"`           // seats in the round, counting ones not yet joined
	Of     []string          `json:"of"`             // seats in the round so far
	Sealed map[string]string `json:"sealed"`         // answers by seat; kept after the reveal for retries
	Open   bool              `json:"open,omitempty"` // answers are still sealed
}

func (r *room) member(id string) *member {
	if id == "" {
		return nil
	}
	for i := range r.Members {
		if r.Members[i].ID == id {
			return &r.Members[i]
		}
	}
	return nil
}

func (r *room) status(now time.Time) string {
	switch {
	case !r.Closed.IsZero():
		return "closed"
	case !r.Expires.IsZero() && !now.Before(r.Expires):
		return "expired"
	}
	return "open"
}

// active returns nil while the room accepts changes.
func (r *room) active() error {
	switch r.status(time.Now()) {
	case "closed":
		return fail(Gone, "%s is closed", r.ID)
	case "expired":
		return fail(Gone, "%s has expired", r.ID)
	}
	return nil
}

func (r *room) phase() string {
	switch {
	case r.Round == nil:
		return ""
	case !r.Round.Open:
		return "discussion"
	case r.status(time.Now()) != "open":
		return "incomplete"
	}
	return "blind"
}

func (r *room) seats() int {
	if r.Board {
		return boardSeats
	}
	return roomSeats
}

// head caches what a writer needs to know about the log.
type head struct {
	V       int   `json:"v"`
	Seq     int   `json:"seq"`
	First   int   `json:"first"`
	Posts   int   `json:"posts"`           // events in the log that spend a room's budget
	Content int   `json:"content"`         // events in the log that reach inboxes; a board's retention counts these
	Floor   int   `json:"floor,omitempty"` // content left by the last rotation that an open round kept from dropping more
	Size    int64 `json:"size"`
}

const headVersion = 1

// pos is a place in a log: the last event consumed and the byte after it.
// Ino detects a rotated log, whose offsets mean something else.
type pos struct {
	Seq int    `json:"seq"`
	Off int64  `json:"off,omitempty"`
	Ino uint64 `json:"ino,omitempty"`
}

type entry struct {
	Event
	end pos
}

// cursor is a seat's read position, with the bounds of its last few delivered
// batches so that one whose output was lost can be read again, unchanged.
type cursor struct {
	Seen pos    `json:"seen"`
	Last []mark `json:"last,omitempty"` // newest first
}

// mark is one delivered batch: the posts after From up to To.
type mark struct {
	Nonce    string `json:"nonce,omitempty"`
	From     pos    `json:"from"`
	To       pos    `json:"to"`
	N        int    `json:"n,omitempty"`        // how many posts it delivered
	Revealed bool   `json:"revealed,omitempty"` // it passed the publication of the seat's own answer
}

const keptMarks = 4

func (c *cursor) find(nonce string) *mark {
	for i := range c.Last {
		if nonce != "" && c.Last[i].Nonce == nonce {
			return &c.Last[i]
		}
	}
	return nil
}

func (c *cursor) remember(m mark) {
	c.Last = append([]mark{m}, c.Last...)
	if len(c.Last) > keptMarks {
		c.Last = c.Last[:keptMarks]
	}
}

func (h *Hub) dir(id string) string        { return filepath.Join(h.root, "rooms", id) }
func (h *Hub) file(id, name string) string { return filepath.Join(h.root, "rooms", id, name) }

// How much of a replaced file must survive a power failure.
const (
	syncNone = iota // the old or the new content, or after a power failure neither
	syncFile        // the old or the new content, whole
	syncAll         // the new content
)

func writeAtomic(path string, data []byte, sync int) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil && sync != syncNone {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil || sync != syncAll {
		return err
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func flock(f *os.File, how int) error {
	for {
		err := unix.Flock(int(f.Fd()), how)
		if err != unix.EINTR {
			return err
		}
	}
}

// lock takes the room's writer lock. It is a separate inode so replacing room.json never splits it.
func (h *Hub) lock(id string) (unlock func(), err error) {
	f, err := os.OpenFile(h.file(id, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fail(NotFound, "no room or board named %s on this hub", id)
	}
	if err != nil {
		return nil, err
	}
	if err = flock(f, unix.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

func (h *Hub) load(id string) (*room, error) {
	data, err := os.ReadFile(h.file(id, "room.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fail(NotFound, "no room or board named %s on this hub", id)
	}
	if err != nil {
		return nil, err
	}
	var probe struct {
		Format int    `json:"format"`
		Room   string `json:"room"`
	}
	switch err = json.Unmarshal(data, &probe); {
	case err != nil:
		return nil, fmt.Errorf("the metadata of %s is damaged: %w", id, err)
	case probe.Room != id:
		return nil, fmt.Errorf("the metadata of %s is damaged: it describes %q", id, probe.Room)
	case probe.Format == 0:
		if _, ok := legacy(data, id); !ok {
			return nil, fmt.Errorf("the metadata of %s is damaged: it has no format", id)
		}
		return nil, fail(Gone, "%s was written by release 0.2 of Aside, which this version does not read; it is left untouched and removed after it expires", id)
	case probe.Format != roomFormat:
		return nil, fail(Gone, "%s was written by a newer version of Aside; upgrade aside to use it", id)
	}
	var r room
	if err = json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("the metadata of %s is damaged: %w", id, err)
	}
	return &r, nil
}

// legacy reports whether data is what release 0.2 wrote for the room id, and when that room ends.
// Release 0.2 kept the whole transcript in this file and wrote no format marker.
func legacy(data []byte, id string) (expires time.Time, ok bool) {
	var probe struct {
		Format  *int            `json:"format"`
		Room    string          `json:"room"`
		Owner   string          `json:"owner"`
		Expires time.Time       `json:"expires"`
		Events  json.RawMessage `json:"events"`
	}
	if json.Unmarshal(data, &probe) != nil || probe.Format != nil || probe.Room != id || probe.Owner == "" ||
		probe.Expires.IsZero() || len(probe.Events) == 0 || probe.Events[0] != '[' {
		return time.Time{}, false
	}
	return probe.Expires, true
}

// settled loads a room for reading. A room whose last change was cut short is completed first.
func (h *Hub) settled(id string) (*room, error) {
	r, err := h.load(id)
	if err != nil || r.Pending == nil {
		return r, err
	}
	r, _, err = h.edit(id, func(*room, *head, *tx) (bool, error) { return false, nil })
	return r, err
}

func (h *Hub) save(r *room, sync int) error {
	r.Format = roomFormat
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return writeAtomic(h.file(r.ID, "room.json"), data, sync)
}

// tx collects the events one change publishes. They get their sequence numbers
// when added and reach the journal only if the change succeeds.
type tx struct {
	seq    int
	now    time.Time
	events []*Event
}

func (t *tx) add(events ...*Event) {
	for _, e := range events {
		t.seq++
		e.Seq, e.Time = t.seq, t.now
		t.events = append(t.events, e)
	}
}

func newTx(hd *head) *tx {
	return &tx{seq: hd.Seq, now: time.Now().UTC().Truncate(time.Millisecond)}
}

// edit runs change under the writer lock, then publishes the events it added
// and saves the room if it asks to.
func (h *Hub) edit(id string, change func(r *room, hd *head, t *tx) (save bool, err error)) (*room, head, error) {
	unlock, err := h.lock(id)
	if err != nil {
		return nil, head{}, err
	}
	defer unlock()
	r, err := h.load(id)
	if err != nil {
		return nil, head{}, err
	}
	hd, err := h.head(id)
	if err == nil && r.Pending != nil {
		// A commit was cut short. What it still owes the journal is decided from the journal itself.
		hd, err = h.rebuild(id)
	}
	if err != nil {
		return nil, head{}, err
	}
	if err = h.finish(r, &hd); err != nil {
		return nil, hd, err
	}
	t := newTx(&hd)
	save, err := change(r, &hd, t)
	if err != nil {
		return nil, hd, err
	}
	switch {
	case len(t.events) == 0:
		if save {
			err = h.save(r, syncAll)
		}
	case !save:
		err = h.append(r, &hd, t.events)
	default:
		err = h.commit(r, &hd, t.events)
	}
	return r, hd, err
}

// commit makes a change to a room and the events it publishes durable as one:
// the room first, naming the events, then the events.
func (h *Hub) commit(r *room, hd *head, events []*Event) error {
	r.Pending = &pending{After: hd.Seq, Events: make([]Event, len(events))}
	for i, e := range events {
		r.Pending.Events[i] = *e
	}
	if err := h.save(r, syncAll); err != nil {
		return err
	}
	if h.cut != nil && h.cut() {
		return errors.New("cut short by a test")
	}
	if err := h.append(r, hd, events); err != nil {
		return err
	}
	// Clearing the mark need not survive a crash, as long as the file is whole either way:
	// finish would find the events already appended.
	r.Pending = nil
	_ = h.save(r, syncFile)
	return nil
}

// finish completes a commit that a crash cut short after the room was saved.
func (h *Hub) finish(r *room, hd *head) error {
	p := r.Pending
	if p == nil {
		return nil
	}
	if missing := min(p.After+len(p.Events)-hd.Seq, len(p.Events)); missing > 0 {
		events := make([]*Event, 0, missing)
		for i := len(p.Events) - missing; i < len(p.Events); i++ {
			events = append(events, &p.Events[i])
		}
		if err := h.append(r, hd, events); err != nil {
			return err
		}
	}
	r.Pending = nil
	return h.save(r, syncFile)
}

// head returns the log summary. Call it under the writer lock: a summary that
// does not match the log (a crash between the append and the cache write) is rebuilt.
func (h *Hub) head(id string) (head, error) {
	var size int64
	if st, err := os.Stat(h.file(id, "log")); err == nil {
		size = st.Size()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return head{}, err
	}
	var hd head
	if data, err := os.ReadFile(h.file(id, "head")); err == nil && json.Unmarshal(data, &hd) == nil && hd.V == headVersion && hd.Size == size {
		return hd, nil
	}
	return h.rebuild(id)
}

func (h *Hub) rebuild(id string) (head, error) {
	path := h.file(id, "log")
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return head{}, err
	}
	// A torn final line is an append that never completed and was never acknowledged.
	if end := bytes.LastIndexByte(data, '\n') + 1; end != len(data) {
		if err = os.Truncate(path, int64(end)); err != nil {
			return head{}, err
		}
		data = data[:end]
	}
	hd := summarize(parse(data, pos{}))
	hd.Size = int64(len(data))
	return hd, h.saveHead(id, hd)
}

func summarize(entries []entry) head {
	hd := head{V: headVersion}
	for _, e := range entries {
		if hd.First == 0 {
			hd.First = e.Seq
		}
		hd.Seq = e.Seq
		if counted(e.Kind) {
			hd.Posts++
		}
		if delivered(e.Kind) {
			hd.Content++
		}
	}
	return hd
}

func (h *Hub) saveHead(id string, hd head) error {
	data, _ := json.Marshal(hd)
	return os.WriteFile(h.file(id, "head"), data, 0o600)
}

// encode writes one journal line. HTML escaping is off: it would triple the size of "<" and "&".
func encode(buf *bytes.Buffer, e *Event) error {
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	return enc.Encode(e)
}

// append adds numbered events to the journal under the writer lock and returns once they are durable.
// A board's journal is bounded to between its limit and twice its limit in posts.
func (h *Hub) append(r *room, hd *head, events []*Event) error {
	id, keep := r.ID, r.keep()
	var buf bytes.Buffer
	next := *hd
	next.V = headVersion
	for _, e := range events {
		if err := encode(&buf, e); err != nil {
			return err
		}
		next.Seq = e.Seq
		if counted(e.Kind) {
			next.Posts++
		}
		if delivered(e.Kind) {
			next.Content++
		}
	}
	if next.First == 0 {
		next.First = events[0].Seq
	}
	path := h.file(id, "log")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(buf.Bytes()); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	next.Size += int64(buf.Len())
	// The question of an open sealed round stays until the round ends: its seats may not
	// have read it. A rotation that the round kept from dropping enough is not tried again
	// until the journal has doubled, so a long round does not rewrite it on every post.
	pin := 0
	if r.Round != nil && r.Round.Open {
		pin = r.Round.Seq
	}
	if keep > 0 && next.Content > 2*keep && (pin == 0 || next.Content > 2*next.Floor) {
		if next, err = h.rotate(id, keep, pin); err != nil {
			return err
		}
		if next.Content > keep {
			next.Floor = next.Content
		}
	}
	*hd = next
	return h.saveHead(id, next)
}

// rotate rewrites a board's journal from its keep-th newest post on. Joins and other
// events that are not posts do not count, so they cannot push notes out. Sequence
// numbers never restart.
func (h *Hub) rotate(id string, keep, pin int) (head, error) {
	path := h.file(id, "log")
	data, err := os.ReadFile(path)
	if err != nil {
		return head{}, err
	}
	entries := parse(data, pos{})
	from, posts := len(entries), 0
	for i := len(entries) - 1; i >= 0 && (posts < keep || (pin > 0 && entries[i].Seq >= pin)); i-- {
		if delivered(entries[i].Kind) {
			posts++
			from = i
		}
	}
	// The summary describes the journal about to be replaced. Without it, a crash before the
	// new one is written makes the next writer count the journal again.
	if err = os.Remove(h.file(id, "head")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return head{}, err
	}
	var start int64
	if from > 0 {
		start = entries[from-1].end.Off
	}
	if err = writeAtomic(path, data[start:], syncAll); err != nil {
		return head{}, err
	}
	hd := summarize(entries[from:])
	hd.Size = int64(len(data)) - start
	return hd, nil
}

// parse decodes the complete lines of data, which starts at base in its log.
func parse(data []byte, base pos) []entry {
	var out []entry
	at := 0
	for {
		nl := bytes.IndexByte(data[at:], '\n')
		if nl < 0 {
			return out
		}
		line := data[at : at+nl]
		at += nl + 1
		var e entry
		if json.Unmarshal(line, &e.Event) != nil {
			continue
		}
		e.end = pos{Seq: e.Seq, Off: base.Off + int64(at), Ino: base.Ino}
		out = append(out, e)
	}
}

// readLog returns the events after p without taking the writer lock: appends are
// whole lines, and a line still being written is ignored until it is complete.
func (h *Hub) readLog(id string, p pos) ([]entry, error) {
	f, err := os.Open(h.file(id, "log"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	var ino uint64
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		ino = uint64(sys.Ino)
	}
	if p.Off > 0 && p.Ino == ino && p.Off <= st.Size() {
		data, err := io.ReadAll(io.NewSectionReader(f, p.Off, st.Size()-p.Off))
		if err != nil {
			return nil, err
		}
		out := parse(data, pos{Off: p.Off, Ino: ino})
		if (len(out) == 0 && p.Off == st.Size()) || (len(out) > 0 && out[0].Seq == p.Seq+1) {
			return out, nil
		}
	}
	// No usable offset (a first read, or a rotated board): scan from the start.
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	all := parse(data, pos{Ino: ino})
	for i := range all {
		if all[i].Seq > p.Seq {
			return all[i:], nil
		}
	}
	return nil, nil
}

// readTail returns the events in the last n bytes of the journal.
func (h *Hub) readTail(id string, n int64) ([]entry, error) {
	f, err := os.Open(h.file(id, "log"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	from := max(st.Size()-n, 0)
	data, err := io.ReadAll(io.NewSectionReader(f, from, st.Size()-from))
	if err != nil {
		return nil, err
	}
	if from > 0 {
		// The window starts mid-line: drop the fragment.
		data = data[bytes.IndexByte(data, '\n')+1:]
	}
	return parse(data, pos{}), nil
}

// seatLock serialises the reads of one seat. It returns the unlock.
func (h *Hub) seatLock(id, name string) func() {
	f, err := os.OpenFile(h.file(id, "rd."+name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return func() {}
	}
	if flock(f, unix.LOCK_EX) != nil {
		f.Close()
		return func() {}
	}
	return func() { f.Close() }
}

func (h *Hub) loadCursor(id, name string) cursor {
	var c cursor
	if data, err := os.ReadFile(h.file(id, "cur."+name)); err == nil {
		_ = json.Unmarshal(data, &c)
	}
	return c
}

// saveCursor is not synced: after a crash a seat reads a batch again, which is the safe direction.
func (h *Hub) saveCursor(id, name string, c cursor) error {
	data, _ := json.Marshal(c)
	return writeAtomic(h.file(id, "cur."+name), data, syncNone)
}

// touch records activity for a seat that posted without reading.
func (h *Hub) touch(id, name string) {
	path := h.file(id, "cur."+name)
	now := time.Now()
	if os.Chtimes(path, now, now) != nil {
		_ = h.saveCursor(id, name, cursor{})
	}
}

// present marks a seat as blocked waiting for as long as the returned release is not called.
// The mark is a shared file lock, so a killed waiter never leaves a stale one.
func (h *Hub) present(id, name string) (release func()) {
	f, err := os.OpenFile(h.file(id, "wait."+name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return func() {}
	}
	if flock(f, unix.LOCK_SH) != nil {
		f.Close()
		return func() {}
	}
	return func() { f.Close() }
}

// waiting reports whether some process is blocked waiting as this seat.
func (h *Hub) waiting(id, name string) bool {
	f, err := os.OpenFile(h.file(id, "wait."+name), os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	return flock(f, unix.LOCK_EX|unix.LOCK_NB) != nil
}

// The seat index, seats/<actor>/<room>, lists every room an actor sits in, so a
// host can find what waits for its participants without scanning every room.
func (h *Hub) seatDir(actor string) string { return filepath.Join(h.root, "seats", actor) }

func (h *Hub) markSeat(actor, id string) error {
	dir := h.seatDir(actor)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, id), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// pin keeps an actor's seat index directory in place while something watches
// it: a prune that removed the directory would silently end the watch. The
// pin is a shared lock on a file in the directory, so a watcher that dies
// releases it.
func (h *Hub) pin(actor string) (release func(), err error) {
	dir := h.seatDir(actor)
	path := filepath.Join(dir, pinFile)
	for {
		if err = os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if errors.Is(err, fs.ErrNotExist) {
			continue // pruned between the two calls
		}
		if err != nil {
			return nil, err
		}
		if err = flock(f, unix.LOCK_SH); err != nil {
			f.Close()
			return nil, err
		}
		// A prune may have unlinked the file before the lock was granted; a lock on that is worthless.
		held, herr := f.Stat()
		named, nerr := os.Stat(path)
		if herr == nil && nerr == nil && os.SameFile(held, named) {
			return func() { f.Close() }, nil
		}
		f.Close()
	}
}

// unpin removes an actor's empty seat index directory unless a watcher holds its pin.
func (h *Hub) unpin(actor string) {
	dir := h.seatDir(actor)
	path := filepath.Join(dir, pinFile)
	if f, err := os.OpenFile(path, os.O_RDWR, 0o600); err == nil {
		defer f.Close()
		if flock(f, unix.LOCK_EX|unix.LOCK_NB) != nil {
			return
		}
		os.Remove(path)
	}
	os.Remove(dir) // fails, harmlessly, if a seat appeared meanwhile
}

const pinFile = ".watched"
