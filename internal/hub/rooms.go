package hub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"
)

func (h *Hub) open(actor string, q *Request) (*View, error) {
	if err := checkText(q.Text); err != nil {
		return nil, err
	}
	name := q.Name
	if name == "" {
		name = "host"
	}
	if err := checkSeat(name, q.About, q.Via); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	r := &room{Goal: q.Text, Owner: actor, Created: now, Limit: q.Limit,
		Members: []member{{ID: actor, Name: name, About: q.About, Via: q.Via, Joined: now}}}
	switch {
	case q.Board != "":
		if !ValidBoard(q.Board) {
			return nil, fail(Invalid, "invalid board name %q: use 2-32 lowercase letters, digits or hyphens, not starting with r-", q.Board)
		}
		if q.Peers != 0 || q.TTLMS != 0 {
			return nil, fail(Invalid, "a board has no lifetime and no sealed opening round")
		}
		if r.Limit == 0 {
			r.Limit = DefaultKeep
		}
		if r.Limit < 10 || r.Limit > MaxRetention {
			return nil, fail(Invalid, "a board keeps between 10 and %d posts", MaxRetention)
		}
		r.ID, r.Board = q.Board, true
	default:
		ttl := time.Duration(q.TTLMS) * time.Millisecond
		if ttl == 0 {
			ttl = DefaultTTL
		}
		if r.Limit == 0 {
			r.Limit = DefaultPosts
		}
		if r.Limit < 1 || r.Limit > MaxPosts || ttl < time.Second || ttl > MaxLifetime {
			return nil, fail(Invalid, "choose 1-%d posts and a lifetime between 1s and 168h", MaxPosts)
		}
		if q.Peers != 0 && (q.Peers < 2 || q.Peers > roomSeats-1 || r.Limit < q.Peers) {
			return nil, fail(Invalid, "a sealed round needs 2-%d peers and a post budget that fits their answers", roomSeats-1)
		}
		// A caller may choose the ID, so that it can derive its seat credential before the room exists.
		r.ID, r.Expires = q.Room, now.Add(ttl)
		if r.ID == "" {
			var nonce [6]byte
			if _, err := rand.Read(nonce[:]); err != nil {
				return nil, err
			}
			r.ID = "r-" + hex.EncodeToString(nonce[:])
		} else if !roomID.MatchString(r.ID) {
			return nil, fail(Invalid, "invalid room ID %q", r.ID)
		}
		if q.Peers > 0 {
			r.Round = &round{Seq: 1, Need: q.Peers, Of: []string{}, Sealed: map[string]string{}, Open: true}
		}
	}
	if h.MaxRooms > 0 {
		if list, err := os.ReadDir(h.dir("")); err == nil && len(list) >= h.MaxRooms {
			return nil, fail(Limit, "this hub already holds its maximum of %d rooms and boards", h.MaxRooms)
		}
	}
	if err := os.Mkdir(h.dir(r.ID), 0o700); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		// Opening again as the same seat is a retry; anything else is a name that is taken.
		if prior, hd, perr := h.edit(r.ID, func(*room, *head) (bool, error) { return false, nil }); perr == nil && prior.Owner == actor {
			return h.view(prior, hd, actor)
		}
		if r.Board {
			return nil, fail(Conflict, "board %s already exists; take a seat with: aside join %s NAME", r.ID, r.ID)
		}
		return nil, fail(Conflict, "room %s already exists", r.ID)
	}
	unlock, err := h.lock(r.ID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err = h.save(r); err != nil {
		return nil, err
	}
	var hd head
	if err = h.append(r.ID, &hd, 0, &Event{From: name, Kind: "open", Text: r.Goal}); err != nil {
		return nil, err
	}
	if err = syncDir(h.dir(r.ID)); err != nil {
		return nil, err
	}
	if err = h.markSeat(actor, r.ID); err != nil {
		return nil, err
	}
	h.touch(r.ID, name)
	return h.view(r, hd, actor)
}

