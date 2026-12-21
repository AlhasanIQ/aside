package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Regression tests for the defects an independent review found before the first public release.

func kinds(t *testing.T, h *Hub, room, kind string) []string {
	t.Helper()
	var out []string
	for _, e := range do(t, h, Request{Op: "history", Room: room}).Events {
		if e.Kind == kind {
			out = append(out, e.Text)
		}
	}
	return out
}

// A reveal or an answer sent again after its round ended must not act on the next round.
func TestRepeatedRoundRequestsStayInTheirRound(t *testing.T) {
	h, room := pair(t, 40)
	do(t, h, Request{Op: "join", Actor: who("carol"), Room: room, Name: "carol"})
	ask := Request{Op: "round", Actor: who("host"), Room: room, Text: "Q1", To: []string{"peer", "carol"}, Key: "round-1"}
	do(t, h, ask)
	do(t, h, ask) // the answer to the first was lost
	read(t, h, room, "peer")
	first := Request{Op: "submit", Actor: who("peer"), Room: room, Text: "A1", Key: "submit-1"}
	do(t, h, first)
	reveal := Request{Op: "reveal", Actor: who("host"), Room: room, Key: "reveal-1"}
	do(t, h, reveal)
	do(t, h, Request{Op: "round", Actor: who("host"), Room: room, Text: "Q2", To: []string{"peer", "carol"}, Key: "round-2"})

	// Both first requests arrive a second time, after the second round began.
	do(t, h, reveal)
	if v := do(t, h, first).Room; v.Phase != "blind" || len(v.Pending) != 2 {
		t.Fatalf("a repeated request acted on the next round: %+v", v)
	}
	// The same answer typed again has no key. It is refused until its author has read the new question.
	refuse(t, h, Conflict, Request{Op: "submit", Actor: who("peer"), Room: room, Text: "A1"})
	if v := answer(t, h, room, "peer", "A1"); strings.Join(v.Pending, ",") != "carol" {
		t.Fatalf("an answer to the question that was read: %+v", v)
	}
	if got := kinds(t, h, room, "round"); strings.Join(got, ",") != "Q1,Q2" {
		t.Fatalf("round questions: %q", got)
	}
	if got := kinds(t, h, room, "answer"); strings.Join(got, ",") != "A1" {
		t.Fatalf("published answers: %q", got)
	}
	refuse(t, h, Invalid, Request{Op: "reveal", Actor: who("host"), Room: room, Key: "bad\nkey"})
}

// The two rooms below were written by the 0.2.0 binary: one open with a post, one closed.
const (
	legacyOpen   = `{"room":"r-e822952ac6f5","goal":"legacy open room","owner":"82df41f2479106fdd86e22afd48015a026aa1e111dd154ec30b0dbf19cc8543a","expires":"EXPIRES","limit":80,"posts":1,"members":[{"id":"82df41f2479106fdd86e22afd48015a026aa1e111dd154ec30b0dbf19cc8543a","name":"host","seen":2}],"events":[{"seq":1,"time":"2026-12-21T21:10:57.415827707Z","from":"host","kind":"open","text":"legacy open room"},{"seq":2,"time":"2026-12-21T21:10:57.432817098Z","from":"host","kind":"say","text":"evidence that must survive"}]}`
	legacyClosed = `{"room":"r-c49027030a73","goal":"legacy closed room","owner":"f5a870d2acc690276cbabb11021181949bc40ff38e9e012d7735914bc257b49b","expires":"EXPIRES","limit":80,"posts":0,"closed":true,"members":[{"id":"f5a870d2acc690276cbabb11021181949bc40ff38e9e012d7735914bc257b49b","name":"host","seen":0}],"events":[{"seq":1,"time":"2026-12-21T21:10:57.444645412Z","from":"host","kind":"open","text":"legacy closed room"},{"seq":2,"time":"2026-12-21T21:10:57.459776963Z","from":"host","kind":"close"}]}`
)

