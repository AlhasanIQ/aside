package hub

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// who returns a credential long enough to be accepted.
func who(name string) string { return name + strings.Repeat("-", 40) }

func newHub(t *testing.T) *Hub {
	t.Helper()
	h, err := Open(t.TempDir() + "/state")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	return h
}

func do(t *testing.T, h *Hub, q Request) *Response {
	t.Helper()
	res, err := h.Do(context.Background(), &q)
	if err != nil {
		t.Fatalf("%s: %v", q.Op, err)
	}
	return res
}

func code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	if err == nil {
		return ""
	}
	return "other: " + err.Error()
}

func refuse(t *testing.T, h *Hub, want string, q Request) {
	t.Helper()
	if _, err := h.Do(context.Background(), &q); code(err) != want {
		t.Fatalf("%s: want %s, got %v", q.Op, want, err)
	}
}

// pair opens a room with a host and one peer.
func pair(t *testing.T, limit int) (*Hub, string) {
	t.Helper()
	h := newHub(t)
	room := do(t, h, Request{Op: "open", Actor: who("host"), Text: "check the boundary", Limit: limit}).Room.Room
	do(t, h, Request{Op: "join", Actor: who("peer"), Room: room, Name: "peer"})
	return h, room
}

func expireSoon(t *testing.T, h *Hub, id string) {
	t.Helper()
	if _, _, err := h.edit(id, func(r *room, _ *head, _ *tx) (bool, error) {
		r.Expires = time.Now().Add(60 * time.Millisecond)
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
}

func say(t *testing.T, h *Hub, room, from, text string) *Event {
	t.Helper()
	return do(t, h, Request{Op: "post", Actor: who(from), Room: room, Text: text}).Sent
}

func read(t *testing.T, h *Hub, room, as string) *Batch {
	t.Helper()
	return do(t, h, Request{Op: "read", Actor: who(as), Room: room}).Inbox
}

func texts(events []Event) string {
	out := make([]string, len(events))
	for i, e := range events {
		out[i] = e.Text
	}
	return strings.Join(out, "|")
}

func TestParallelPublishAndLostReceipt(t *testing.T) {
	h, room := pair(t, 100)
	const n = 24
	var g sync.WaitGroup
	for i := range n {
		g.Go(func() {
			if _, err := h.Do(context.Background(), &Request{Op: "post", Actor: who("peer"), Room: room, Text: fmt.Sprintf("finding %d", i)}); err != nil {
				t.Error(err)
			}
		})
	}
	g.Wait()
	retry := Request{Op: "post", Actor: who("peer"), Room: room, Text: "same finding", Key: "same invocation", ReplyTo: 1}
	first := do(t, h, retry).Sent
	do(t, h, Request{Op: "close", Actor: who("host"), Room: room})
	if again := do(t, h, retry).Sent; again.Seq != first.Seq {
		t.Fatalf("a retry after close posted again: %d then %d", first.Seq, again.Seq)
	}
	conflict := retry
	conflict.Text = "different"
	refuse(t, h, Conflict, conflict)
	b := read(t, h, room, "host")
	if b.Status != "closed" || len(b.Events)+b.More != n+1 {
		t.Fatalf("lost or duplicated posts: %d delivered, %d more, status %s", len(b.Events), b.More, b.Status)
	}
	all := do(t, h, Request{Op: "history", Room: room}).Events
	for i, e := range all {
		if e.Seq != i+1 {
			t.Fatalf("sequence %d at index %d", e.Seq, i)
		}
	}
	refuse(t, h, Gone, Request{Op: "post", Actor: who("peer"), Room: room, Text: "too late"})
}

func TestWaitWakesOnPostAndExpiry(t *testing.T) {
	h, room := pair(t, 3)
	read(t, h, room, "peer")
	got := make(chan *Response, 1)
	go func() {
		res, err := h.Do(context.Background(), &Request{Op: "read", Actor: who("peer"), Room: room, WaitMS: 5000})
		if err != nil {
			t.Error(err)
		}
		got <- res
	}()
	// The peer shows as waiting while it is blocked, with no heartbeat to go stale.
	deadline := time.Now().Add(2 * time.Second)
	for {
		v := do(t, h, Request{Op: "status", Room: room}).Room
		if v.Members[1].State == "waiting" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a blocked seat never showed as waiting")
		}
		time.Sleep(5 * time.Millisecond)
	}
	say(t, h, room, "host", "a mid-run update")
	if b := (<-got).Inbox; b.Status != "messages" || texts(b.Events) != "a mid-run update" {
		t.Fatalf("the wait lost a post: %+v", b)
	}
	if v := do(t, h, Request{Op: "status", Room: room}).Room; v.Members[1].State != "active" {
		t.Fatalf("a seat that stopped waiting still shows %s", v.Members[1].State)
	}
	expireSoon(t, h, room)
	began := time.Now()
	b := do(t, h, Request{Op: "read", Actor: who("peer"), Room: room, WaitMS: 5000}).Inbox
	if b.Status != "expired" || time.Since(began) > 2*time.Second {
		t.Fatalf("expiry did not end the wait: %s after %s", b.Status, time.Since(began))
	}
}

func TestMembershipBudgetAndFinish(t *testing.T) {
	h, room := pair(t, 1)
	refuse(t, h, Conflict, Request{Op: "join", Actor: who("third"), Room: room, Name: "PEER"})
	refuse(t, h, Denied, Request{Op: "post", Actor: who("third"), Room: room, Text: "not seated"})
	refuse(t, h, Denied, Request{Op: "close", Actor: who("peer"), Room: room})
	refuse(t, h, Invalid, Request{Op: "post", Actor: who("peer"), Room: room, Text: "x", ReplyTo: 99})
	refuse(t, h, Invalid, Request{Op: "post", Actor: who("peer"), Room: room, Text: strings.Repeat("x", MaxText+1)})
	refuse(t, h, Invalid, Request{Op: "post", Actor: who("peer"), Room: room, Text: "bell\a"})
	refuse(t, h, NotFound, Request{Op: "post", Actor: who("peer"), Room: "r-000000000000", Text: "x"})
	refuse(t, h, Invalid, Request{Op: "post", Actor: who("peer"), Room: "../etc", Text: "x"})
	say(t, h, room, "peer", "the one post in the budget")
	refuse(t, h, Limit, Request{Op: "post", Actor: who("host"), Room: room, Text: "over budget"})
	// A conclusion is always allowed, and ends the seat.
	do(t, h, Request{Op: "post", Actor: who("peer"), Room: room, Kind: "done", Text: "conclusion"})
	refuse(t, h, Gone, Request{Op: "post", Actor: who("peer"), Room: room, Kind: "done"})
	refuse(t, h, Gone, Request{Op: "join", Actor: who("peer"), Room: room, Name: "peer"})
	v := do(t, h, Request{Op: "status", Room: room, Actor: who("host")}).Room
	if v.Posts != 1 || v.Seat != "host" || v.Members[1].State != "done" || v.Members[0].Unread != 2 {
		t.Fatalf("unexpected view: %+v", v)
	}
	if info, err := os.Stat(h.file(room, "log")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("the journal must be private")
	}
}

func TestRejoinKeepsUnreadForTheSeat(t *testing.T) {
	h, room := pair(t, 10)
	say(t, h, room, "host", "while you were away")
	res := do(t, h, Request{Op: "join", Actor: who("peer"), Room: room, Name: "peer", Resume: true})
	if !res.Resumed || res.Inbox != nil {
		t.Fatalf("a repeated join must not read for the seat: %+v", res)
	}
	if b := read(t, h, room, "peer"); texts(b.Events) != "while you were away" {
		t.Fatalf("the repeated join consumed the inbox: %+v", b)
	}
}

func TestReadAgainAndNonce(t *testing.T) {
	h, room := pair(t, 10)
	say(t, h, room, "host", "one")
	first := do(t, h, Request{Op: "read", Actor: who("peer"), Room: room, Nonce: "n1"}).Inbox
	if texts(first.Events) != "one" || first.Through != 3 {
		t.Fatalf("first read: %+v", first)
	}
	// The reply was lost: the same nonce returns the same batch, a new nonce does not.
	if b := do(t, h, Request{Op: "read", Actor: who("peer"), Room: room, Nonce: "n1"}).Inbox; texts(b.Events) != "one" {
		t.Fatalf("a retried read lost its batch: %+v", b)
	}
	if b := do(t, h, Request{Op: "read", Actor: who("peer"), Room: room, Nonce: "n2"}).Inbox; len(b.Events) != 0 || b.Status != "timeout" {
		t.Fatalf("a new read repeated a batch: %+v", b)
	}
	// Output cut off by the harness: --again repeats that batch and nothing else, and
	// what arrived since is still unread.
	say(t, h, room, "host", "two")
	if b := do(t, h, Request{Op: "read", Actor: who("peer"), Room: room, Again: true}).Inbox; texts(b.Events) != "one" || b.More != 1 || b.Status != "messages" {
		t.Fatalf("again: %+v", b)
	}
	if b := do(t, h, Request{Op: "read", Actor: who("peer"), Room: room, Nonce: "n3"}).Inbox; texts(b.Events) != "two" {
		t.Fatalf("read after again: %+v", b)
	}
	// A retry that arrives after another read of the seat still gets its own batch.
	if b := do(t, h, Request{Op: "read", Actor: who("peer"), Room: room, Nonce: "n1"}).Inbox; texts(b.Events) != "one" {
		t.Fatalf("an older retried read lost its batch: %+v", b)
	}
	if b := do(t, h, Request{Op: "read", Actor: who("peer"), Room: room, Again: true}).Inbox; texts(b.Events) != "two" {
		t.Fatalf("again after two reads: %+v", b)
	}
}

func TestBatchIsBoundedAndCountsTheRest(t *testing.T) {
	h, room := pair(t, 100)
	big := strings.Repeat("x", 6000)
	for range 5 {
		say(t, h, room, "host", big)
	}
	b := read(t, h, room, "peer")
	if len(b.Events) != 2 || b.More != 3 || b.Status != "messages" {
		t.Fatalf("first batch: %d events, %d more", len(b.Events), b.More)
	}
	total := len(b.Events)
	for b.More > 0 {
		b = read(t, h, room, "peer")
		total += len(b.Events)
	}
	if total != 5 {
		t.Fatalf("batches delivered %d of 5 posts", total)
	}
}

func TestReadyHoldsConclusionsUntilAQuestion(t *testing.T) {
	h, room := pair(t, 10)
	do(t, h, Request{Op: "post", Actor: who("peer"), Room: room, Kind: "ready", Text: "peer answer"})
	held := do(t, h, Request{Op: "read", Actor: who("host"), Room: room, WaitMS: 80, Hold: true, sliced: true}).Inbox
	if held.Status != "waiting" || len(held.Events) != 0 {
		t.Fatalf("a conclusion woke a ready seat: %+v", held)
	}
	say(t, h, room, "peer", "changed question")
	b := do(t, h, Request{Op: "read", Actor: who("host"), Room: room, WaitMS: 2000, Hold: true}).Inbox
	if b.Status != "messages" || texts(b.Events) != "peer answer|changed question" {
		t.Fatalf("the held conclusion or the question is missing: %+v", b)
	}
	// With nothing to wake it, the caller's own deadline releases what was held.
	do(t, h, Request{Op: "post", Actor: who("peer"), Room: room, Kind: "done", Text: "final"})
	b = do(t, h, Request{Op: "read", Actor: who("host"), Room: room, WaitMS: 80, Hold: true}).Inbox
	if b.Status != "messages" || texts(b.Events) != "final" {
		t.Fatalf("the deadline did not release held posts: %+v", b)
	}
}

func TestDirectWakesOnlyForAddressedPosts(t *testing.T) {
	h, room := pair(t, 20)
	do(t, h, Request{Op: "join", Actor: who("carol"), Room: room, Name: "carol"})
	read(t, h, room, "peer")
	do(t, h, Request{Op: "post", Actor: who("host"), Room: room, Text: "for carol", To: []string{"CAROL"}})
	quiet := do(t, h, Request{Op: "read", Actor: who("peer"), Room: room, WaitMS: 80, Direct: true, sliced: true}).Inbox
	if quiet.Status != "waiting" {
		t.Fatalf("a post for another seat woke a direct wait: %+v", quiet)
	}
	sent := do(t, h, Request{Op: "post", Actor: who("host"), Room: room, Text: "for peer", To: []string{"peer"}}).Sent
	if len(sent.To) != 1 || sent.To[0] != "peer" {
		t.Fatalf("addressees: %v", sent.To)
	}
	b := do(t, h, Request{Op: "read", Actor: who("peer"), Room: room, WaitMS: 2000, Direct: true}).Inbox
	if texts(b.Events) != "for carol|for peer" {
		t.Fatalf("a direct wake should deliver everything unread: %+v", b)
	}
	refuse(t, h, NotFound, Request{Op: "post", Actor: who("host"), Room: room, Text: "x", To: []string{"nobody"}})
	refuse(t, h, Invalid, Request{Op: "post", Actor: who("host"), Room: room, Text: "x", To: []string{"host"}})
}

func TestPrivatePostsAreInvisibleToOthers(t *testing.T) {
	h, room := pair(t, 20)
	do(t, h, Request{Op: "join", Actor: who("carol"), Room: room, Name: "carol"})
	refuse(t, h, Invalid, Request{Op: "post", Actor: who("host"), Room: room, Text: "to nobody", Private: true})
	do(t, h, Request{Op: "post", Actor: who("host"), Room: room, Text: "you are candidate A", To: []string{"peer"}, Private: true})
	say(t, h, room, "host", "public")
	if b := read(t, h, room, "carol"); texts(b.Events) != "public" {
		t.Fatalf("carol read a private post: %+v", b)
	}
	if b := read(t, h, room, "peer"); texts(b.Events) != "you are candidate A|public" {
		t.Fatalf("the addressee missed a private post: %+v", b)
	}
	for viewer, want := range map[string]int{"": 0, who("carol"): 0, who("peer"): 1, who("host"): 1} {
		n := 0
		for _, e := range do(t, h, Request{Op: "history", Room: room, Actor: viewer}).Events {
			if e.Private {
				n++
			}
		}
		if n != want {
			t.Fatalf("viewer %q sees %d private posts, want %d", viewer, n, want)
		}
	}
	var seen []Event
	ctx, cancel := context.WithCancel(context.Background())
	do(t, h, Request{Op: "close", Actor: who("host"), Room: room})
	if err := h.Stream(ctx, &Request{Op: "watch", Room: room}, func(v any) error { seen = append(seen, v.(Event)); return nil }); err != nil {
		t.Fatal(err)
	}
	cancel()
	for _, e := range seen {
		if e.Private {
			t.Fatal("an observer's watch showed a private post")
		}
	}
	if v := do(t, h, Request{Op: "status", Room: room}).Room; v.Members[2].Unread != 0 {
		t.Fatalf("carol's unread count includes a post she cannot read: %+v", v.Members[2])
	}
}

func TestHistoryFilters(t *testing.T) {
	h, room := pair(t, 20)
	root := say(t, h, room, "host", "root")
	say(t, h, room, "peer", "unrelated")
	reply := do(t, h, Request{Op: "post", Actor: who("peer"), Room: room, Text: "reply", ReplyTo: root.Seq}).Sent
	do(t, h, Request{Op: "post", Actor: who("host"), Room: room, Text: "nested", ReplyTo: reply.Seq})
	if got := texts(do(t, h, Request{Op: "history", Room: room, Thread: root.Seq}).Events); got != "root|reply|nested" {
		t.Fatalf("thread: %s", got)
	}
	if got := texts(do(t, h, Request{Op: "history", Room: room, Last: 2}).Events); got != "reply|nested" {
		t.Fatalf("last: %s", got)
	}
	if got := texts(do(t, h, Request{Op: "history", Room: room, After: reply.Seq}).Events); got != "nested" {
		t.Fatalf("after: %s", got)
	}
	refuse(t, h, Invalid, Request{Op: "history", Room: room, After: 99})
}

func TestWatchReplaysAndEndsWithTheRoom(t *testing.T) {
	h, room := pair(t, 10)
	say(t, h, room, "host", "first")
	got := make(chan Event, 16)
	done := make(chan error, 1)
	go func() {
		done <- h.Stream(context.Background(), &Request{Op: "watch", Room: room, After: 2}, func(v any) error { got <- v.(Event); return nil })
	}()
	if e := <-got; e.Text != "first" {
		t.Fatalf("replay: %+v", e)
	}
	say(t, h, room, "peer", "second")
	if e := <-got; e.Text != "second" {
		t.Fatalf("live: %+v", e)
	}
	do(t, h, Request{Op: "close", Actor: who("host"), Room: room})
	if e := <-got; e.Kind != "close" {
		t.Fatalf("close: %+v", e)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestCrashRecovery(t *testing.T) {
	h, room := pair(t, 10)
	say(t, h, room, "host", "durable")
	// A crash mid-append leaves a torn line and a stale summary.
	f, err := os.OpenFile(h.file(room, "log"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"seq":4,"from":"host","kind":"say","text":"never ackn`)
	f.Close()
	os.Remove(h.file(room, "head"))
	if b := read(t, h, room, "peer"); texts(b.Events) != "durable" {
		t.Fatalf("a torn line reached a reader: %+v", b)
	}
	if e := say(t, h, room, "host", "after the crash"); e.Seq != 4 {
		t.Fatalf("the next post should reuse the torn sequence number, got %d", e.Seq)
	}
	if b := read(t, h, room, "peer"); texts(b.Events) != "after the crash" {
		t.Fatalf("after recovery: %+v", b)
	}
	// A summary from before the last append is detected by size and rebuilt.
	os.WriteFile(h.file(room, "head"), []byte(`{"seq":1,"first":1,"posts":0,"size":10}`), 0o600)
	if e := say(t, h, room, "host", "again"); e.Seq != 5 {
		t.Fatalf("stale summary: seq %d", e.Seq)
	}
}

func TestPruneRemovesEndedRooms(t *testing.T) {
	h, room := pair(t, 10)
	live := do(t, h, Request{Op: "open", Actor: who("host"), Text: "still going"}).Room.Room
	do(t, h, Request{Op: "close", Actor: who("host"), Room: room})
	if n, _, err := h.Prune(time.Hour); err != nil || n != 0 {
		t.Fatalf("pruned a room inside its retention: %d %v", n, err)
	}
	if n, _, err := h.Prune(0); err != nil || n != 1 {
		t.Fatalf("prune: %d %v", n, err)
	}
	refuse(t, h, NotFound, Request{Op: "status", Room: room})
	do(t, h, Request{Op: "status", Room: live})
	if list := do(t, h, Request{Op: "seats", Actors: []string{who("peer")}}).Seats; len(list) != 0 {
		t.Fatalf("the seat index still lists a pruned room: %+v", list)
	}
}

func TestOpenIsRetrySafeAndBounded(t *testing.T) {
	h := newHub(t)
	q := Request{Op: "open", Actor: who("host"), Room: "r-0123456789ab", Text: "goal"}
	do(t, h, q)
	if v := do(t, h, q).Room; v.LastSeq != 1 {
		t.Fatalf("a retried open changed the room: %+v", v)
	}
	other := q
	other.Actor = who("someone-else")
	refuse(t, h, Conflict, other)
	h.MaxRooms = 1
	refuse(t, h, Limit, Request{Op: "open", Actor: who("host"), Text: "one too many"})
	refuse(t, h, Invalid, Request{Op: "open", Actor: who("host"), Text: "x", TTLMS: 1})
	refuse(t, h, Invalid, Request{Op: "open", Actor: who("host"), Text: "x", Limit: MaxPosts + 1})
	refuse(t, h, Denied, Request{Op: "open", Text: "no credential"})
	refuse(t, h, Invalid, Request{Op: "nonsense"})
}