func (h *Hub) join(actor string, q *Request) (*View, bool, error) {
	if err := checkSeat(q.Name, q.About, q.Via); err != nil {
		return nil, false, err
	}
	var resumed bool
	r, hd, err := h.edit(q.Room, func(r *room, hd *head) (bool, error) {
		if err := r.active(); err != nil {
			return false, err
		}
		if m := r.member(actor); m != nil {
			if !strings.EqualFold(m.Name, q.Name) {
				return false, fail(Conflict, "this participant already sits in %s as %s", r.ID, m.Name)
			}
			if m.Done && !r.Board {
				return false, fail(Gone, "seat %s has finished in %s", m.Name, r.ID)
			}
			resumed = true
			changed := m.Done || (q.About != "" && q.About != m.About)
			m.Done = false
			if q.About != "" {
				m.About = q.About
			}
			return changed, nil
		}
		for _, m := range r.Members {
			if strings.EqualFold(m.Name, q.Name) {
				return false, fail(Conflict, "the name %s is taken in %s; choose another", m.Name, r.ID)
			}
		}
		answering := r.Round != nil && r.Round.Open && !q.Observer
		if answering && len(r.Round.Of) >= r.Round.Need {
			return false, fail(Denied, "every answering seat of the sealed round in %s is taken; join with --observer to follow without answering", r.ID)
		}
		if len(r.Members) >= r.seats() {
			return false, fail(Limit, "%s is full (%d seats)", r.ID, r.seats())
		}
		r.Members = append(r.Members, member{ID: actor, Name: q.Name, About: q.About, Via: q.Via, Joined: time.Now().UTC()})
		if answering {
			r.Round.Of = append(r.Round.Of, q.Name)
		}
		if r.Board && hd.Seq > boardCatchUp {
			// A board can be long: a new seat starts with its recent posts, and history has the rest.
			at := pos{Seq: hd.Seq - boardCatchUp}
			_ = h.saveCursor(r.ID, q.Name, cursor{Seen: at, Prev: at})
		}
		return true, h.append(r.ID, hd, r.keep(), &Event{From: q.Name, Kind: "join", Text: q.About})
	})
	if err != nil {
		return nil, false, err
	}
	if err = h.markSeat(actor, q.Room); err != nil {
		return nil, false, err
	}
	v, err := h.view(r, hd, actor)
	return v, resumed, err
}

// keep is the journal bound to pass to append: boards rotate, rooms end at their budget.
func (r *room) keep() int {
	if r.Board {
		return r.Limit
	}
	return 0
}

