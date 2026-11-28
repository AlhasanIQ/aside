package main

import "errors"

// submitOpening holds one immutable opening per peer outside the public journal.
// The second submission publishes both in one locked snapshot.
func (s *store) submitOpening(id, text string) (*room, error) {
	if err := validText(text); err != nil {
		return nil, err
	}
	return s.edit(id, func(r *room) (bool, error) {
		if err := r.active(); err != nil {
			return false, err
		}
		m := r.person(s.actor)
		if m == nil || m.ID == r.Owner {
			return false, errors.New("submit from a joined peer seat")
		}
		if r.Phase == "discussion" {
			for _, e := range r.Events {
				if e.Kind == "opening" && e.From == m.Name && e.Text == text {
					return false, nil
				}
			}
			return false, errors.New("both openings are already final")
		}
		if r.Phase != "blind" {
			return false, errors.New("submit requires a debate room")
		}
		if m.Opening != "" {
			if m.Opening == text {
				return false, nil
			}
			return false, errors.New("your opening is already recorded")
		}
		m.Opening = text
		if len(r.Members) == 3 && r.Members[1].Opening != "" && r.Members[2].Opening != "" {
			for i := 1; i <= 2; i++ {
				peer := &r.Members[i]
				r.add(peer.Name, "opening", peer.Opening, "", 0)
				peer.Opening = ""
			}
			r.Posts += 2
			r.Phase = "discussion"
		}
		return true, nil
	})
}

// ownOpening returns only the caller's submission, including in an incomplete round.
func (r *room) ownOpening(actor string) (string, error) {
	if m := r.person(actor); m != nil {
		if m.Opening != "" {
			return m.Opening, nil
		}
		for _, e := range r.Events {
			if e.Kind == "opening" && e.From == m.Name {
				return e.Text, nil
			}
		}
	}
	return "", errors.New("this seat has no recorded opening in this room")
}
