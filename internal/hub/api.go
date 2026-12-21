package hub

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// Stats counts what a hub has done since it was opened.
type Stats struct {
	start   time.Time
	waiters atomic.Int64
	errors  atomic.Int64
	mu      sync.Mutex
	ops     map[string]uint64
}

func (s *Stats) count(op string) {
	s.mu.Lock()
	if s.ops == nil {
		s.ops = map[string]uint64{}
	}
	s.ops[op]++
	s.mu.Unlock()
}

// Ops returns a copy of the per-operation request counts.
func (s *Stats) Ops() map[string]uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]uint64, len(s.ops))
	for k, v := range s.ops {
		out[k] = v
	}
	return out
}

var ops = map[string]bool{"ping": true, "open": true, "join": true, "post": true, "read": true, "round": true, "submit": true,
	"reveal": true, "status": true, "history": true, "close": true, "seats": true, "boards": true}

// Do performs one operation. A read or seats request with a wait blocks until
// it has something to return, the wait ends or ctx is done.
func (h *Hub) Do(ctx context.Context, q *Request) (*Response, error) {
	if !ops[q.Op] {
		return nil, fail(Invalid, "unknown operation %q", q.Op)
	}
	h.Stats.count(q.Op)
	res, err := h.do(ctx, q)
	if err != nil {
		h.Stats.errors.Add(1)
	}
	return res, err
}

func (h *Hub) do(ctx context.Context, q *Request) (*Response, error) {
	actor := actorID(q.Actor)
	wait := time.Duration(q.WaitMS) * time.Millisecond
	if wait < 0 || wait > MaxLifetime {
		return nil, fail(Invalid, "a wait is between 0 and 168h")
	}
	switch q.Op {
	case "ping":
		id, err := h.ID()
		return &Response{Version: Version, Hub: id}, err
	case "boards":
		list, err := h.boards()
		return &Response{Rooms: list}, err
	case "seats":
		ids, err := actorIDs(q.Actors)
		if err != nil {
			return nil, err
		}
		list, err := h.waitSeats(ctx, ids, q.Labels, q.Unread, wait)
		return &Response{Seats: list}, err
	}
	// Everything else addresses one room, and all but reading its transcript needs a seat credential.
	if q.Op != "open" || q.Room != "" {
		if err := checkRoom(q.Room); err != nil {
			return nil, err
		}
	}
	if q.Op != "status" && q.Op != "history" && len(q.Actor) < 32 {
		return nil, fail(Denied, "a seat credential is required")
	}
	switch q.Op {
	case "open":
		v, err := h.open(actor, q)
		return &Response{Room: v}, err
	case "join":
		v, resumed, _, err := h.join(actor, q)
		if err != nil {
			return nil, err
		}
		if resumed {
			// The caller came back to its seat: what it has not read stays unread until it reads.
			return &Response{Room: v, Resumed: true}, nil
		}
		// A first join, or the retry of one whose answer was lost: the nonce repeats its catch-up.
		if h.joined != nil {
			h.joined()
		}
		b, r, err := h.read(actor, q.Room, readOpts{nonce: q.Nonce, mark: q.Nonce != ""}, true)
		if err != nil {
			return nil, err
		}
		if b.Status == "waiting" {
			b.Status = "timeout"
		}
		// The room is described as of the posts just read, never as it was before them: a
		// round revealed in between must not be shown as sealed above its own answers, and
		// the seat has read what it was just given. The posts are already taken from the
		// inbox, so a description that cannot be had again does not stop them.
		if after, err := h.status(actor, q.Room); err == nil && !h.stale {
			v = after
		} else {
			v.Status, v.Phase, v.Pending = r.status(time.Now()), r.phase(), r.pending()
		}
		return &Response{Room: v, Inbox: &b}, nil
	case "post":
		e, err := h.post(actor, q)
		return &Response{Sent: e}, err
	case "read":
		b, err := h.next(ctx, actor, q.Room, wait, readOpts{hold: q.Hold, direct: q.Direct, again: q.Again, nonce: q.Nonce}, q.sliced)
		return &Response{Inbox: &b}, err
	case "round":
		v, err := h.startRound(actor, q)
		return &Response{Room: v}, err
	case "submit":
		if q.Show {
			text, err := h.own(actor, q.Room)
			return &Response{Text: text}, err
		}
		v, err := h.submit(actor, q)
		return &Response{Room: v}, err
	case "reveal":
		v, err := h.forceReveal(actor, q)
		return &Response{Room: v}, err
	case "status":
		v, err := h.status(actor, q.Room)
		return &Response{Room: v}, err
	case "history":
		list, more, err := h.history(actor, q)
		return &Response{Events: list, More: more}, err
	default: // close
		v, err := h.close(actor, q.Room)
		return &Response{Room: v}, err
	}
}

