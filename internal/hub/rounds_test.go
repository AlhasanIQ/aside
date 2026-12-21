package hub

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// answer reads a seat's inbox, as an agent does to learn the question, then submits.
func answer(t *testing.T, h *Hub, room, seat, text string) *View {
	t.Helper()
	read(t, h, room, seat)
	return do(t, h, Request{Op: "submit", Actor: who(seat), Room: room, Text: text}).Room
}

func debate(t *testing.T) (*Hub, string) {
	t.Helper()
	h := newHub(t)
	room := do(t, h, Request{Op: "open", Actor: who("host"), Text: "what is the root cause?", Peers: 2}).Room.Room
	return h, room
}

func TestSealedAnswersRevealTogether(t *testing.T) {
	h, room := debate(t)
	do(t, h, Request{Op: "join", Actor: who("a"), Room: room, Name: "a"})
	// One peer may answer before the other has even joined.
	v := do(t, h, Request{Op: "submit", Actor: who("a"), Room: room, Text: "A: the cursor"}).Room
	if v.Phase != "blind" || v.OpenSeats != 1 {
		t.Fatalf("after the first answer: %+v", v)
	}
	do(t, h, Request{Op: "join", Actor: who("b"), Room: room, Name: "b"})
	refuse(t, h, Denied, Request{Op: "join", Actor: who("c"), Room: room, Name: "c"})
	refuse(t, h, Denied, Request{Op: "post", Actor: who("a"), Room: room, Text: "a leak"})
	refuse(t, h, Denied, Request{Op: "post", Actor: who("b"), Room: room, Kind: "done", Text: "a leak"})
	refuse(t, h, Denied, Request{Op: "submit", Actor: who("host"), Room: room, Text: "the host does not answer"})
	// Nothing sealed is readable by anyone else, by any route.
	if b := read(t, h, room, "b"); len(b.Events) != 0 {
		t.Fatalf("b read during the blind phase: %+v", b)
	}
	for _, e := range do(t, h, Request{Op: "history", Room: room, Actor: who("b")}).Events {
		if strings.Contains(e.Text, "cursor") {
			t.Fatal("a sealed answer is in the transcript")
		}
	}
	refuse(t, h, NotFound, Request{Op: "submit", Actor: who("b"), Room: room, Show: true})
	if text := do(t, h, Request{Op: "submit", Actor: who("a"), Room: room, Show: true}).Text; text != "A: the cursor" {
		t.Fatalf("own answer: %q", text)
	}
	// The answer is immutable, and repeating it is safe.
	do(t, h, Request{Op: "submit", Actor: who("a"), Room: room, Text: "A: the cursor"})
	refuse(t, h, Conflict, Request{Op: "submit", Actor: who("a"), Room: room, Text: "A: changed my mind"})

	v = do(t, h, Request{Op: "submit", Actor: who("b"), Room: room, Text: "B: the lock"}).Room
	if v.Phase != "discussion" || v.Posts != 2 {
		t.Fatalf("after the last answer: %+v", v)
	}
	if b := read(t, h, room, "host"); texts(b.Events) != "A: the cursor|B: the lock" || b.Events[0].Kind != "answer" {
		t.Fatalf("the host did not get both answers: %+v", b)
	}
	if b := read(t, h, room, "a"); texts(b.Events) != "B: the lock" {
		t.Fatalf("a should read only the other answer: %+v", b)
	}
	do(t, h, Request{Op: "submit", Actor: who("b"), Room: room, Text: "B: the lock"}) // a late retry
	refuse(t, h, Conflict, Request{Op: "submit", Actor: who("b"), Room: room, Text: "B: revised"})
	say(t, h, room, "a", "discussion is open")
	do(t, h, Request{Op: "join", Actor: who("c"), Room: room, Name: "c"})
}

func TestAbandonedRoundStaysSealed(t *testing.T) {
	h, room := debate(t)
	do(t, h, Request{Op: "join", Actor: who("a"), Room: room, Name: "a"})
	do(t, h, Request{Op: "join", Actor: who("b"), Room: room, Name: "b"})
	do(t, h, Request{Op: "submit", Actor: who("a"), Room: room, Text: "A alone"})
	v := do(t, h, Request{Op: "close", Actor: who("host"), Room: room}).Room
	if v.Phase != "incomplete" || v.Status != "closed" {
		t.Fatalf("closed mid-round: %+v", v)
	}
	for _, e := range do(t, h, Request{Op: "history", Room: room, Actor: who("host")}).Events {
		if e.Kind == "answer" {
			t.Fatal("closing published a lone answer")
		}
	}
	if text := do(t, h, Request{Op: "submit", Actor: who("a"), Room: room, Show: true}).Text; text != "A alone" {
		t.Fatalf("the author lost its own answer: %q", text)
	}
	refuse(t, h, Gone, Request{Op: "submit", Actor: who("b"), Room: room, Text: "too late"})
}

