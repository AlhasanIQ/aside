package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/fsnotify/fsnotify"
)

// The seat index: seats/<actor>/<room> marks every room a participant holds a seat in, so a host that is not a
// running session (an agent space, a service) can find what waits for it without scanning every room. Rooms
// joined before the index existed are not listed.

type seatInfo struct {
	Participant string    `json:"participant,omitempty"`
	Room        string    `json:"room"`
	Name        string    `json:"name"`
	Goal        string    `json:"goal"`
	Status      string    `json:"status"` // open, closed, expired, done
	Seen        int       `json:"seen"`
	LastSeq     int       `json:"last_seq"`
	Unread      int       `json:"unread"`    // posts from other seats after this seat's cursor
	Addressed   int       `json:"addressed"` // of those, posts for everyone or naming this seat
	Expires     time.Time `json:"expires"`
}

func (s *store) seatDir(actor string) string { return filepath.Join(s.root, "seats", actor) }

func (s *store) markSeat(id string) error {
	dir := s.seatDir(s.actor)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, id), os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	return f.Close()
}

func delivered(e event) bool {
	return e.Kind == "say" || e.Kind == "opening" || e.Kind == "ready" || e.Kind == "done"
}

// seatOf reads one room as one seat, without moving its cursor.
func seatOf(r *room, actor string) (seatInfo, bool) {
	m := r.person(actor)
	if m == nil {
		return seatInfo{}, false
	}
	in := seatInfo{Room: r.ID, Name: m.Name, Goal: r.Goal, Seen: m.Seen, LastSeq: len(r.Events), Expires: r.Expires, Status: "open"}
	switch {
	case m.Done:
		in.Status = "done"
	case r.Closed:
		in.Status = "closed"
	case !time.Now().Before(r.Expires):
		in.Status = "expired"
	}
	if m.Seen < len(r.Events) {
		for _, e := range r.Events[m.Seen:] {
			if e.From == m.Name || !delivered(e) {
				continue
			}
			in.Unread++
			if len(e.To) == 0 {
				in.Addressed++
				continue
			}
			for _, n := range e.To {
				if n == m.Name {
					in.Addressed++
					break
				}
			}
		}
	}
	return in, true
}

// seats lists the rooms an actor sits in, oldest room ID first.
func (s *store) seats(actor string) ([]seatInfo, error) {
	entries, err := os.ReadDir(s.seatDir(actor))
	if errors.Is(err, os.ErrNotExist) {
		return []seatInfo{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []seatInfo{}
	for _, e := range entries {
		if !roomID.MatchString(e.Name()) {
			continue
		}
		r, err := s.load(e.Name())
		if err != nil {
			continue // a room removed by hand
		}
		if in, ok := seatOf(r, actor); ok {
			out = append(out, in)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Room < out[j].Room })
	return out, nil
}

// waiting keeps the seats with something unread in a live room.
func waiting(list []seatInfo) []seatInfo {
	out := []seatInfo{}
	for _, in := range list {
		if in.Status == "open" && in.Unread > 0 {
			out = append(out, in)
		}
	}
	return out
}

// seatWatcher follows the seat index of some actors and every room they sit in. A notification is only a hint
// to read the durable snapshots again.
type seatWatcher struct {
	w      *fsnotify.Watcher
	s      *store
	actors []string
	rooms  map[string]bool
}

func (s *store) watchSeats(actors []string) (*seatWatcher, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	sw := &seatWatcher{w: w, s: s, actors: actors, rooms: map[string]bool{}}
	for _, a := range actors {
		dir := s.seatDir(a)
		if err = os.MkdirAll(dir, 0700); err == nil {
			err = w.Add(dir)
		}
		if err != nil {
			w.Close()
			return nil, err
		}
	}
	return sw, sw.follow()
}

// follow adds a watch for every room in the index that is not watched yet.
func (sw *seatWatcher) follow() error {
	for _, a := range sw.actors {
		entries, err := os.ReadDir(sw.s.seatDir(a))
		if err != nil {
			return err
		}
		for _, e := range entries {
			id := e.Name()
			if !roomID.MatchString(id) || sw.rooms[id] {
				continue
			}
			if err := sw.w.Add(sw.s.dir(id)); err != nil {
				continue // a room removed by hand
			}
			sw.rooms[id] = true
		}
	}
	return nil
}

func (sw *seatWatcher) Close() error { return sw.w.Close() }

// wait returns after a change to a watched room or seat index, or at the deadline.
func (sw *seatWatcher) wait(ctx context.Context, until time.Time) error {
	t := time.NewTimer(time.Until(until))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return context.DeadlineExceeded
		case e, ok := <-sw.w.Events:
			if !ok {
				return errors.New("seat watcher closed")
			}
			base := filepath.Base(e.Name)
			if roomID.MatchString(base) || base == "room.json" {
				return sw.follow()
			}
		case err, ok := <-sw.w.Errors:
			if !ok {
				return errors.New("seat watcher closed")
			}
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				return sw.follow()
			}
			return err
		}
	}
}

// rooms lists this session's seats. With unreadOnly, only live rooms with unread posts; with a wait, it blocks
// until one has some or the deadline passes, and never moves a cursor.
func (s *store) rooms(ctx context.Context, unreadOnly bool, wait time.Duration) ([]seatInfo, error) {
	pick := func() ([]seatInfo, error) {
		list, err := s.seats(s.actor)
		if err != nil || !unreadOnly {
			return list, err
		}
		return waiting(list), nil
	}
	if wait == 0 || !unreadOnly {
		return pick()
	}
	end := time.Now().Add(wait)
	sw, err := s.watchSeats([]string{s.actor})
	if err != nil {
		return nil, err
	}
	defer sw.Close()
	for {
		list, err := pick()
		if err != nil || len(list) > 0 || !time.Now().Before(end) {
			return list, err
		}
		if err = sw.wait(ctx, end); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return list, err
		}
	}
}

// listen streams, for several participants at once, every seat that has unread posts in a live room: once at the
// start, then whenever such a seat changes (a new post, a cursor that moved but left some unread). It is the wake
// hook for a host that runs its participants' sessions on demand: the host reads with that participant's
// identity (next, history), so the room keeps owning every unread position.
func (s *store) listen(ctx context.Context, participants []string, emit func(seatInfo) error) error {
	actors := make([]string, len(participants))
	who := map[string]string{}
	for i, p := range participants {
		a, err := participantActor(p)
		if err != nil {
			return err
		}
		actors[i] = a
		who[a] = p
	}
	sw, err := s.watchSeats(actors)
	if err != nil {
		return err
	}
	defer sw.Close()
	last := map[string][2]int{}
	for {
		for _, a := range actors {
			list, err := s.seats(a)
			if err != nil {
				return err
			}
			for _, in := range list {
				k := a + "/" + in.Room
				mark := [2]int{in.LastSeq, in.Seen}
				if in.Status != "open" || in.Unread == 0 {
					delete(last, k)
					continue
				}
				if last[k] == mark {
					continue
				}
				last[k] = mark
				in.Participant = who[a]
				if err := emit(in); err != nil {
					return err
				}
			}
		}
		if err := sw.wait(ctx, time.Now().Add(maxLifetime)); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
	}
}
