package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
)

type batch struct {
	Room   string  `json:"room"`
	Status string  `json:"status"`
	Events []event `json:"events"`
}

func (s *store) inbox(id string, holdPeerResults bool) (batch, *room, error) {
	b := batch{Room: id, Events: []event{}, Status: "waiting"}
	r, err := s.edit(id, func(r *room) (bool, error) {
		m := r.person(s.actor)
		if m == nil {
			return false, errors.New("join before reading your inbox")
		}
		var hasPost bool
		for _, e := range r.Events[m.Seen:] {
			if e.From != m.Name && (e.Kind == "say" || e.Kind == "opening" || e.Kind == "ready" || e.Kind == "done") {
				b.Events = append(b.Events, e)
				hasPost = hasPost || e.Kind == "say" || e.Kind == "opening"
			}
		}
		switch {
		case r.Closed:
			b.Status = "closed"
		case !time.Now().Before(r.Expires):
			b.Status = "expired"
		case holdPeerResults && !hasPost && len(b.Events) > 0:
			// Keep peer conclusions unread until a question, close, or the wait limit.
			b.Events = b.Events[:0]
			return false, nil
		case len(b.Events) > 0:
			b.Status = "messages"
		}
		changed := m.Seen != len(r.Events)
		m.Seen = len(r.Events)
		return changed, nil
	})
	if err != nil {
		return b, nil, err
	}
	return b, r, nil
}

// Subscribe before reading the durable snapshot. A notification is only a hint to read again.
func (s *store) subscribe(id string) (*fsnotify.Watcher, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	if err = w.Add(s.dir(id)); err != nil {
		w.Close()
		return nil, err
	}
	return w, nil
}
func waitChange(ctx context.Context, w *fsnotify.Watcher, until time.Time) error {
	t := time.NewTimer(time.Until(until))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return context.DeadlineExceeded
		case e, ok := <-w.Events:
			if !ok {
				return errors.New("room watcher closed")
			}
			if filepath.Base(e.Name) == "room.json" {
				return nil
			}
		case err, ok := <-w.Errors:
			if !ok {
				return errors.New("room watcher closed")
			}
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				return nil
			}
			return err
		}
	}
}
func (s *store) next(ctx context.Context, id string, wait time.Duration, holdPeerResults bool) (batch, error) {
	if wait == 0 {
		b, _, err := s.inbox(id, false)
		if b.Status == "waiting" {
			b.Status = "timeout"
		}
		return b, err
	}
	end := time.Now().Add(wait)
	w, err := s.subscribe(id)
	if err != nil {
		return batch{}, err
	}
	defer w.Close()
	for {
		b, r, err := s.inbox(id, holdPeerResults && time.Now().Before(end))
		if err != nil || b.Status != "waiting" {
			return b, err
		}
		if !time.Now().Before(end) {
			b.Status = "timeout"
			return b, nil
		}
		if r.Expires.Before(end) {
			end = r.Expires
		}
		if err = waitChange(ctx, w, end); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return b, err
		}
	}
}
func (s *store) watch(ctx context.Context, id string, after int, emit func(event) error) error {
	w, err := s.subscribe(id)
	if err != nil {
		return err
	}
	defer w.Close()
	for {
		r, err := s.load(id)
		if err != nil {
			return err
		}
		if after > len(r.Events) {
			return fmt.Errorf("cursor %d is beyond the last event", after)
		}
		for _, e := range r.Events[after:] {
			if err = emit(e); err != nil {
				return err
			}
			after = e.Seq
		}
		if r.active() != nil {
			return nil
		}
		if err = waitChange(ctx, w, r.Expires); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
	}
}
