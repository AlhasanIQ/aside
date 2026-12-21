package hub

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"sort"
	"time"
)

// seatOf reads one room as one seat, without moving its cursor.
func (h *Hub) seatOf(r *room, actor string) (Seat, bool) {
	m := r.member(actor)
	if m == nil {
		return Seat{}, false
	}
	cur := h.loadCursor(r.ID, m.Name)
	s := Seat{Room: r.ID, Name: m.Name, Goal: r.Goal, Board: r.Board, Seen: cur.Seen.Seq, LastSeq: cur.Seen.Seq,
		Expires: r.Expires, Status: r.status(time.Now()), actor: actor}
	if m.Done {
		s.Status = "done"
	}
	entries, _ := h.readLog(r.ID, cur.Seen)
	for i := range entries {
		e := &entries[i].Event
		s.LastSeq = e.Seq
		if e.From == m.Name || !delivered(e.Kind) || !visible(e, m.Name) {
			continue
		}
		s.Unread++
		if len(e.To) == 0 || named(e, m.Name) {
			s.Addressed++
		}
	}
	return s, true
}

// seats lists the rooms some actors sit in, by room.
func (h *Hub) seats(actors, labels []string, unreadOnly bool) ([]Seat, error) {
	out := []Seat{}
	for i, actor := range actors {
		list, err := os.ReadDir(h.seatDir(actor))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, e := range list {
			if !ValidRoom(e.Name()) {
				continue
			}
			r, err := h.settled(e.Name())
			if err != nil {
				continue // a room that was pruned
			}
			if s, ok := h.seatOf(r, actor); ok && (!unreadOnly || (s.Status == "open" && s.Unread > 0)) {
				if i < len(labels) {
					s.Participant = labels[i]
				}
				out = append(out, s)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Room < out[j].Room })
	return out, nil
}

// pinAll pins every actor's seat index for a watcher and returns the release.
func (h *Hub) pinAll(actors []string) (release func(), err error) {
	var held []func()
	release = func() {
		for _, r := range held {
			r()
		}
	}
	for _, actor := range actors {
		r, err := h.pin(actor)
		if err != nil {
			release()
			return nil, err
		}
		held = append(held, r)
	}
	return release, nil
}

// follow subscribes to each actor's pinned seat index and to every room listed in it.
func (h *Hub) follow(s *sub, actors []string) error {
	for _, actor := range actors {
		dir := h.seatDir(actor)
		if err := s.add(dir); err != nil {
			return err
		}
		list, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range list {
			if ValidRoom(e.Name()) {
				_ = s.add(h.dir(e.Name())) // a pruned room has nothing to watch
			}
		}
	}
	return nil
}

// waitSeats lists seats, and with unreadOnly and a wait, blocks until one has something unread.
func (h *Hub) waitSeats(ctx context.Context, actors, labels []string, unreadOnly bool, wait time.Duration) ([]Seat, error) {
	if wait <= 0 || !unreadOnly {
		return h.seats(actors, labels, unreadOnly)
	}
	s, err := h.notify.sub(seatChange)
	if err != nil {
		return nil, err
	}
	defer s.close()
	release, err := h.pinAll(actors)
	if err != nil {
		return nil, err
	}
	defer release()
	h.Stats.waiters.Add(1)
	defer h.Stats.waiters.Add(-1)
	end := time.Now().Add(wait)
	for {
		if err = h.follow(s, actors); err != nil {
			return nil, err
		}
		list, err := h.seats(actors, labels, true)
		if err != nil || len(list) > 0 || !time.Now().Before(end) {
			return list, err
		}
		if err = s.wait(ctx, end); err != nil {
			return list, err
		}
	}
}

// listen streams every seat that has unread posts in a live room: once at the
// start, then whenever such a seat changes. It is the wake hook for a host
// that runs its participants on demand. The host then reads as that
// participant, so the room keeps owning every unread position.
func (h *Hub) listen(ctx context.Context, actors, labels []string, emit func(any) error) error {
	s, err := h.notify.sub(seatChange)
	if err != nil {
		return err
	}
	defer s.close()
	release, err := h.pinAll(actors)
	if err != nil {
		return err
	}
	defer release()
	last := map[string][2]int{}
	for {
		if err = h.follow(s, actors); err != nil {
			return err
		}
		list, err := h.seats(actors, labels, false)
		if err != nil {
			return err
		}
		for _, seat := range list {
			key := seat.actor + "/" + seat.Room
			mark := [2]int{seat.LastSeq, seat.Seen}
			if seat.Status != "open" || seat.Unread == 0 {
				delete(last, key)
				continue
			}
			if last[key] == mark {
				continue
			}
			last[key] = mark
			if err = emit(seat); err != nil {
				return err
			}
		}
		if err = s.wait(ctx, time.Time{}); err != nil {
			return err
		}
	}
}
