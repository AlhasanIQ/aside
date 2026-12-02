package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func participantStore(t *testing.T, root, p string) *store {
	t.Helper()
	t.Setenv("ASIDE_HOME", root)
	t.Setenv("ASIDE_PARTICIPANT", p)
	s, err := localStore()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestParticipantIgnoresProviderSession(t *testing.T) {
	root := t.TempDir() + "/store"
	t.Setenv("CLAUDE_CODE_SESSION_ID", "one")
	a := participantStore(t, root, "app-space-a")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "two")
	t.Setenv("T3CODE_THREAD_ID", "thread")
	b := participantStore(t, root, "app-space-a")
	if a.actor != b.actor || b.thread != "" {
		t.Fatalf("one participant, two seats: %s %s %q", a.actor, b.actor, b.thread)
	}
	want, _ := participantActor("app-space-a")
	if a.actor != want {
		t.Fatal("participantActor disagrees with ASIDE_PARTICIPANT")
	}
	// Outside any provider session a bare alias is the same participant.
	os.Unsetenv("ASIDE_PARTICIPANT")
	os.Unsetenv("CLAUDE_CODE_SESSION_ID")
	os.Unsetenv("T3CODE_THREAD_ID")
	t.Setenv("ASIDE_ACTOR", "app-space-a")
	c, err := localStore()
	if err != nil || c.actor != a.actor {
		t.Fatalf("alias and participant differ: %v", err)
	}
	t.Setenv("ASIDE_PARTICIPANT", "bad name")
	if _, err := localStore(); err == nil {
		t.Fatal("accepted an invalid participant")
	}
}

func TestAddressedPostsAndSeatIndex(t *testing.T) {
	root := t.TempDir() + "/store"
	a := participantStore(t, root, "space-a")
	b := participantStore(t, root, "space-b")
	c := participantStore(t, root, "space-c")
	r, err := a.createAs("provisioning asks design", 20, time.Hour, false, "provisioning")
	if err != nil {
		t.Fatal(err)
	}
	if r.Members[0].Name != "provisioning" || r.Events[0].From != "provisioning" {
		t.Fatalf("opener name: %#v", r.Members[0])
	}
	if _, err = b.join(r.ID, "design"); err != nil {
		t.Fatal(err)
	}
	if _, err = c.join(r.ID, "spending"); err != nil {
		t.Fatal(err)
	}
	if _, err = a.postTo(r.ID, "say", "who owns HA?", "", 0, []string{"nobody"}); err == nil {
		t.Fatal("addressed a non-member")
	}
	if _, err = a.postTo(r.ID, "say", "who owns HA?", "", 0, []string{"provisioning"}); err == nil {
		t.Fatal("addressed the sender")
	}
	q, err := a.postTo(r.ID, "say", "who owns HA?", "q1", 0, []string{"DESIGN"})
	if err != nil || len(q.To) != 1 || q.To[0] != "design" {
		t.Fatalf("address: %#v %v", q, err)
	}
	if again, err := a.postTo(r.ID, "say", "who owns HA?", "q1", 0, []string{"design"}); err != nil || again.Seq != q.Seq {
		t.Fatalf("retry: %#v %v", again, err)
	}
	if _, err := a.postTo(r.ID, "say", "who owns HA?", "q1", 0, []string{"spending"}); err == nil {
		t.Fatal("retry key reused for another address")
	}
	seatsB, err := b.seats(b.actor)
	if err != nil || len(seatsB) != 1 || seatsB[0].Unread != 1 || seatsB[0].Addressed != 1 || seatsB[0].Name != "design" {
		t.Fatalf("design seat: %#v %v", seatsB, err)
	}
	seatsC, _ := c.seats(c.actor)
	if len(seatsC) != 1 || seatsC[0].Unread != 1 || seatsC[0].Addressed != 0 {
		t.Fatalf("spending seat: %#v", seatsC)
	}
	// Peeking never moves a cursor; reading does.
	list, err := b.rooms(context.Background(), true, 0)
	if err != nil || len(list) != 1 {
		t.Fatalf("rooms: %#v %v", list, err)
	}
	batch, _, err := b.inbox(r.ID, false)
	if err != nil || len(batch.Events) != 1 || batch.Events[0].To[0] != "design" {
		t.Fatalf("inbox: %#v %v", batch, err)
	}
	if list, _ = b.rooms(context.Background(), true, 0); len(list) != 0 {
		t.Fatalf("still unread after reading: %#v", list)
	}
	var sb strings.Builder
	if err := writeEvent(&sb, q); err != nil || !strings.Contains(sb.String(), "→ design") {
		t.Fatalf("display: %q", sb.String())
	}
}

func TestRoomsWaitWakesOnNewSeatAndPost(t *testing.T) {
	root := t.TempDir() + "/store"
	a := participantStore(t, root, "space-a")
	b := participantStore(t, root, "space-b")
	done := make(chan []seatInfo, 1)
	go func() {
		list, err := b.rooms(context.Background(), true, 10*time.Second)
		if err != nil {
			t.Error(err)
		}
		done <- list
	}()
	time.Sleep(100 * time.Millisecond)
	r, err := a.createAs("question", 10, time.Hour, false, "a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.join(r.ID, "b"); err != nil { // a new seat: the waiter starts following this room
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, err = a.postTo(r.ID, "say", "ping", "", 0, []string{"b"}); err != nil {
		t.Fatal(err)
	}
	select {
	case list := <-done:
		if len(list) != 1 || list[0].Room != r.ID || list[0].Addressed != 1 {
			t.Fatalf("woke with %#v", list)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter never woke")
	}
}

func TestListenStreamsEachParticipantOnce(t *testing.T) {
	root := t.TempDir() + "/store"
	a := participantStore(t, root, "space-a")
	b := participantStore(t, root, "space-b")
	host := participantStore(t, root, "host-process")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan seatInfo, 16)
	go func() {
		err := host.listen(ctx, []string{"space-a", "space-b"}, func(in seatInfo) error { got <- in; return nil })
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	time.Sleep(100 * time.Millisecond)
	r, err := a.createAs("exchange", 10, time.Hour, false, "a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.join(r.ID, "b"); err != nil {
		t.Fatal(err)
	}
	q, err := a.postTo(r.ID, "say", "question", "", 0, []string{"b"})
	if err != nil {
		t.Fatal(err)
	}
	next := func() seatInfo {
		select {
		case in := <-got:
			return in
		case <-time.After(5 * time.Second):
			t.Fatal("no event")
		}
		return seatInfo{}
	}
	in := next()
	if in.Participant != "space-b" || in.Unread != 1 || in.LastSeq != q.Seq {
		t.Fatalf("first: %#v", in)
	}
	// b reads its inbox (the host acting for it) and answers; now a has something unread.
	if _, _, err = b.inbox(r.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err = b.postTo(r.ID, "say", "answer", "", q.Seq, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	in = next()
	for in.Participant == "space-b" { // a change notification may repeat b's state before a's
		in = next()
	}
	if in.Participant != "space-a" || in.Unread != 1 {
		t.Fatalf("answer: %#v", in)
	}
	select {
	case extra := <-got:
		if extra.Participant == "space-a" {
			t.Fatalf("repeated an unchanged seat: %#v", extra)
		}
	case <-time.After(300 * time.Millisecond):
	}
}