func TestRoomsFromRelease02AreNeverChanged(t *testing.T) {
	h := newHub(t)
	rooms := map[string]string{"r-e822952ac6f5": legacyOpen, "r-c49027030a73": legacyClosed}
	write := func(expires time.Time) {
		for id, text := range rooms {
			os.MkdirAll(h.dir(id), 0o700)
			os.WriteFile(h.file(id, "room.json"), []byte(strings.Replace(text, "EXPIRES", expires.UTC().Format(time.RFC3339Nano), 1)), 0o600)
		}
	}
	write(time.Now().Add(time.Hour))
	for id := range rooms {
		before, _ := os.ReadFile(h.file(id, "room.json"))
		for _, q := range []Request{
			{Op: "status", Room: id},
			{Op: "history", Room: id},
			{Op: "join", Room: id, Actor: who("alice"), Name: "alice"},
			{Op: "post", Room: id, Actor: who("alice"), Text: "hello"},
			{Op: "read", Room: id, Actor: who("alice")},
			{Op: "close", Room: id, Actor: who("alice")},
		} {
			_, err := h.Do(context.Background(), &q)
			if code(err) != Gone || !strings.Contains(err.Error(), "release 0.2") {
				t.Fatalf("%s of a 0.2 room: %v", q.Op, err)
			}
		}
		if after, _ := os.ReadFile(h.file(id, "room.json")); !bytes.Equal(before, after) {
			t.Fatalf("%s was rewritten:\n%s", id, after)
		}
		for _, name := range []string{"log", "head"} {
			if _, err := os.Stat(h.file(id, name)); err == nil {
				t.Fatalf("%s grew a %s file", id, name)
			}
		}
	}
	if n, unreadable, err := h.Prune(0); err != nil || n != 0 || len(unreadable) != 0 {
		t.Fatalf("0.2 rooms inside their lifetime: removed %d, unreadable %v, %v", n, unreadable, err)
	}
	write(time.Now().Add(-2 * time.Hour))
	if n, _, err := h.Prune(3 * time.Hour); err != nil || n != 0 {
		t.Fatalf("0.2 rooms inside the retention: removed %d, %v", n, err)
	}
	if n, _, err := h.Prune(time.Hour); err != nil || n != 2 {
		t.Fatalf("0.2 rooms past their lifetime and the retention: removed %d, %v", n, err)
	}
}

func TestPruneKeepsWhatItCannotRead(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads files of any mode")
	}
	h := newHub(t)
	do(t, h, Request{Op: "open", Actor: who("p"), Board: "stable", Text: "a live board"})
	say(t, h, "stable", "p", "a current note")
	damaged := do(t, h, Request{Op: "open", Actor: who("p"), Text: "damaged"}).Room.Room
	newer := do(t, h, Request{Op: "open", Actor: who("p"), Text: "newer"}).Room.Room
	os.WriteFile(h.file(damaged, "room.json"), []byte(`{"room":"`), 0o600)
	os.WriteFile(h.file(newer, "room.json"), []byte(`{"format":99,"room":"`+newer+`","expires":"2000-01-01T00:00:00Z"}`), 0o600)
	// A board's metadata is rarely rewritten, so its age says nothing about the board.
	long := time.Now().Add(-30 * 24 * time.Hour)
	for _, id := range []string{"stable", damaged, newer} {
		os.Chtimes(h.file(id, "room.json"), long, long)
	}
	os.Chmod(h.file("stable", "room.json"), 0)
	n, unreadable, err := h.Prune(0)
	slices.Sort(unreadable)
	want := []string{damaged, newer, "stable"}
	slices.Sort(want)
	if err != nil || n != 0 || !slices.Equal(unreadable, want) {
		t.Fatalf("removed %d, unreadable %v, %v", n, unreadable, err)
	}
	os.Chmod(h.file("stable", "room.json"), 0o600)
	if got := kinds(t, h, "stable", "say"); len(got) != 1 {
		t.Fatalf("the board lost its notes: %q", got)
	}
	if _, err := h.Do(context.Background(), &Request{Op: "status", Room: newer}); code(err) != Gone || !strings.Contains(err.Error(), "newer version") {
		t.Fatalf("a room from a newer release: %v", err)
	}
	if _, err := h.Do(context.Background(), &Request{Op: "status", Room: damaged}); err == nil || code(err) == Gone {
		t.Fatalf("a damaged room must not look like an old one: %v", err)
	}
}

