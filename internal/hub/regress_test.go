package hub

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// A post that should wake a seat does so even when a full batch of other posts precedes it.
func TestWakeIsNotHiddenBehindAFullBatch(t *testing.T) {
	h, room := pair(t, 500)
	do(t, h, Request{Op: "join", Actor: who("carol"), Room: room, Name: "carol"})
	read(t, h, room, "peer")
	for i := range batchEvents + 6 {
		do(t, h, Request{Op: "post", Actor: who("host"), Room: room, Text: fmt.Sprintf("for carol %d", i), To: []string{"carol"}})
	}
	do(t, h, Request{Op: "post", Actor: who("host"), Room: room, Text: "for peer", To: []string{"peer"}})
	began := time.Now()
	b := do(t, h, Request{Op: "read", Actor: who("peer"), Room: room, WaitMS: 3000, Direct: true}).Inbox
	if b.Status != "messages" || time.Since(began) > time.Second || len(b.Events) != batchEvents || b.More != 7 {
		t.Fatalf("direct wait: %s after %s with %d events and %d more", b.Status, time.Since(began), len(b.Events), b.More)
	}
	// The same for a seat that is ready: conclusions fill the batch, a question lies beyond it.
	for b := read(t, h, room, "carol"); b.More > 0; b = read(t, h, room, "carol") {
	}
	for range 3 {
		do(t, h, Request{Op: "post", Actor: who("peer"), Room: room, Kind: "ready", Text: strings.Repeat("r", 6000)})
	}
	say(t, h, room, "peer", "a question")
	began = time.Now()
	b = do(t, h, Request{Op: "read", Actor: who("carol"), Room: room, WaitMS: 3000, Hold: true}).Inbox
	if b.Status != "messages" || time.Since(began) > time.Second || len(b.Events) != 2 || b.More != 2 {
		t.Fatalf("ready wait: %s after %s, %d events and %d more", b.Status, time.Since(began), len(b.Events), b.More)
	}
}

// listening runs a listen stream for the length of the test and stops it before the state directory is removed.
func listening(t *testing.T, h *Hub, q *Request) chan Seat {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	got, stopped := make(chan Seat, 64), make(chan struct{})
	go func() {
		defer close(stopped)
		h.Stream(ctx, q, func(v any) error { got <- v.(Seat); return nil })
	}()
	t.Cleanup(func() { cancel(); <-stopped })
	return got
}

// A host keeps hearing about a participant after every room it sat in was pruned.
func TestListenSurvivesAPrune(t *testing.T) {
	h, room := pair(t, 20)
	got := listening(t, h, &Request{Op: "listen", Actors: []string{who("peer")}})
	say(t, h, room, "host", "first")
	select {
	case <-got:
	case <-time.After(3 * time.Second):
		t.Fatal("no wake before the prune")
	}
	do(t, h, Request{Op: "close", Actor: who("host"), Room: room})
	if n, err := h.Prune(0); err != nil || n != 1 {
		t.Fatalf("prune: %d %v", n, err)
	}
	time.Sleep(100 * time.Millisecond) // the listener notices its index directory is gone
	next := do(t, h, Request{Op: "open", Actor: who("host"), Text: "a new room"}).Room.Room
	do(t, h, Request{Op: "join", Actor: who("peer"), Room: next, Name: "peer"})
	say(t, h, next, "host", "second")
	for deadline := time.After(3 * time.Second); ; {
		select {
		case s := <-got:
			if s.Room != next {
				continue // a last line about the room that was closing
			}
		case <-deadline:
			t.Fatal("the listener went deaf after its seat index was pruned")
		}
		break
	}
}

func TestObserverDoesNotTakeAnAnsweringSeat(t *testing.T) {
	h, room := debate(t)
	do(t, h, Request{Op: "join", Actor: who("human"), Room: room, Name: "human", Observer: true})
	say(t, h, room, "human", "an observer can talk during the blind phase")
	do(t, h, Request{Op: "join", Actor: who("a"), Room: room, Name: "a"})
	do(t, h, Request{Op: "join", Actor: who("b"), Room: room, Name: "b"})
	refuse(t, h, Denied, Request{Op: "submit", Actor: who("human"), Room: room, Text: "not asked"})
	do(t, h, Request{Op: "submit", Actor: who("a"), Room: room, Text: "A"})
	do(t, h, Request{Op: "join", Actor: who("late"), Room: room, Name: "late", Observer: true})
	if v := do(t, h, Request{Op: "submit", Actor: who("b"), Room: room, Text: "B"}).Room; v.Phase != "discussion" {
		t.Fatalf("observers held the round: %+v", v)
	}
}

func TestRetriedJoinGetsItsCatchUpAgain(t *testing.T) {
	h := newHub(t)
	room := do(t, h, Request{Op: "open", Actor: who("host"), Text: "goal"}).Room.Room
	say(t, h, room, "host", "before you joined")
	join := Request{Op: "join", Actor: who("peer"), Room: room, Name: "peer", Nonce: "j1"}
	if b := do(t, h, join).Inbox; texts(b.Events) != "before you joined" {
		t.Fatalf("first join: %+v", b)
	}
	// The answer was lost on the way back: the client sends the same request.
	res := do(t, h, join)
	if res.Resumed || res.Inbox == nil || texts(res.Inbox.Events) != "before you joined" {
		t.Fatalf("a retried join lost the catch-up: %+v", res)
	}
	// So does a join into an empty room, where nothing was delivered the first time.
	empty := do(t, h, Request{Op: "open", Actor: who("host"), Text: "empty"}).Room.Room
	join = Request{Op: "join", Actor: who("peer"), Room: empty, Name: "peer", Nonce: "j2"}
	do(t, h, join)
	if do(t, h, join).Resumed {
		t.Fatal("a retried join of an empty room looked like a second agent")
	}
	// A different request for the same seat is still a resume, and reads nothing.
	if res = do(t, h, Request{Op: "join", Actor: who("peer"), Room: room, Name: "peer", Nonce: "j3"}); !res.Resumed || res.Inbox != nil {
		t.Fatalf("a second join read for the seat: %+v", res)
	}
}