// addressees resolves seat names, ignoring case, to their exact names in the room's order.
func (r *room) addressees(from string, to []string) ([]string, error) {
	want := map[string]bool{}
	for _, n := range to {
		if n = strings.TrimSpace(n); n == "" {
			continue
		}
		found := false
		for _, m := range r.Members {
			if strings.EqualFold(m.Name, n) {
				if m.Name == from {
					return nil, fail(Invalid, "a post cannot be addressed to its own sender")
				}
				want[m.Name], found = true, true
			}
		}
		if !found {
			return nil, fail(NotFound, "no seat named %s in %s (seats: %s)", n, r.ID, strings.Join(r.names(), ", "))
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

func (r *room) names() []string {
	out := make([]string, len(r.Members))
	for i, m := range r.Members {
		out[i] = m.Name
	}
	return out
}

func (h *Hub) post(actor string, q *Request) (*Event, error) {
	kind := q.Kind
	if kind == "" {
		kind = "say"
	}
	if kind != "say" && kind != "ready" && kind != "done" {
		return nil, fail(Invalid, "unknown post kind %q", kind)
	}
	if kind != "done" || q.Text != "" {
		if err := checkText(q.Text); err != nil {
			return nil, err
		}
	}
	if len(q.Key) > 128 || strings.ContainsAny(q.Key, "\r\n\x00") {
		return nil, fail(Invalid, "a retry key is at most 128 bytes on one line")
	}
	if q.Private && len(q.To) == 0 {
		return nil, fail(Invalid, "a private post needs --to")
	}
	var sent Event
	_, _, err := h.edit(q.Room, func(r *room, hd *head) (bool, error) {
		m := r.member(actor)
		if m == nil {
			return false, fail(Denied, "no seat in %s for this caller; join with: aside join %s NAME", r.ID, r.ID)
		}
		to, err := r.addressees(m.Name, q.To)
		if err != nil {
			return false, err
		}
		if q.Key != "" {
			// A retry of a post that was stored answers with the stored post, even after the room
			// ended. Retries follow their original closely, so only the journal's tail is searched.
			recent, err := h.readTail(r.ID, retryWindow)
			if err != nil {
				return false, err
			}
			for _, e := range recent {
				if e.From == m.Name && e.Key == q.Key {
					if e.Kind != kind || e.Text != q.Text || e.ReplyTo != q.ReplyTo || e.Private != q.Private || !slices.Equal(e.To, to) {
						return false, fail(Conflict, "retry key %q was already used for a different post", q.Key)
					}
					sent = e.Event
					// The original may have crashed after its append and before it saved the seat as done.
					finish := kind == "done" && !m.Done
					m.Done = m.Done || finish
					return finish, nil
				}
			}
		}
		if err := r.active(); err != nil {
			return false, err
		}
		if m.Done {
			return false, fail(Gone, "seat %s has finished in %s", m.Name, r.ID)
		}
		if q.ReplyTo < 0 || q.ReplyTo > hd.Seq {
			return false, fail(Invalid, "--reply-to %d: the last post is #%d", q.ReplyTo, hd.Seq)
		}
		save := false
		if rd := r.Round; rd != nil && rd.Open {
			if q.Private {
				return false, fail(Denied, "private posts wait until the sealed round is revealed")
			}
			if slices.Contains(rd.Of, m.Name) {
				if kind != "done" || q.Text != "" {
					return false, fail(Denied, "your answer is sealed until every peer has one: record it with aside submit, then aside next")
				}
				// Leaving without an answer takes the seat out of the round so the others are not held.
				rd.Of = slices.DeleteFunc(rd.Of, func(n string) bool { return n == m.Name })
				rd.Need--
				delete(rd.Sealed, m.Name)
			}
		}
		if kind == "done" {
			m.Done, save = true, true
		} else if !r.Board && hd.Posts >= r.Limit {
			return false, fail(Limit, "%s has used its %d posts; record a conclusion with aside done", r.ID, r.Limit)
		}
		sent = Event{From: m.Name, Kind: kind, Text: q.Text, Key: q.Key, ReplyTo: q.ReplyTo, To: to, Private: q.Private}
		events := []*Event{&sent}
		answers, revealed, err := h.reveal(r, false)
		if err != nil {
			return false, err
		}
		for i := range answers {
			events = append(events, &answers[i])
		}
		if err := h.append(r.ID, hd, r.keep(), events...); err != nil {
			return false, err
		}
		h.touch(r.ID, m.Name)
		return save || revealed, nil
	})
	if err != nil {
		return nil, err
	}
	return &sent, nil
}

func (h *Hub) close(actor, id string) (*View, error) {
	r, hd, err := h.edit(id, func(r *room, hd *head) (bool, error) {
		m := r.member(actor)
		if m == nil || actor != r.Owner {
			return false, fail(Denied, "only the seat that opened %s can close it", r.ID)
		}
		if !r.Closed.IsZero() {
			return false, nil
		}
		r.Closed = time.Now().UTC()
		return true, h.append(r.ID, hd, r.keep(), &Event{From: m.Name, Kind: "close"})
	})
	if err != nil {
		return nil, err
	}
	return h.view(r, hd, actor)
}

type readOpts struct {
	hold, direct, again bool
	nonce               string
	mark                bool // record the nonce even when nothing is delivered, so a join can be retried
}

// read returns the unread posts for a seat and moves its cursor past them.
// When final is false, posts that should not wake the seat stay unread.
func (h *Hub) read(actor, id string, o readOpts, final bool) (Batch, *room, error) {
	r, err := h.load(id)
	if err != nil {
		return Batch{}, nil, err
	}
	m := r.member(actor)
	if m == nil {
		return Batch{}, nil, fail(Denied, "no seat in %s for this caller; join with: aside join %s NAME", id, id)
	}
	// One read per seat at a time: a background wait and a foreground say must not both deliver a post.
	defer h.seatLock(id, m.Name)()
	cur := h.loadCursor(id, m.Name)
	start := cur.Seen
	redo := o.again || (o.nonce != "" && o.nonce == cur.Nonce)
	if redo {
		start = cur.Prev
	}
	entries, err := h.readLog(id, start)
	if err != nil {
		return Batch{}, nil, err
	}
	b := Batch{Room: id, Seat: m.Name, Status: "waiting", Events: []Event{}, Through: cur.Seen.Seq}
	through, size, wake, full := start, 0, false, false
	for i := range entries {
		e := &entries[i]
		if e.From != m.Name && delivered(e.Kind) && visible(&e.Event, m.Name) {
			if len(b.Events) > 0 && (size+len(e.Text) > batchBytes || len(b.Events) == batchEvents) {
				full = true
			}
			if full {
				b.More++
			} else {
				b.Events = append(b.Events, e.Event)
				size += len(e.Text)
			}
			// A post that should wake the seat does so even when it lies beyond this batch.
			if (!o.hold || e.Kind == "say" || e.Kind == "round" || e.Kind == "answer") && (!o.direct || named(&e.Event, m.Name)) {
				wake = true
			}
		}
		if !full {
			through = e.end
		}
	}
	switch status := r.status(time.Now()); {
	case status != "open":
		b.Status = status
	case len(b.Events) == 0:
	case wake || final:
		b.Status = "messages"
	default:
		// Peers' conclusions, or posts for other seats: leave them unread until something wakes this seat.
		b.Events, b.More = b.Events[:0], 0
		return b, r, nil
	}
	next := cursor{Seen: through, Prev: cur.Prev, Nonce: cur.Nonce}
	if len(b.Events) > 0 || o.mark {
		next.Prev, next.Nonce = start, o.nonce
	}
	if next != cur {
		if err = h.saveCursor(id, m.Name, next); err != nil {
			return b, r, err
		}
	}
	b.Through = through.Seq
	return b, r, nil
}

// next reads a seat's inbox, waiting up to wait for something to read.
// A sliced wait is part of a longer one: when it ends early it reports "waiting", not "timeout".
func (h *Hub) next(ctx context.Context, actor, id string, wait time.Duration, o readOpts, sliced bool) (Batch, error) {
	if wait <= 0 {
		b, _, err := h.read(actor, id, o, true)
		if err == nil && b.Status == "waiting" {
			b.Status = "timeout"
		}
		return b, err
	}
	s, err := h.notify.sub(journalChange)
	if err != nil {
		return Batch{}, err
	}
	defer s.close()
	if err = s.add(h.dir(id)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = fail(NotFound, "no room or board named %s on this hub", id)
		}
		return Batch{}, err
	}
	h.Stats.waiters.Add(1)
	defer h.Stats.waiters.Add(-1)
	end := time.Now().Add(wait)
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	for {
		last := !time.Now().Before(end)
		b, r, err := h.read(actor, id, o, last && !sliced)
		if err != nil || b.Status != "waiting" {
			return b, err
		}
		if last {
			if !sliced {
				b.Status = "timeout"
			}
			return b, nil
		}
		if release == nil {
			release = h.present(id, b.Seat)
		}
		until := end
		if !r.Expires.IsZero() && r.Expires.Before(until) {
			until = r.Expires
		}
		if err = s.wait(ctx, until); err != nil {
			return b, err
		}
	}
}

// history returns a visible slice of the transcript without moving any cursor.
func (h *Hub) history(actor string, q *Request) ([]Event, int, error) {
	r, err := h.load(q.Room)
	if err != nil {
		return nil, 0, err
	}
	if q.After < 0 || q.Last < 0 || q.Thread < 0 {
		return nil, 0, fail(Invalid, "--after, --last and --thread take positive numbers")
	}
	viewer := ""
	if m := r.member(actor); m != nil {
		viewer = m.Name
	}
	entries, err := h.readLog(q.Room, pos{})
	if err != nil {
		return nil, 0, err
	}
	if n := len(entries); n > 0 && q.After > entries[n-1].Seq {
		return nil, 0, fail(Invalid, "--after %d: the last post is #%d", q.After, entries[n-1].Seq)
	}
	thread := map[int]bool{q.Thread: true}
	out := []Event{}
	for i := range entries {
		e := &entries[i].Event
		if q.Thread > 0 {
			if !thread[e.Seq] && !thread[e.ReplyTo] {
				continue
			}
			thread[e.Seq] = true
		}
		if e.Seq > q.After && visible(e, viewer) {
			out = append(out, *e)
		}
	}
	if q.Last > 0 && len(out) > q.Last {
		out = out[len(out)-q.Last:]
	}
	// One answer is bounded. With --after the oldest are kept so the caller can page forward;
	// otherwise the newest are.
	if more := len(out) - historyMax; more > 0 {
		if q.After > 0 {
			return out[:historyMax], more, nil
		}
		return out[more:], more, nil
	}
	return out, 0, nil
}

// watch streams the visible transcript after a sequence number until the room ends.
func (h *Hub) watch(ctx context.Context, actor, id string, after int, emit func(any) error) error {
	if after < 0 {
		return fail(Invalid, "--after takes a positive number")
	}
	s, err := h.notify.sub(journalChange)
	if err != nil {
		return err
	}
	defer s.close()
	if err = s.add(h.dir(id)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = fail(NotFound, "no room or board named %s on this hub", id)
		}
		return err
	}
	at := pos{Seq: after}
	for {
		r, err := h.load(id)
		if err != nil {
			return err
		}
		viewer := ""
		if m := r.member(actor); m != nil {
			viewer = m.Name
		}
		entries, err := h.readLog(id, at)
		if err != nil {
			return err
		}
		for i := range entries {
			if visible(&entries[i].Event, viewer) {
				if err = emit(entries[i].Event); err != nil {
					return err
				}
			}
			at = entries[i].end
		}
		if r.status(time.Now()) != "open" {
			return nil
		}
		if err = s.wait(ctx, r.Expires); err != nil {
			return err
		}
	}
}

// view describes a room to a caller. It counts each seat's unread posts from one pass over the journal.
func (h *Hub) view(r *room, hd head, actor string) (*View, error) {
	entries, err := h.readLog(r.ID, pos{})
	if err != nil {
		return nil, err
	}
	v := &View{Room: r.ID, Board: r.Board, Goal: r.Goal, Status: r.status(time.Now()), Phase: r.phase(),
		Posts: hd.Posts, Limit: r.Limit, LastSeq: hd.Seq, Expires: r.Expires, Members: make([]Member, 0, len(r.Members))}
	if rd := r.Round; rd != nil && rd.Open {
		v.OpenSeats = max(0, rd.Need-len(rd.Of))
		for _, n := range rd.Of {
			if _, ok := rd.Sealed[n]; !ok {
				v.Pending = append(v.Pending, n)
			}
		}
	}
	for _, m := range r.Members {
		cur := h.loadCursor(r.ID, m.Name)
		mv := Member{Name: m.Name, About: m.About, Via: m.Via, State: "active", Seen: cur.Seen.Seq}
		if st, err := os.Stat(h.file(r.ID, "cur."+m.Name)); err == nil {
			mv.Active = st.ModTime().UTC().Truncate(time.Second)
		}
		for i := range entries {
			e := &entries[i].Event
			if e.Seq > cur.Seen.Seq && e.From != m.Name && delivered(e.Kind) && visible(e, m.Name) {
				mv.Unread++
			}
		}
		switch {
		case m.Done:
			mv.State = "done"
		case v.Status == "open" && h.waiting(r.ID, m.Name):
			mv.State = "waiting"
		}
		if m.ID == actor {
			v.Seat = m.Name
		}
		v.Members = append(v.Members, mv)
	}
	return v, nil
}

func (h *Hub) status(actor, id string) (*View, error) {
	r, hd, err := h.edit(id, func(*room, *head) (bool, error) { return false, nil })
	if err != nil {
		return nil, err
	}
	return h.view(r, hd, actor)
}

// boards lists the boards on this hub.
func (h *Hub) boards() ([]View, error) {
	list, err := os.ReadDir(h.dir(""))
	if err != nil {
		return nil, err
	}
	out := []View{}
	for _, e := range list {
		if !ValidBoard(e.Name()) {
			continue
		}
		r, hd, err := h.edit(e.Name(), func(*room, *head) (bool, error) { return false, nil })
		if err != nil {
			continue // a board still being created or removed
		}
		out = append(out, View{Room: r.ID, Board: true, Goal: r.Goal, Status: r.status(time.Now()), Limit: r.Limit, LastSeq: hd.Seq,
			Members: make([]Member, len(r.Members))})
	}
	return out, nil
}