// A change that publishes events saves the room first. Whatever is cut short is finished by the next caller.
func TestACutCommitIsFinished(t *testing.T) {
	cut := func(h *Hub, q Request) {
		t.Helper()
		h.cut = func() bool { return true }
		if _, err := h.Do(context.Background(), &q); err == nil {
			t.Fatalf("%s was not cut", q.Op)
		}
		h.cut = nil
	}
	h, room := debate(t)
	do(t, h, Request{Op: "join", Actor: who("a"), Room: room, Name: "a"})
	do(t, h, Request{Op: "join", Actor: who("b"), Room: room, Name: "b"})
	do(t, h, Request{Op: "submit", Actor: who("a"), Room: room, Text: "A"})
	cut(h, Request{Op: "submit", Actor: who("b"), Room: room, Text: "B"})
	// The answer is recorded and the round is over; a reader finds both answers.
	if b := read(t, h, room, "host"); texts(b.Events) != "A|B" {
		t.Fatalf("the host after a cut reveal: %q", texts(b.Events))
	}
	refuse(t, h, Conflict, Request{Op: "submit", Actor: who("b"), Room: room, Text: "changed"})
	if text := do(t, h, Request{Op: "submit", Actor: who("b"), Room: room, Show: true}).Text; text != "B" {
		t.Fatalf("b's recorded answer: %q", text)
	}
	if got := kinds(t, h, room, "answer"); strings.Join(got, ",") != "A,B" {
		t.Fatalf("published answers: %q", got)
	}

	// A question whose append was cut is asked exactly once, and can be answered.
	cut(h, Request{Op: "round", Actor: who("host"), Room: room, Text: "Q2", To: []string{"a", "b"}})
	if v := do(t, h, Request{Op: "status", Room: room}).Room; v.Phase != "blind" {
		t.Fatalf("after a cut round start: %+v", v)
	}
	if got := kinds(t, h, room, "round"); strings.Join(got, ",") != "Q2" {
		t.Fatalf("round questions: %q", got)
	}
	answer(t, h, room, "a", "A2")

	// Only the first of two events reached the journal before the crash.
	h2, room2 := debate(t)
	do(t, h2, Request{Op: "join", Actor: who("a"), Room: room2, Name: "a"})
	do(t, h2, Request{Op: "join", Actor: who("b"), Room: room2, Name: "b"})
	do(t, h2, Request{Op: "submit", Actor: who("a"), Room: room2, Text: "A"})
	cut(h2, Request{Op: "submit", Actor: who("b"), Room: room2, Text: "B"})
	r, err := h2.load(room2)
	if err != nil || r.Pending == nil || len(r.Pending.Events) != 2 {
		t.Fatalf("the cut commit left no record: %+v %v", r, err)
	}
	hd, _ := h2.head(room2)
	if err = h2.append(room2, &hd, 0, []*Event{&r.Pending.Events[0]}); err != nil {
		t.Fatal(err)
	}
	if got := kinds(t, h2, room2, "answer"); strings.Join(got, ",") != "A,B" {
		t.Fatalf("after half an append: %q", got)
	}

	// A conclusion whose append was cut is posted once, and its retry answers with that post.
	h3, room3 := pair(t, 10)
	done := Request{Op: "post", Actor: who("peer"), Room: room3, Kind: "done", Text: "conclusion", Key: "k"}
	cut(h3, done)
	sent := do(t, h3, done).Sent
	if again := do(t, h3, done).Sent; again.Seq != sent.Seq || len(kinds(t, h3, room3, "done")) != 1 {
		t.Fatalf("a cut conclusion: #%d then #%d, %q", sent.Seq, again.Seq, kinds(t, h3, room3, "done"))
	}
	if v := do(t, h3, Request{Op: "status", Room: room3}).Room; v.Members[1].State != "done" {
		t.Fatalf("the seat is not done: %+v", v.Members)
	}
}

// An old conclusion sent again must not end a board seat that has come back since.
func TestAnOldConclusionDoesNotEndAResumedSeat(t *testing.T) {
	h := newHub(t)
	do(t, h, Request{Op: "open", Actor: who("p"), Board: "handoff", Text: "notes"})
	do(t, h, Request{Op: "join", Actor: who("a"), Room: "handoff", Name: "a"})
	bye := Request{Op: "post", Actor: who("a"), Room: "handoff", Kind: "done", Text: "bye", Key: "previous"}
	first := do(t, h, bye).Sent
	do(t, h, Request{Op: "join", Actor: who("a"), Room: "handoff", Name: "a"})
	say(t, h, "handoff", "a", "back")
	if again := do(t, h, bye).Sent; again.Seq != first.Seq {
		t.Fatalf("the retry posted again: #%d then #%d", first.Seq, again.Seq)
	}
	if v := do(t, h, Request{Op: "status", Room: "handoff", Actor: who("a")}).Room; v.Members[1].State == "done" {
		t.Fatalf("the retry ended the seat again: %+v", v.Members)
	}
}