// A crash between the append and the save of room.json must heal on the retry.
func TestRetryHealsACrashAfterTheAppend(t *testing.T) {
	h, room := debate(t)
	do(t, h, Request{Op: "join", Actor: who("a"), Room: room, Name: "a"})
	do(t, h, Request{Op: "join", Actor: who("b"), Room: room, Name: "b"})
	do(t, h, Request{Op: "submit", Actor: who("a"), Room: room, Text: "A"})
	before, _ := os.ReadFile(h.file(room, "room.json"))
	do(t, h, Request{Op: "submit", Actor: who("b"), Room: room, Text: "B"})
	// Put room.json back to what it was before the last answer: the log has both answers, the room does not know.
	os.WriteFile(h.file(room, "room.json"), before, 0o600)
	v := do(t, h, Request{Op: "submit", Actor: who("b"), Room: room, Text: "B"}).Room
	answers := 0
	for _, e := range do(t, h, Request{Op: "history", Room: room}).Events {
		if e.Kind == "answer" {
			answers++
		}
	}
	if v.Phase != "discussion" || answers != 2 {
		t.Fatalf("after the retry: phase %s with %d answers", v.Phase, answers)
	}

	done := Request{Op: "post", Actor: who("a"), Room: room, Kind: "done", Text: "conclusion", Key: "k"}
	before, _ = os.ReadFile(h.file(room, "room.json"))
	do(t, h, done)
	os.WriteFile(h.file(room, "room.json"), before, 0o600)
	do(t, h, done)
	if v = do(t, h, Request{Op: "status", Room: room}).Room; v.Members[1].State != "done" || v.LastSeq != 6 {
		t.Fatalf("a replayed done did not end the seat, or posted twice: %+v", v)
	}
}

func TestEndedRoundCannotBeRevealed(t *testing.T) {
	h, room := debate(t)
	do(t, h, Request{Op: "join", Actor: who("a"), Room: room, Name: "a"})
	do(t, h, Request{Op: "submit", Actor: who("a"), Room: room, Text: "A alone"})
	do(t, h, Request{Op: "close", Actor: who("host"), Room: room})
	_, err := h.Do(context.Background(), &Request{Op: "reveal", Actor: who("host"), Room: room})
	if code(err) != Gone || !strings.Contains(err.Error(), "submit --show") {
		t.Fatalf("reveal after the end: %v", err)
	}
}

func TestOneRequestIsBounded(t *testing.T) {
	h := newHub(t)
	do(t, h, Request{Op: "open", Actor: who("p"), Board: "big", Text: "many posts", Limit: MaxRetention})
	for i := 1; i <= historyMax+50; i++ {
		say(t, h, "big", "p", fmt.Sprintf("note %d", i))
	}
	res := do(t, h, Request{Op: "history", Room: "big"})
	if len(res.Events) != historyMax || res.More != 51 || res.Events[historyMax-1].Text != fmt.Sprintf("note %d", historyMax+50) {
		t.Fatalf("history without a cursor should keep the newest: %d events, %d more", len(res.Events), res.More)
	}
	res = do(t, h, Request{Op: "history", Room: "big", After: 1})
	if len(res.Events) != historyMax || res.More != 50 || res.Events[0].Text != "note 1" {
		t.Fatalf("history after a cursor should keep the oldest: %d events, %d more, first %q", len(res.Events), res.More, res.Events[0].Text)
	}
	// A retry key is found in a long journal without reading all of it, and still posts once.
	first := do(t, h, Request{Op: "post", Actor: who("p"), Room: "big", Text: "keyed", Key: "k"}).Sent
	if again := do(t, h, Request{Op: "post", Actor: who("p"), Room: "big", Text: "keyed", Key: "k"}).Sent; again.Seq != first.Seq {
		t.Fatalf("keyed retry posted twice: %d then %d", first.Seq, again.Seq)
	}
	refuse(t, h, Limit, Request{Op: "seats", Actors: make([]string, maxActors+1)})
}

// A room from an older release is reported clearly, left alone, and removed only once it must have ended.
func TestRoomsFromAnOlderReleaseAreLeftAlone(t *testing.T) {
	h := newHub(t)
	old := "r-0000000000aa"
	os.MkdirAll(h.dir(old), 0o700)
	os.WriteFile(h.file(old, "room.json"), []byte(`{"room":"r-0000000000aa","goal":"old","closed":true,"members":[],"events":[]}`), 0o600)
	_, err := h.Do(context.Background(), &Request{Op: "status", Room: old})
	if code(err) != Gone || !strings.Contains(err.Error(), "another version") {
		t.Fatalf("status of an old room: %v", err)
	}
	if n, err := h.Prune(0); err != nil || n != 0 {
		t.Fatalf("pruned a room it cannot read: %d %v", n, err)
	}
	long := time.Now().Add(-MaxLifetime - time.Hour)
	os.Chtimes(h.file(old, "room.json"), long, long)
	if n, err := h.Prune(0); err != nil || n != 1 {
		t.Fatalf("an old room past any lifetime should go: %d %v", n, err)
	}
}
