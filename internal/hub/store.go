package hub

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// A room is a directory:
//
//	room.json   membership, sealed-round state and lifetime; replaced atomically, rarely
//	log         the journal, one JSON event per line, append-only
//	head        the last sequence number, post count and log size; a cache of the log
//	lock        the writer lock
//	cur.NAME    one seat's read cursor, written only by that seat
//	rd.NAME     held (flock) while that seat's cursor is being read and moved
//	wait.NAME   held (flock) while that seat is blocked waiting
//
// A post appends one line and syncs it. Nothing rewrites the transcript, and a
// read costs only the bytes after the reader's cursor.

type room struct {
	ID      string    `json:"room"`
	Board   bool      `json:"board,omitempty"`
	Goal    string    `json:"goal"`
	Owner   string    `json:"owner"`
	Created time.Time `json:"created"`
	Expires time.Time `json:"expires,omitzero"`
	Limit   int       `json:"limit"`
	Closed  time.Time `json:"closed,omitzero"`
	Members []member  `json:"members"`
	Round   *round    `json:"round,omitempty"`
}

type member struct {
	ID     string    `json:"id"`
	Name   string    `json:"name"`
	About  string    `json:"about,omitempty"`
	Via    string    `json:"via,omitempty"`
	Done   bool      `json:"done,omitempty"`
	Joined time.Time `json:"joined"`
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
	Seq   int   `json:"seq"`
	First int   `json:"first"`
	Posts int   `json:"posts"`
	Size  int64 `json:"size"`
}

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

// cursor is a seat's read position. Prev is where the last delivered batch
// started, so a batch whose output was lost can be read again.
type cursor struct {
	Seen  pos    `json:"seen"`
	Prev  pos    `json:"prev"`
	Nonce string `json:"nonce,omitempty"`
}

func (h *Hub) dir(id string) string        { return filepath.Join(h.root, "rooms", id) }
func (h *Hub) file(id, name string) string { return filepath.Join(h.root, "rooms", id, name) }

func writeAtomic(path string, data []byte, durable bool) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil && durable {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil || !durable {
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
	var r room
	if err = json.Unmarshal(data, &r); err != nil {
		// Most likely a room written by an older release, whose format this one does not read.
		return nil, fail(Gone, "%s was written by another version of Aside and cannot be read by this one; it is removed after it expires", id)
	}
	return &r, nil
}

func (h *Hub) save(r *room) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return writeAtomic(h.file(r.ID, "room.json"), data, true)
}

// edit runs change under the writer lock and saves the room if it asks to.
func (h *Hub) edit(id string, change func(r *room, hd *head) (save bool, err error)) (*room, head, error) {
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
	if err != nil {
		return nil, head{}, err
	}
	save, err := change(r, &hd)
	if err != nil {
		return nil, hd, err
	}
	if save {
		err = h.save(r)
	}
	return r, hd, err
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
	if data, err := os.ReadFile(h.file(id, "head")); err == nil && json.Unmarshal(data, &hd) == nil && hd.Size == size {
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
	hd := head{Size: int64(len(data))}
	for _, e := range parse(data, pos{}) {
		if hd.First == 0 {
			hd.First = e.Seq
		}
		hd.Seq = e.Seq
		if counted(e.Kind) {
			hd.Posts++
		}
	}
	return hd, h.saveHead(id, hd)
}

func (h *Hub) saveHead(id string, hd head) error {
	data, _ := json.Marshal(hd)
	return os.WriteFile(h.file(id, "head"), data, 0o600)
}

// append adds events to the journal under the writer lock and returns once they are durable.
// A board passes keep to bound its journal to between keep and 2*keep events.
func (h *Hub) append(id string, hd *head, keep int, events ...*Event) error {
	var buf bytes.Buffer
	now := time.Now().UTC().Truncate(time.Millisecond)
	next := *hd
	for _, e := range events {
		next.Seq++
		e.Seq, e.Time = next.Seq, now
		line, err := json.Marshal(e)
		if err != nil {
			return err
		}
		buf.Write(line)
		buf.WriteByte('\n')
		if counted(e.Kind) {
			next.Posts++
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
	if keep > 0 && next.Seq-next.First+1 > 2*keep {
		if err = h.rotate(id, &next, keep); err != nil {
			return err
		}
	}
	*hd = next
	return h.saveHead(id, next)
}

// rotate rewrites a board's journal with its newest keep events. Sequence numbers never restart.
func (h *Hub) rotate(id string, hd *head, keep int) error {
	path := h.file(id, "log")
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	first := hd.Seq - keep + 1
	start := 0
	for _, e := range parse(data, pos{}) {
		if e.Seq >= first {
			buf.Write(data[start:e.end.Off])
		}
		start = int(e.end.Off)
	}
	if err = writeAtomic(path, buf.Bytes(), true); err != nil {
		return err
	}
	hd.First, hd.Size = first, int64(buf.Len())
	return nil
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
	return writeAtomic(h.file(id, "cur."+name), data, false)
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
