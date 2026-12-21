package hub

import (
	"slices"
	"strings"
)

// A sealed round asks several seats the same question and publishes their
// answers together. It is how a blind debate opens, and also a vote, an
// independent estimate or a second opinion taken mid-conversation.

// reveal ends a complete round, or with force an incomplete one, and returns
// the answers to publish. revealed is false when the round stays sealed.
func (r *room) reveal(force bool) (answers []*Event, revealed bool) {
	rd := r.Round
	if rd == nil || !rd.Open {
		return nil, false
	}
	if !force {
		if len(rd.Of) < rd.Need {
			return nil, false
		}
		for _, n := range rd.Of {
			if _, ok := rd.Sealed[n]; !ok {
				return nil, false
			}
		}
	}
	rd.Open = false
	for _, n := range rd.Of {
		if text, ok := rd.Sealed[n]; ok {
			answers = append(answers, &Event{From: n, Kind: "answer", Text: text, ReplyTo: rd.Seq})
		}
	}
	return answers, true
}

// startRound opens a sealed round among the named seats, or every other active seat.
func (h *Hub) startRound(actor string, q *Request) (*View, error) {
	if err := checkText(q.Text); err != nil {
		return nil, err
	}
	if err := checkKey(q.Key); err != nil {
		return nil, err
	}
	r, hd, err := h.edit(q.Room, func(r *room, hd *head, t *tx) (bool, error) {
		if err := r.active(); err != nil {
			return false, err
		}
		m := r.member(actor)
		if m == nil || actor != r.Owner {
			return false, fail(Denied, "only the seat that opened %s can start a sealed round", r.ID)
		}
		if r.applied(actor, "round", q.Key) {
			return false, nil // a retry of the request that started the round
		}
		if r.Round != nil && r.Round.Open {
			return false, fail(Conflict, "a sealed round is already open in %s; publish what it has with aside reveal", r.ID)
		}
		of, err := r.addressees(m.Name, q.To)
		if err != nil {
			return false, err
		}
		if len(q.To) == 0 {
			for _, x := range r.Members {
				if x.ID != actor && !x.Done {
					of = append(of, x.Name)
				}
			}
		}
		for _, n := range of {
			if x := r.memberNamed(n); x != nil && x.Done {
				return false, fail(Gone, "seat %s has finished and cannot answer", n)
			}
		}
		if len(of) < 2 {
			return false, fail(Invalid, "a sealed round needs at least two answering seats")
		}
		if !r.Board && hd.Posts+1+len(of) > r.Limit {
			return false, fail(Limit, "%s has %d of %d posts left, too few for a question and %d answers", r.ID, r.Limit-hd.Posts, r.Limit, len(of))
		}
		if r.Board && 1+len(of) > r.Limit {
			return false, fail(Limit, "board %s keeps %d posts, too few for a question and %d answers", r.ID, r.Limit, len(of))
		}
		ask := &Event{From: m.Name, Kind: "round", Text: q.Text, To: of}
		t.add(ask)
		r.Round = &round{Seq: ask.Seq, Need: len(of), Of: of, Sealed: map[string]string{}, Open: true}
		h.touch(r.ID, m.Name)
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return h.view(r, hd, actor)
}

func (r *room) memberNamed(name string) *member {
	for i := range r.Members {
		if strings.EqualFold(r.Members[i].Name, name) {
			return &r.Members[i]
		}
	}
	return nil
}

// submit records the caller's sealed answer. The last answer publishes them all in one append.
func (h *Hub) submit(actor string, q *Request) (*View, error) {
	if err := checkText(q.Text); err != nil {
		return nil, err
	}
	if err := checkKey(q.Key); err != nil {
		return nil, err
	}
	r, hd, err := h.edit(q.Room, func(r *room, hd *head, t *tx) (bool, error) {
		m := r.member(actor)
		if m == nil {
			return false, fail(Denied, "no seat in %s for this caller; join with: aside join %s NAME", r.ID, r.ID)
		}
		if q.Born != 0 && q.Born != r.Created.UnixMilli() {
			return false, fail(Gone, "%s is not the room this answer was written for: it was removed and created again", r.ID)
		}
		if r.applied(actor, "submit", q.Key) {
			return false, nil // a retry of a request that was recorded, even if a later round has begun
		}
		rd := r.Round
		if rd == nil {
			return false, fail(Invalid, "%s has no sealed round; post with aside say", r.ID)
		}
		if q.Round != 0 && q.Round != rd.Seq {
			if rd.Open {
				return false, fail(Gone, "the sealed round at #%d has ended, and another began at #%d: read its question with aside next", q.Round, rd.Seq)
			}
			return false, fail(Gone, "the sealed round at #%d has ended; post with aside say", q.Round)
		}
		if !slices.Contains(rd.Of, m.Name) {
			return false, fail(Denied, "seat %s is not answering this round", m.Name)
		}
		if prior, ok := rd.Sealed[m.Name]; ok {
			if prior == q.Text {
				return q.Key != "", nil // a retry of the recorded answer; its key is remembered too
			}
			return false, fail(Conflict, "your answer is already recorded and cannot change; read it with aside submit --show")
		}
		if !rd.Open {
			return false, fail(Gone, "this round was revealed without your answer; post with aside say")
		}
		if err := r.active(); err != nil {
			return false, err
		}
		// An answer belongs to the question its author has read. A command repeated after its
		// round ended must not land in the next one.
		if h.loadCursor(r.ID, m.Name).Seen.Seq < rd.Seq {
			return false, fail(Conflict, "a sealed round started at #%d and this seat has not read its question: run aside next, then submit your answer to it", rd.Seq)
		}
		rd.Sealed[m.Name] = q.Text
		answers, _ := r.reveal(false)
		t.add(answers...)
		h.touch(r.ID, m.Name)
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return h.view(r, hd, actor)
}

// forceReveal lets the opener end a round that a missing seat is holding up.
func (h *Hub) forceReveal(actor string, q *Request) (*View, error) {
	if err := checkKey(q.Key); err != nil {
		return nil, err
	}
	r, hd, err := h.edit(q.Room, func(r *room, hd *head, t *tx) (bool, error) {
		if r.member(actor) == nil || actor != r.Owner {
			return false, fail(Denied, "only the seat that opened %s can reveal a round early", r.ID)
		}
		if q.Born != 0 && q.Born != r.Created.UnixMilli() {
			return false, fail(Gone, "%s is not the room this reveal was meant for: it was removed and created again", r.ID)
		}
		if r.applied(actor, "reveal", q.Key) {
			return false, nil // a retry of a reveal that was made
		}
		if q.Round != 0 && r.Round != nil && q.Round < r.Round.Seq {
			return false, nil // the round this was for is over; the one begun since stays sealed
		}
		if r.Round == nil || !r.Round.Open || (q.Round != 0 && q.Round != r.Round.Seq) {
			return false, fail(Invalid, "%s has no sealed round to reveal", r.ID)
		}
		if r.active() != nil {
			// What was sealed when the room ended stays sealed: its authors did not agree to more.
			return false, fail(Gone, "%s ended with its round incomplete, so its answers stay sealed; each author can read its own with aside submit --show", r.ID)
		}
		answers, _ := r.reveal(true)
		t.add(answers...)
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return h.view(r, hd, actor)
}

// own returns only the caller's answer, including from a round that never completed.
func (h *Hub) own(actor, id string) (string, error) {
	r, err := h.settled(id)
	if err != nil {
		return "", err
	}
	if m := r.member(actor); m != nil && r.Round != nil {
		if text, ok := r.Round.Sealed[m.Name]; ok {
			return text, nil
		}
	}
	return "", fail(NotFound, "this seat has no recorded answer in %s", id)
}
