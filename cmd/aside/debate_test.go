package main

import (
	"context"
	"testing"
	"time"
)

func TestBlindOpeningsRevealTogether(t *testing.T) {
	host, a, _ := seats(t, 20)
	r, err := host.create("which rule matches?", 6, time.Minute, true)
	if err != nil {
		t.Fatal(err)
	}
	b := &store{root: host.root, actor: "second-peer"}
	if _, err = a.join(r.ID, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err = host.submitOpening(r.ID, "influence"); err == nil {
		t.Fatal("host occupied a peer opening")
	}
	if _, err = a.submitOpening(r.ID, "alpha check"); err != nil {
		t.Fatal(err)
	}
	if _, err = a.submitOpening(r.ID, "alpha check"); err != nil {
		t.Fatal(err)
	}
	if _, err = a.submitOpening(r.ID, "revised"); err == nil {
		t.Fatal("opening was mutable")
	}
	r, err = b.join(r.ID, "b")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range r.Events {
		if e.Text == "alpha check" {
			t.Fatal("late join leaked the opening")
		}
	}
	for _, kind := range []string{"say", "ready", "done"} {
		if _, err := b.post(r.ID, kind, "spoiler", "", 0); err == nil {
			t.Fatalf("blind phase allowed %s", kind)
		}
	}
	before, err := b.next(context.Background(), r.ID, 0, false)
	if err != nil || len(before.Events) != 0 {
		t.Fatalf("leaked inbox: %#v %v", before, err)
	}
	third := &store{root: host.root, actor: "third"}
	if _, err := third.join(r.ID, "third"); err == nil {
		t.Fatal("extra peer in blind round")
	}
	r, err = b.submitOpening(r.ID, "beta check")
	if err != nil || r.Phase != "discussion" || r.Posts != 2 {
		t.Fatalf("reveal: %#v %v", r, err)
	}
	if _, err := b.submitOpening(r.ID, "beta check"); err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		seat *store
		want string
	}{{a, "beta check"}, {b, "alpha check"}} {
		got, err := x.seat.next(context.Background(), r.ID, 0, false)
		if err != nil || len(got.Events) != 1 || got.Events[0].Kind != "opening" || got.Events[0].Text != x.want {
			t.Fatalf("reveal inbox: %#v %v", got, err)
		}
	}
	if _, err := a.post(r.ID, "say", "test the edge case", "", len(r.Events)); err != nil {
		t.Fatal(err)
	}
}

func TestAbandonedRoundKeepsOpeningOutOfHistory(t *testing.T) {
	host, a, _ := seats(t, 5)
	r, err := host.create("review", 5, time.Minute, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.join(r.ID, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err = a.submitOpening(r.ID, "first answer"); err != nil {
		t.Fatal(err)
	}
	closed, err := host.closeRoom(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := closed.ownOpening(a.actor); got != "first answer" || err != nil {
		t.Fatalf("author recovery: %q %v", got, err)
	}
	if got, err := closed.ownOpening(host.actor); err == nil || got != "" {
		t.Fatalf("host read sealed opening: %q %v", got, err)
	}
	for _, e := range closed.Events {
		if e.Kind == "opening" || e.Text == "first answer" {
			t.Fatal("partial opening published")
		}
	}
}