func TestRoundInARunningRoom(t *testing.T) {
	h, room := pair(t, 20)
	do(t, h, Request{Op: "join", Actor: who("carol"), Room: room, Name: "carol"})
	do(t, h, Request{Op: "join", Actor: who("dave"), Room: room, Name: "dave"})
	refuse(t, h, Denied, Request{Op: "round", Actor: who("peer"), Room: room, Text: "not the opener"})
	refuse(t, h, Invalid, Request{Op: "round", Actor: who("host"), Room: room, Text: "one seat", To: []string{"peer"}})
	v := do(t, h, Request{Op: "round", Actor: who("host"), Room: room, Text: "ship it?", To: []string{"peer", "carol"}}).Room
	if v.Phase != "blind" || strings.Join(v.Pending, ",") != "peer,carol" {
		t.Fatalf("round: %+v", v)
	}
	refuse(t, h, Conflict, Request{Op: "round", Actor: who("host"), Room: room, Text: "a second round"})
	say(t, h, room, "dave", "seats outside the round can still talk")
	refuse(t, h, Denied, Request{Op: "post", Actor: who("dave"), Room: room, Text: "psst", To: []string{"peer"}, Private: true})
	refuse(t, h, Denied, Request{Op: "submit", Actor: who("dave"), Room: room, Text: "not asked"})
	// An answer is to a question its author has read.
	refuse(t, h, Conflict, Request{Op: "submit", Actor: who("peer"), Room: room, Text: "yes"})
	answer(t, h, room, "peer", "yes")
	// A seat that leaves without answering stops holding the round.
	do(t, h, Request{Op: "post", Actor: who("carol"), Room: room, Kind: "done"})
	v = do(t, h, Request{Op: "status", Room: room}).Room
	if v.Phase != "discussion" {
		t.Fatalf("the round is still waiting for a seat that left: %+v", v)
	}
	if b := read(t, h, room, "dave"); !strings.HasSuffix(texts(b.Events), "ship it?||yes") {
		t.Fatalf("dave should see the question, carol leaving and the answer: %q", texts(b.Events))
	}
	read(t, h, room, "peer")
	// The opener can end a stalled round with what it has.
	do(t, h, Request{Op: "round", Actor: who("host"), Room: room, Text: "second question", To: []string{"peer", "dave"}})
	answer(t, h, room, "dave", "dave's view")
	refuse(t, h, Denied, Request{Op: "reveal", Actor: who("dave"), Room: room})
	do(t, h, Request{Op: "reveal", Actor: who("host"), Room: room})
	refuse(t, h, Gone, Request{Op: "submit", Actor: who("peer"), Room: room, Text: "after the reveal"})
	if b := read(t, h, room, "peer"); texts(b.Events) != "second question|dave's view" {
		t.Fatalf("forced reveal: %q", texts(b.Events))
	}
}

func TestBoardKeepsRecentPostsAndSeats(t *testing.T) {
	h := newHub(t)
	refuse(t, h, Invalid, Request{Op: "open", Actor: who("p"), Board: "r-looks-like-a-room", Text: "x"})
	refuse(t, h, Invalid, Request{Op: "open", Actor: who("p"), Board: "Team", Text: "x"})
	v := do(t, h, Request{Op: "open", Actor: who("p"), Board: "team", Name: "planner", Text: "handoff notes", Limit: 10}).Room
	if !v.Board || !v.Expires.IsZero() || v.Room != "team" {
		t.Fatalf("board: %+v", v)
	}
	refuse(t, h, Conflict, Request{Op: "open", Actor: who("q"), Board: "team", Text: "taken"})
	for i := 1; i <= 45; i++ {
		say(t, h, "team", "p", fmt.Sprintf("note %d", i))
	}
	// The journal is bounded, and sequence numbers never restart.
	all := do(t, h, Request{Op: "history", Room: "team"}).Events
	if len(all) < 10 || len(all) > 20 || all[len(all)-1].Seq != 46 || all[len(all)-1].Text != "note 45" {
		t.Fatalf("after rotation: %d events, last %+v", len(all), all[len(all)-1])
	}
	// A new seat starts with the recent posts, not the whole board.
	res := do(t, h, Request{Op: "join", Actor: who("w"), Room: "team", Name: "worker"})
	if n := len(res.Inbox.Events) + res.Inbox.More; n == 0 || n > boardCatchUp {
		t.Fatalf("catch-up of %d posts", n)
	}
	// A cursor from before a rotation still reads exactly the posts after it.
	for i := 46; i <= 70; i++ {
		say(t, h, "team", "p", fmt.Sprintf("note %d", i))
	}
	b := read(t, h, "team", "w")
	if len(b.Events) == 0 || b.Events[len(b.Events)-1].Text != "note 70" {
		t.Fatalf("read across a rotation: %+v", b.Events)
	}
	// A seat that left a board can come back; boards have no budget.
	do(t, h, Request{Op: "post", Actor: who("w"), Room: "team", Kind: "done"})
	if !do(t, h, Request{Op: "join", Actor: who("w"), Room: "team", Name: "worker"}).Resumed {
		t.Fatal("a board seat could not come back")
	}
	say(t, h, "team", "w", "back again")
	if list := do(t, h, Request{Op: "boards"}).Rooms; len(list) != 1 || list[0].Room != "team" || list[0].Seats != 2 || len(list[0].Members) != 0 {
		t.Fatalf("boards: %+v", list)
	}
}