func TestLeavingKeepsARecordedAnswer(t *testing.T) {
	h, room := debate(t)
	do(t, h, Request{Op: "join", Actor: who("a"), Room: room, Name: "a"})
	do(t, h, Request{Op: "join", Actor: who("b"), Room: room, Name: "b"})
	do(t, h, Request{Op: "submit", Actor: who("a"), Room: room, Text: "A"})
	do(t, h, Request{Op: "post", Actor: who("a"), Room: room, Kind: "done"})
	if text := do(t, h, Request{Op: "submit", Actor: who("a"), Room: room, Show: true}).Text; text != "A" {
		t.Fatalf("leaving erased the answer: %q", text)
	}
	if v := do(t, h, Request{Op: "submit", Actor: who("b"), Room: room, Text: "B"}).Room; v.Phase != "discussion" {
		t.Fatalf("the round did not complete: %+v", v)
	}
	if got := kinds(t, h, room, "answer"); strings.Join(got, ",") != "A,B" {
		t.Fatalf("published answers: %q", got)
	}
}

func TestSealedAnswersHaveTheirPlaceInTheBudget(t *testing.T) {
	h := newHub(t)
	room := do(t, h, Request{Op: "open", Actor: who("host"), Text: "why?", Peers: 2, Limit: 3}).Room.Room
	do(t, h, Request{Op: "join", Actor: who("a"), Room: room, Name: "a"})
	do(t, h, Request{Op: "join", Actor: who("b"), Room: room, Name: "b"})
	do(t, h, Request{Op: "submit", Actor: who("a"), Room: room, Text: "A"})
	say(t, h, room, "host", "one post fits beside two answers")
	_, err := h.Do(context.Background(), &Request{Op: "post", Actor: who("host"), Room: room, Text: "a second does not"})
	if code(err) != Limit || !strings.Contains(err.Error(), "sealed answers") {
		t.Fatalf("a post into the answers' place: %v", err)
	}
	if v := do(t, h, Request{Op: "submit", Actor: who("b"), Room: room, Text: "B"}).Room; v.Posts != 3 || v.Phase != "discussion" {
		t.Fatalf("after the reveal: %d/%d posts, %s", v.Posts, v.Limit, v.Phase)
	}
}

func TestABoardKeepsItsPostsWhateverElseHappens(t *testing.T) {
	h := newHub(t)
	do(t, h, Request{Op: "open", Actor: who("p"), Board: "notes", Text: "handoff", Limit: 10})
	for i := 1; i <= 10; i++ {
		say(t, h, "notes", "p", fmt.Sprintf("note %d", i))
	}
	// Seats coming and going are not posts: they cannot push the notes out.
	for i := 1; i <= 30; i++ {
		name := fmt.Sprintf("s%d", i)
		do(t, h, Request{Op: "join", Actor: who(name), Room: "notes", Name: name})
	}
	if got := kinds(t, h, "notes", "say"); len(got) != 10 || got[0] != "note 1" {
		t.Fatalf("after thirty joins: %q", got)
	}
	// A round whose answers would not all be kept is refused.
	var of []string
	for i := 1; i <= 10; i++ {
		of = append(of, fmt.Sprintf("s%d", i))
	}
	refuse(t, h, Limit, Request{Op: "round", Actor: who("p"), Room: "notes", Text: "too many", To: of})
	do(t, h, Request{Op: "round", Actor: who("p"), Room: "notes", Text: "vote", To: of[:9]})
	for _, n := range of[:9] {
		answer(t, h, "notes", n, "yes from "+n)
	}
	if got := kinds(t, h, "notes", "answer"); len(got) != 9 {
		t.Fatalf("a revealed round lost answers: %q", got)
	}
	// Rotation keeps the newest posts and a consistent summary.
	for i := 11; i <= 40; i++ {
		say(t, h, "notes", "p", fmt.Sprintf("note %d", i))
	}
	got := kinds(t, h, "notes", "say")
	if len(got) < 1 || len(got) > 20 || got[len(got)-1] != "note 40" {
		t.Fatalf("after rotation: %q", got)
	}
	hd, _ := h.head("notes")
	if rebuilt, _ := h.rebuild("notes"); rebuilt != hd || hd.Content < 10 || hd.Content > 20 {
		t.Fatalf("the summary after rotation %+v does not match the journal %+v", hd, rebuilt)
	}
}