func actorIDs(secrets []string) ([]string, error) {
	if len(secrets) > maxActors {
		return nil, fail(Limit, "at most %d participants in one request", maxActors)
	}
	ids := make([]string, len(secrets))
	for i, s := range secrets {
		if len(s) < 32 {
			return nil, fail(Denied, "a seat credential is required")
		}
		ids[i] = actorID(s)
	}
	return ids, nil
}

// Stream runs a streaming operation until it ends or ctx is done: "watch"
// emits Event values, "listen" emits Seat values.
func (h *Hub) Stream(ctx context.Context, q *Request, emit func(any) error) error {
	// A stream holds a connection and a subscription for as long as a waiting request does.
	h.Stats.waiters.Add(1)
	defer h.Stats.waiters.Add(-1)
	switch q.Op {
	case "watch":
		h.Stats.count(q.Op)
		if err := checkRoom(q.Room); err != nil {
			return err
		}
		return h.watch(ctx, actorID(q.Actor), q.Room, q.After, emit)
	case "listen":
		h.Stats.count(q.Op)
		if len(q.Actors) == 0 {
			return fail(Invalid, "listen needs at least one participant")
		}
		ids, err := actorIDs(q.Actors)
		if err != nil {
			return err
		}
		return h.listen(ctx, ids, q.Labels, emit)
	}
	return fail(Invalid, "unknown stream %q", q.Op)
}

// Prune deletes rooms that ended more than retain ago, closed boards likewise,
// and seat-index entries that point at rooms no longer on disk. A room it
// cannot read is never deleted: unreadable lists those, for a person to look at.
func (h *Hub) Prune(retain time.Duration) (removed int, unreadable []string, err error) {
	list, err := os.ReadDir(h.dir(""))
	if err != nil {
		return 0, nil, err
	}
	cutoff := time.Now().Add(-retain)
	for _, e := range list {
		if !ValidRoom(e.Name()) {
			continue
		}
		// Taking the lock can create its file, which makes the directory look new: note its age first.
		var age time.Duration
		if st, serr := os.Stat(h.dir(e.Name())); serr == nil {
			age = time.Since(st.ModTime())
		}
		unlock, err := h.lock(e.Name())
		if err != nil {
			var gone *Error
			if !errors.As(err, &gone) || gone.Code != NotFound {
				unreadable = append(unreadable, e.Name())
			}
			continue
		}
		r, err := h.load(e.Name())
		ended := time.Time{}
		var missing *Error
		switch {
		case errors.As(err, &missing) && missing.Code == NotFound:
			// A directory without room.json is an open that never finished, or one still in
			// progress: leave it a minute before treating it as abandoned. One that has a
			// journal is a room that lost its metadata, which a person may be able to restore.
			if _, lerr := os.Stat(h.file(e.Name(), "log")); lerr == nil {
				unreadable = append(unreadable, e.Name())
			} else if age > time.Minute {
				ended = time.Now().Add(-age)
			}
		case err != nil:
			// Only a room that is positively one of release 0.2's is removed unread, once the
			// lifetime it recorded has passed. A damaged file, a failed read or a room from a
			// newer release may be a live board: it stays.
			data, rerr := os.ReadFile(h.file(e.Name(), "room.json"))
			if expires, ok := legacy(data, e.Name()); rerr == nil && ok && roomID.MatchString(e.Name()) {
				ended = expires
			} else {
				unreadable = append(unreadable, e.Name())
			}
		case !r.Closed.IsZero():
			ended = r.Closed
		case !r.Expires.IsZero():
			ended = r.Expires
		}
		if !ended.IsZero() && ended.Before(cutoff) {
			if os.RemoveAll(h.dir(e.Name())) == nil {
				removed++
			}
		}
		unlock()
	}
	index := filepath.Join(h.root, "seats")
	actors, _ := os.ReadDir(index)
	for _, a := range actors {
		rooms, _ := os.ReadDir(filepath.Join(index, a.Name()))
		left := 0
		for _, r := range rooms {
			if r.Name() == pinFile {
				continue
			}
			if _, err := os.Stat(h.dir(r.Name())); err != nil && os.Remove(filepath.Join(index, a.Name(), r.Name())) == nil {
				continue
			}
			left++
		}
		if left == 0 {
			h.unpin(a.Name())
		}
	}
	return removed, unreadable, nil
}