func TestSeatIndexAndAddressedCounts(t *testing.T) {
	h := newHub(t)
	one := do(t, h, Request{Op: "open", Actor: who("coo"), Text: "first", Name: "coo"}).Room.Room
	two := do(t, h, Request{Op: "open", Actor: who("host"), Text: "second"}).Room.Room
	do(t, h, Request{Op: "join", Actor: who("coo"), Room: two, Name: "coo"})
	do(t, h, Request{Op: "join", Actor: who("dev"), Room: two, Name: "dev"})
	do(t, h, Request{Op: "join", Actor: who("dev"), Room: one, Name: "dev"})
	say(t, h, two, "host", "for everyone")
	do(t, h, Request{Op: "post", Actor: who("host"), Room: two, Text: "for dev", To: []string{"dev"}})
	list := do(t, h, Request{Op: "seats", Actors: []string{who("coo")}, Labels: []string{"coo"}}).Seats
	if len(list) != 2 {
		t.Fatalf("seats: %+v", list)
	}
	for _, s := range list {
		if s.Participant != "coo" || s.Name != "coo" {
			t.Fatalf("seat: %+v", s)
		}
		if s.Room == two && (s.Unread != 2 || s.Addressed != 1 || s.Seen != 2 || s.LastSeq != 5) {
			t.Fatalf("counts in the second room: %+v", s)
		}
	}
	unread := do(t, h, Request{Op: "seats", Actors: []string{who("coo")}, Unread: true}).Seats
	if len(unread) != 1 || unread[0].Room != two {
		t.Fatalf("unread seats: %+v", unread)
	}
	// Listing never moves a cursor.
	if b := read(t, h, two, "coo"); len(b.Events) != 2 {
		t.Fatalf("listing consumed posts: %+v", b)
	}
}

func TestSeatsWaitWakesOnANewSeatAndAPost(t *testing.T) {
	h := newHub(t)
	got := make(chan []Seat, 1)
	go func() {
		res, err := h.Do(context.Background(), &Request{Op: "seats", Actors: []string{who("coo")}, Unread: true, WaitMS: 5000})
		if err != nil {
			t.Error(err)
		}
		got <- res.Seats
	}()
	time.Sleep(50 * time.Millisecond)
	// The room does not exist when the wait starts: the seat index announces it.
	room := do(t, h, Request{Op: "open", Actor: who("host"), Text: "later"}).Room.Room
	do(t, h, Request{Op: "join", Actor: who("coo"), Room: room, Name: "coo"})
	say(t, h, room, "host", "wake up")
	select {
	case list := <-got:
		if len(list) != 1 || list[0].Unread != 1 {
			t.Fatalf("woke with %+v", list)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a post in a room joined after the wait began did not wake it")
	}
	began := time.Now()
	read(t, h, room, "coo")
	if list := do(t, h, Request{Op: "seats", Actors: []string{who("coo")}, Unread: true, WaitMS: 60}).Seats; len(list) != 0 || time.Since(began) > 2*time.Second {
		t.Fatalf("an idle wait returned %+v", list)
	}
}

func TestListenEmitsEachChangeOnce(t *testing.T) {
	h, room := pair(t, 20)
	got := listening(t, h, &Request{Op: "listen", Actors: []string{who("peer"), who("host")}, Labels: []string{"peer", "host"}})
	expect := func(what string, check func(Seat) bool) {
		t.Helper()
		select {
		case s := <-got:
			if !check(s) {
				t.Fatalf("%s: %+v", what, s)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: nothing emitted", what)
		}
	}
	say(t, h, room, "host", "one")
	expect("first post", func(s Seat) bool { return s.Participant == "peer" && s.Unread == 1 && s.LastSeq == 3 })
	say(t, h, room, "host", "two")
	expect("second post", func(s Seat) bool { return s.Participant == "peer" && s.Unread == 2 })
	read(t, h, room, "peer")
	say(t, h, room, "peer", "reply")
	expect("reply", func(s Seat) bool { return s.Participant == "host" && s.Unread == 1 })
	select {
	case s := <-got:
		t.Fatalf("an unchanged seat was emitted again: %+v", s)
	case <-time.After(150 * time.Millisecond):
	}
	if err := h.Stream(context.Background(), &Request{Op: "listen"}, nil); code(err) != Invalid {
		t.Fatalf("listen without participants: %v", err)
	}
}
