package hub

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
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

	// A request also names the question it is for, so it stays in its round however late it
	// arrives and whatever happened to its key. Q1 was post #4 and Q2 is post #6.
	if v := do(t, h, Request{Op: "reveal", Actor: who("host"), Room: room, Round: 4, Key: "never seen"}).Room; v.Phase != "blind" || v.Round != 6 {
		t.Fatalf("a reveal for the first round acted on the second: %+v", v)
	}
	read(t, h, room, "carol")
	refuse(t, h, Gone, Request{Op: "submit", Actor: who("carol"), Room: room, Text: "late for Q1", Round: 4})
	if v := do(t, h, Request{Op: "submit", Actor: who("carol"), Room: room, Text: "A2", Round: 6}).Room; v.Phase != "discussion" {
		t.Fatalf("an answer for the open round: %+v", v)
	}
}

// A retry key belongs to the seat that used it, and a key that arrives with an answer already recorded is kept.
func TestRetryKeysBelongToTheirSeat(t *testing.T) {
	h, room := debate(t)
	do(t, h, Request{Op: "join", Actor: who("a"), Room: room, Name: "a"})
	do(t, h, Request{Op: "join", Actor: who("b"), Room: room, Name: "b"})
	do(t, h, Request{Op: "join", Actor: who("c"), Room: room, Name: "c", Observer: true})
	do(t, h, Request{Op: "submit", Actor: who("a"), Room: room, Text: "A", Key: "first"})
	again := Request{Op: "submit", Actor: who("a"), Room: room, Text: "A", Key: "second"}
	do(t, h, again)
	// b happens to use the same key as a: its answer is its own.
	if v := do(t, h, Request{Op: "submit", Actor: who("b"), Room: room, Text: "B", Key: "first"}).Room; v.Phase != "discussion" {
		t.Fatalf("a key used by another seat swallowed an answer: %+v", v)
	}
	do(t, h, Request{Op: "round", Actor: who("host"), Room: room, Text: "Q2", To: []string{"a", "b"}})
	read(t, h, room, "a")
	if v := do(t, h, again).Room; len(v.Pending) != 2 {
		t.Fatalf("a repeated request with its second key answered the next round: %+v", v)
	}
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
	if err = h2.append(r, &hd, []*Event{&r.Pending.Events[0]}); err != nil {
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

// Second round of the review.

func TestPruneKeepsARoomThatLostItsMetadata(t *testing.T) {
	h := newHub(t)
	do(t, h, Request{Op: "open", Actor: who("p"), Board: "notes", Text: "a board"})
	say(t, h, "notes", "p", "a note")
	os.Remove(h.file("notes", "room.json"))
	strange := "r-00000000000a"
	os.MkdirAll(h.dir(strange), 0o700)
	// Not what 0.2 wrote for this room: it has that layout, but it names another room.
	os.WriteFile(h.file(strange, "room.json"), []byte(`{"room":"r-00000000000c","owner":"x","expires":"2000-01-01T00:00:00Z","members":[],"events":[]}`), 0o600)
	empty := "r-00000000000b"
	os.MkdirAll(h.dir(empty), 0o700)
	long := time.Now().Add(-time.Hour)
	for _, id := range []string{"notes", strange, empty} {
		os.Chtimes(h.dir(id), long, long)
	}
	n, unreadable, err := h.Prune(0)
	slices.Sort(unreadable)
	if err != nil || n != 1 || !slices.Equal(unreadable, []string{"notes", strange}) {
		t.Fatalf("removed %d, unreadable %v, %v", n, unreadable, err)
	}
	if _, err := os.Stat(h.file("notes", "log")); err != nil {
		t.Fatal("a journal without its metadata was deleted")
	}
	if _, err := os.Stat(h.dir(empty)); err == nil {
		t.Fatal("an open that never finished was kept")
	}
}

// A summary left over from before a commit must not make its recovery append events twice.
func TestRecoveryCountsTheJournalItself(t *testing.T) {
	h, room := pair(t, 10)
	done := Request{Op: "post", Actor: who("peer"), Room: room, Kind: "done", Text: "conclusion", Key: "k"}
	h.cut = func() bool { return true }
	h.Do(context.Background(), &done)
	h.cut = nil
	cutState, _ := os.ReadFile(h.file(room, "room.json"))
	staleHead, _ := os.ReadFile(h.file(room, "head"))
	do(t, h, Request{Op: "status", Room: room}) // finishes the commit
	// The crash came later than it looked: the events are in the journal, but the room still
	// names them as owed and the summary is the old one, made to match the journal's size.
	var hd head
	json.Unmarshal(staleHead, &hd)
	st, _ := os.Stat(h.file(room, "log"))
	hd.Size = st.Size()
	data, _ := json.Marshal(hd)
	os.WriteFile(h.file(room, "head"), data, 0o600)
	os.WriteFile(h.file(room, "room.json"), cutState, 0o600)
	do(t, h, Request{Op: "status", Room: room})
	if got := kinds(t, h, room, "done"); len(got) != 1 {
		t.Fatalf("recovery appended the conclusion again: %q", got)
	}
}

// A read reports the round as it stands with the posts it returns, even if it was
// held up while the round was revealed.
func TestAReadDoesNotMixAnOldRoundStateWithNewPosts(t *testing.T) {
	h, room := debate(t)
	do(t, h, Request{Op: "join", Actor: who("a"), Room: room, Name: "a"})
	do(t, h, Request{Op: "join", Actor: who("b"), Room: room, Name: "b"})
	do(t, h, Request{Op: "submit", Actor: who("a"), Room: room, Text: "A"})
	unlock := h.seatLock(room, "a")
	got := make(chan *Batch, 1)
	go func() {
		res, err := h.Do(context.Background(), &Request{Op: "read", Actor: who("a"), Room: room, Nonce: "rev"})
		if err != nil {
			t.Error(err)
		}
		got <- res.Inbox
	}()
	time.Sleep(100 * time.Millisecond) // the read has loaded the room and waits for the seat
	do(t, h, Request{Op: "reveal", Actor: who("host"), Room: room})
	unlock()
	b := <-got
	if b.Phase != "" || !b.Revealed || b.Status != "messages" {
		t.Fatalf("a read that passed the reveal: %+v", b)
	}
	// The read that told the seat can be repeated, by its nonce and with --again.
	for _, q := range []Request{{Nonce: "rev"}, {Again: true}} {
		q.Op, q.Actor, q.Room = "read", who("a"), room
		if b = do(t, h, q).Inbox; !b.Revealed || b.Status != "messages" {
			t.Fatalf("the reveal could not be read again: %+v", b)
		}
	}
}

func TestABoardKeepsTheQuestionOfAnOpenRound(t *testing.T) {
	h := newHub(t)
	do(t, h, Request{Op: "open", Actor: who("p"), Board: "votes", Text: "decisions", Limit: 10})
	do(t, h, Request{Op: "join", Actor: who("a"), Room: "votes", Name: "a"})
	do(t, h, Request{Op: "join", Actor: who("b"), Room: "votes", Name: "b"})
	read(t, h, "votes", "a")
	do(t, h, Request{Op: "round", Actor: who("p"), Room: "votes", Text: "the question", To: []string{"a", "b"}})
	for i := 1; i <= 45; i++ {
		say(t, h, "votes", "p", fmt.Sprintf("update %d", i))
	}
	if got := kinds(t, h, "votes", "round"); len(got) != 1 {
		t.Fatalf("the open round's question was rotated away: %q", got)
	}
	if b := read(t, h, "votes", "a"); len(b.Events) == 0 || b.Events[0].Kind != "round" {
		t.Fatalf("a seat in the round was not shown its question first: %+v", b.Events)
	}
	// Once the round is over the question is an ordinary post again.
	do(t, h, Request{Op: "reveal", Actor: who("p"), Room: "votes"})
	for i := 46; i <= 80; i++ {
		say(t, h, "votes", "p", fmt.Sprintf("update %d", i))
	}
	if got := kinds(t, h, "votes", "round"); len(got) != 0 {
		t.Fatalf("a finished round's question is kept for ever: %q", got)
	}
}

func TestNothingToRepeatIsSaidPlainly(t *testing.T) {
	h := newHub(t)
	do(t, h, Request{Op: "open", Actor: who("p"), Board: "log", Text: "notes", Limit: 10})
	do(t, h, Request{Op: "join", Actor: who("w"), Room: "log", Name: "w"})
	say(t, h, "log", "w", "hello")
	// A first read asked for with --again has nothing to repeat, and must not consume what is unread.
	refuse(t, h, Invalid, Request{Op: "read", Actor: who("p"), Room: "log", Again: true})
	if b := read(t, h, "log", "p"); texts(b.Events) != "hello" {
		t.Fatalf("a refused --again consumed the inbox: %+v", b)
	}
	for i := 1; i <= 25; i++ {
		say(t, h, "log", "w", fmt.Sprintf("note %d", i))
	}
	refuse(t, h, Gone, Request{Op: "read", Actor: who("p"), Room: "log", Again: true})
	// Repeating an older batch counts as unread only what the seat has not read since.
	h2, room := pair(t, 30)
	say(t, h2, room, "host", "one")
	do(t, h2, Request{Op: "read", Actor: who("peer"), Room: room, Nonce: "n1"})
	say(t, h2, room, "host", "two")
	do(t, h2, Request{Op: "read", Actor: who("peer"), Room: room, Nonce: "n2"})
	say(t, h2, room, "host", "three")
	if b := do(t, h2, Request{Op: "read", Actor: who("peer"), Room: room, Nonce: "n1"}).Inbox; texts(b.Events) != "one" || b.More != 1 {
		t.Fatalf("an older batch repeated: %+v", b)
	}
}

func TestAJoinCutBeforeItsCatchUpCanBeRetried(t *testing.T) {
	h := newHub(t)
	room := do(t, h, Request{Op: "open", Actor: who("host"), Text: "goal"}).Room.Room
	say(t, h, room, "host", "before you joined")
	join := Request{Op: "join", Actor: who("peer"), Room: room, Name: "peer", Nonce: "j1"}
	do(t, h, join)
	os.Remove(h.file(room, "cur.peer")) // the seat was created, and the process died before its first read
	res := do(t, h, join)
	if res.Resumed || res.Inbox == nil || texts(res.Inbox.Events) != "before you joined" {
		t.Fatalf("the retried join: %+v", res)
	}
	// The nonce of a read is not the nonce of the join.
	do(t, h, Request{Op: "read", Actor: who("peer"), Room: room, Nonce: "r1"})
	refuse(t, h, Conflict, Request{Op: "join", Actor: who("peer"), Room: room, Name: "peer", Nonce: "r1"})
}

func TestSeatListsFinishACutCommit(t *testing.T) {
	h, room := debate(t)
	do(t, h, Request{Op: "join", Actor: who("a"), Room: room, Name: "a"})
	do(t, h, Request{Op: "join", Actor: who("b"), Room: room, Name: "b"})
	read(t, h, room, "host")
	do(t, h, Request{Op: "submit", Actor: who("a"), Room: room, Text: "A"})
	h.cut = func() bool { return true }
	h.Do(context.Background(), &Request{Op: "submit", Actor: who("b"), Room: room, Text: "B"})
	h.cut = nil
	list := do(t, h, Request{Op: "seats", Actors: []string{who("host")}, Unread: true}).Seats
	if len(list) != 1 || list[0].Unread != 2 {
		t.Fatalf("a host that only lists its seats never learns of the answers: %+v", list)
	}
}

func TestABatchIsBoundedAsPrinted(t *testing.T) {
	h, room := pair(t, 200)
	var names []string
	for i := range 26 {
		name := fmt.Sprintf("%s%02d", strings.Repeat("n", 30), i)
		names = append(names, name)
		do(t, h, Request{Op: "join", Actor: who(name), Room: room, Name: name})
	}
	read(t, h, room, "peer")
	for range 64 {
		do(t, h, Request{Op: "post", Actor: who("host"), Room: room, Text: "x", To: names})
	}
	b := read(t, h, room, "peer")
	printed := 0
	for _, e := range b.Events {
		printed += len(e.Text) + len(e.From) + 16
		for _, to := range e.To {
			printed += len(to) + 1
		}
	}
	if printed > batchBytes || b.More == 0 {
		t.Fatalf("one read of heavily addressed posts prints %d bytes in %d posts, %d more", printed, len(b.Events), b.More)
	}
	// Many short lines are bounded too.
	h2, room2 := pair(t, 20)
	for range 3 {
		say(t, h2, room2, "host", strings.Repeat("l\n", 600)+"end")
	}
	if b = read(t, h2, room2, "peer"); len(b.Events) != 1 || b.More != 2 {
		t.Fatalf("three posts of 601 lines in one read: %d posts, %d more", len(b.Events), b.More)
	}
}

func TestANewBoardSeatStartsWithPostsNotJoins(t *testing.T) {
	h := newHub(t)
	do(t, h, Request{Op: "open", Actor: who("p"), Board: "team", Text: "notes"})
	say(t, h, "team", "p", "the one note")
	for i := 1; i <= 30; i++ {
		name := fmt.Sprintf("s%d", i)
		do(t, h, Request{Op: "join", Actor: who(name), Room: "team", Name: name})
	}
	if b := do(t, h, Request{Op: "join", Actor: who("new"), Room: "team", Name: "new"}).Inbox; texts(b.Events) != "the one note" {
		t.Fatalf("a new seat after thirty joins was shown %q", texts(b.Events))
	}
}

// An idle stream outlives the time allowed for one write.
func TestAnIdleStreamIsNotCutByItsWriteDeadline(t *testing.T) {
	const window = 80 * time.Millisecond
	h := newHub(t)
	do(t, h, Request{Op: "open", Actor: who("p"), Board: "live", Text: "a stream"})
	srv := httptest.NewUnstartedServer((&Server{Hub: h, Slice: 10 * time.Second, WriteWindow: window}).Handler())
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	body, _ := json.Marshal(Request{Op: "watch", Room: "live"})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/stream", bytes.NewReader(body))
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	lines := bufio.NewReader(res.Body)
	if _, err = lines.ReadString('\n'); err != nil { // the open event
		t.Fatal(err)
	}
	time.Sleep(4 * window)
	say(t, h, "live", "p", "after a quiet spell")
	line, err := lines.ReadString('\n')
	if err != nil || !strings.Contains(line, "after a quiet spell") {
		t.Fatalf("the stream did not survive being idle (%s): %q %v", res.Proto, line, err)
	}
}

// A long round on a small board must not make every post rewrite the journal.
func TestAPinnedBoardDoesNotRotateOnEveryPost(t *testing.T) {
	h := newHub(t)
	do(t, h, Request{Op: "open", Actor: who("p"), Board: "busy", Text: "notes", Limit: 10})
	do(t, h, Request{Op: "join", Actor: who("a"), Room: "busy", Name: "a"})
	do(t, h, Request{Op: "join", Actor: who("b"), Room: "busy", Name: "b"})
	do(t, h, Request{Op: "round", Actor: who("p"), Room: "busy", Text: "the question", To: []string{"a", "b"}})
	inode := func() uint64 {
		st, err := os.Stat(h.file("busy", "log"))
		if err != nil {
			t.Fatal(err)
		}
		return st.Sys().(*syscall.Stat_t).Ino
	}
	rotations, last := 0, inode()
	for i := 1; i <= 100; i++ {
		say(t, h, "busy", "p", fmt.Sprintf("update %d", i))
		if now := inode(); now != last {
			rotations, last = rotations+1, now
		}
	}
	if rotations > 4 {
		t.Fatalf("100 posts during an open round rewrote the journal %d times", rotations)
	}
	if got := kinds(t, h, "busy", "round"); len(got) != 1 {
		t.Fatalf("the question was lost: %q", got)
	}
	// When the round ends the board goes back to its bound.
	do(t, h, Request{Op: "reveal", Actor: who("p"), Room: "busy"})
	say(t, h, "busy", "p", "after the round")
	if got := kinds(t, h, "busy", "say"); len(got) > 20 {
		t.Fatalf("the board kept %d posts after its round ended", len(got))
	}
}

// A request names the room it was made for, so it cannot act on a board that was
// removed and created again under the same name.
func TestARequestForARemovedBoardDoesNotReachItsSuccessor(t *testing.T) {
	h := newHub(t)
	start := func() *View {
		do(t, h, Request{Op: "open", Actor: who("p"), Board: "votes", Text: "decisions"})
		do(t, h, Request{Op: "join", Actor: who("a"), Room: "votes", Name: "a"})
		do(t, h, Request{Op: "join", Actor: who("b"), Room: "votes", Name: "b"})
		return do(t, h, Request{Op: "round", Actor: who("p"), Room: "votes", Text: "the question", To: []string{"a", "b"}}).Room
	}
	first := start()
	late := Request{Op: "reveal", Actor: who("p"), Room: "votes", Round: first.Round, Gen: first.Gen}
	do(t, h, Request{Op: "close", Actor: who("p"), Room: "votes"})
	if n, _, err := h.Prune(0); err != nil || n != 1 {
		t.Fatalf("prune: %d %v", n, err)
	}
	second := start()
	if second.Round != first.Round || first.Gen == "" || second.Gen == first.Gen {
		t.Fatalf("the test needs the same question number in a different room: %+v then %+v", first, second)
	}
	answer(t, h, "votes", "a", "A")
	refuse(t, h, Gone, late)
	lateAnswer := Request{Op: "submit", Actor: who("b"), Room: "votes", Text: "for the old board", Round: first.Round, Gen: first.Gen}
	read(t, h, "votes", "b")
	refuse(t, h, Gone, lateAnswer)
	if v := do(t, h, Request{Op: "status", Room: "votes"}).Room; v.Phase != "blind" || len(v.Pending) != 1 {
		t.Fatalf("a request for the removed board acted on the new one: %+v", v)
	}
}

// A join describes the room as of the posts it returns. A round revealed between the two
// is not shown as sealed above its own answers.
func TestAJoinDoesNotCallARevealedRoundSealed(t *testing.T) {
	h, room := debate(t)
	do(t, h, Request{Op: "join", Actor: who("a"), Room: room, Name: "a"})
	do(t, h, Request{Op: "join", Actor: who("b"), Room: room, Name: "b"})
	answer(t, h, room, "a", "A")
	h.joined = func() {
		h.joined = nil
		answer(t, h, room, "b", "B") // the last answer reveals the round
	}
	res := do(t, h, Request{Op: "join", Actor: who("late"), Room: room, Name: "late", Observer: true})
	if got := texts(res.Inbox.Events); !strings.Contains(got, "A") || !strings.Contains(got, "B") {
		t.Fatalf("the test needs the answers in the join's own read: %q", got)
	}
	if res.Room.Phase == "blind" || len(res.Room.Pending) != 0 || res.Inbox.Phase == "blind" {
		t.Fatalf("the answers were returned under a room described as sealed: %+v and %+v", res.Room, res.Inbox)
	}
	// The whole description is of the room after the read: the seat has read what it was given.
	for _, m := range res.Room.Members {
		if m.Name == "late" && (m.Unread != 0 || m.Seen != res.Inbox.Through) {
			t.Fatalf("the join says its own posts are unread: %+v, read through #%d", m, res.Inbox.Through)
		}
	}
	if res.Room.LastSeq < res.Inbox.Through {
		t.Fatalf("the room is described as of #%d, before the posts it came with (#%d)", res.Room.LastSeq, res.Inbox.Through)
	}

	// When the room cannot be described again, the posts are returned all the same, under
	// what the read itself knew of the round.
	h, room = debate(t)
	do(t, h, Request{Op: "join", Actor: who("a"), Room: room, Name: "a"})
	do(t, h, Request{Op: "join", Actor: who("b"), Room: room, Name: "b"})
	answer(t, h, room, "a", "A")
	h.stale = true
	h.joined = func() {
		h.joined = nil
		answer(t, h, room, "b", "B")
	}
	res = do(t, h, Request{Op: "join", Actor: who("late"), Room: room, Name: "late", Observer: true})
	if got := texts(res.Inbox.Events); !strings.Contains(got, "B") || res.Room.Phase != "discussion" || len(res.Room.Pending) != 0 {
		t.Fatalf("without a second description: %q under %+v", got, res.Room)
	}
}

// A board that has dropped part of a batch does not pass the rest off as a repeat of it.
func TestAPartlyRotatedBatchIsNotRepeated(t *testing.T) {
	h := newHub(t)
	do(t, h, Request{Op: "open", Actor: who("p"), Board: "log", Text: "notes", Limit: 10})
	do(t, h, Request{Op: "join", Actor: who("w"), Room: "log", Name: "w"})
	for i := 1; i <= 12; i++ {
		say(t, h, "log", "w", fmt.Sprintf("note %d", i))
	}
	if b := read(t, h, "log", "p"); len(b.Events) != 12 {
		t.Fatalf("read %d posts, want 12", len(b.Events))
	}
	for i := 13; i <= 21; i++ {
		say(t, h, "log", "w", fmt.Sprintf("note %d", i))
	}
	if got := texts(do(t, h, Request{Op: "history", Actor: who("p"), Room: "log"}).Events); strings.Contains(got, "note 11") || !strings.Contains(got, "note 12") {
		t.Fatalf("the test needs a board that kept only the end of the batch: %q", got)
	}
	refuse(t, h, Gone, Request{Op: "read", Actor: who("p"), Room: "log", Again: true})

	// A batch that began on a board already rotated is whole, and is repeated.
	do(t, h, Request{Op: "open", Actor: who("p"), Board: "busy-log", Text: "notes", Limit: 10})
	do(t, h, Request{Op: "join", Actor: who("w"), Room: "busy-log", Name: "w"})
	for i := 1; i <= 21; i++ {
		say(t, h, "busy-log", "w", fmt.Sprintf("note %d", i))
	}
	first := do(t, h, Request{Op: "read", Actor: who("p"), Room: "busy-log", Nonce: "n1"}).Inbox
	if len(first.Events) != 10 || first.Events[0].Text != "note 12" {
		t.Fatalf("the test needs a first read of a rotated board: %q", texts(first.Events))
	}
	for _, q := range []Request{{Again: true}, {Nonce: "n1"}} {
		q.Op, q.Actor, q.Room = "read", who("p"), "busy-log"
		if b := do(t, h, q).Inbox; texts(b.Events) != texts(first.Events) {
			t.Fatalf("a whole batch was not repeated: %q", texts(b.Events))
		}
	}
}