// After answering, a seat waits for the reveal. A read says whether it has happened.
func TestAReadSaysWhetherTheRoundIsStillSealed(t *testing.T) {
	h, room := debate(t)
	do(t, h, Request{Op: "join", Actor: who("a"), Room: room, Name: "a"})
	do(t, h, Request{Op: "join", Actor: who("b"), Room: room, Name: "b"})
	do(t, h, Request{Op: "submit", Actor: who("a"), Room: room, Text: "A"})
	say(t, h, room, "host", "an update while b is still working")
	b := read(t, h, room, "a")
	if texts(b.Events) != "an update while b is still working" || b.Phase != "blind" || strings.Join(b.Pending, ",") != "b" || b.Revealed {
		t.Fatalf("a read during the blind phase: %+v", b)
	}
	// The host reveals early. Only a's own answer is published, which a is not sent: the read still says so.
	woke := make(chan *Batch, 1)
	go func() {
		res, err := h.Do(context.Background(), &Request{Op: "read", Actor: who("a"), Room: room, WaitMS: 5000})
		if err != nil {
			t.Error(err)
		}
		woke <- res.Inbox
	}()
	time.Sleep(50 * time.Millisecond)
	do(t, h, Request{Op: "reveal", Actor: who("host"), Room: room})
	select {
	case b = <-woke:
		if b.Status != "messages" || len(b.Events) != 0 || !b.Revealed || b.Phase != "" {
			t.Fatalf("the reveal of a lone answer: %+v", b)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the author of the only answer was not woken by its reveal")
	}
	if b = read(t, h, room, "a"); b.Revealed || b.Status != "timeout" {
		t.Fatalf("the reveal was announced twice: %+v", b)
	}
}

func TestASecondJoinChangesNothing(t *testing.T) {
	h := newHub(t)
	room := do(t, h, Request{Op: "open", Actor: who("host"), Text: "goal"}).Room.Room
	do(t, h, Request{Op: "join", Actor: who("x"), Room: room, Name: "x", About: "original"})
	refuse(t, h, Conflict, Request{Op: "join", Actor: who("x"), Room: room, Name: "x", About: "replacement"})
	if v := do(t, h, Request{Op: "status", Room: room}).Room; v.Members[1].About != "original" {
		t.Fatalf("a refused join changed the seat: %+v", v.Members[1])
	}
	do(t, h, Request{Op: "join", Actor: who("x"), Room: room, Name: "x", About: "updated by its holder", Resume: true})
	if v := do(t, h, Request{Op: "status", Room: room}).Room; v.Members[1].About != "updated by its holder" {
		t.Fatalf("the seat's holder could not update it: %+v", v.Members[1])
	}
}

func TestTheRoomBoundHoldsUnderConcurrentOpens(t *testing.T) {
	h := newHub(t)
	h.MaxRooms = 3
	var g sync.WaitGroup
	for i := range 32 {
		g.Go(func() {
			h.Do(context.Background(), &Request{Op: "open", Actor: who(fmt.Sprintf("host%d", i)), Text: "one of many"})
		})
	}
	g.Wait()
	if list, _ := os.ReadDir(h.dir("")); len(list) != 3 {
		t.Fatalf("a hub bounded to 3 rooms holds %d", len(list))
	}
}

func TestJournalLinesAreNotInflated(t *testing.T) {
	h, room := pair(t, 10)
	say(t, h, room, "host", strings.Repeat("<&>", 1000))
	if st, _ := os.Stat(h.file(room, "log")); st.Size() > 3600 {
		t.Fatalf("3000 bytes of text took %d bytes of journal", st.Size())
	}
}

func TestTheHubHasOneIdentityAndBoundsItsWaiters(t *testing.T) {
	h, srv := serve(t, "")
	first, err := h.ID()
	if err != nil || len(first) < 16 {
		t.Fatalf("hub identity: %q %v", first, err)
	}
	_, data := call(t, srv, "", "/v1/do", Request{Op: "ping"})
	var pong Response
	if json.Unmarshal(data, &pong); pong.Hub != first {
		t.Fatalf("ping reported hub %q, want %q", pong.Hub, first)
	}
	// A listener that follows more participants than the hub has room for is refused whole.
	small := &Server{Hub: h, MaxWaiters: 2}
	small.Handler()
	if _, ok := small.admit(3); ok {
		t.Fatal("three slots were admitted into two")
	}
	release, ok := small.admit(2)
	if _, again := small.admit(1); !ok || again {
		t.Fatal("the bound is not exact")
	}
	release()
	if _, ok = small.admit(1); !ok {
		t.Fatal("a released slot was not reusable")
	}
	_ = http.StatusOK
}
