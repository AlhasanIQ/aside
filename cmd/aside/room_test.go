package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func seats(t *testing.T, limit int) (*store, *store, *room) {
	t.Helper()
	t.Setenv("ASIDE_HOME", t.TempDir()+"/store")
	s, err := localStore()
	if err != nil {
		t.Fatal(err)
	}
	s.actor = "host-id"
	s.thread = "t3-host"
	r, err := s.create("check the boundary", limit, time.Hour, false)
	if err != nil {
		t.Fatal(err)
	}
	p := &store{root: s.root, actor: "peer-id", thread: "t3-peer"}
	if _, err = p.join(r.ID, "peer"); err != nil {
		t.Fatal(err)
	}
	return s, p, r
}
func TestParallelPublishAndLostReceipt(t *testing.T) {
	s, p, r := seats(t, 100)
	const n = 24
	var g sync.WaitGroup
	for i := 0; i < n; i++ {
		g.Add(1)
		go func(i int) {
			defer g.Done()
			_, err := p.post(r.ID, "say", fmt.Sprintf("finding %d", i), "", 0)
			if err != nil {
				t.Error(err)
			}
		}(i)
	}
	g.Wait()
	retry := func() (event, error) { return p.post(r.ID, "say", "same finding", "same invocation", 1) }
	first, err := retry()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.closeRoom(r.ID); err != nil {
		t.Fatal(err)
	}
	again, err := retry()
	if err != nil || again.Seq != first.Seq {
		t.Fatalf("retry: %#v %v", again, err)
	}
	if _, err = p.post(r.ID, "say", "conflict", "same invocation", 1); err == nil {
		t.Fatal("accepted a conflicting retry")
	}
	b, _, err := s.inbox(r.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != "closed" || len(b.Events) != n+1 {
		t.Fatalf("lost or duplicated events: %#v", b)
	}
	state, err := s.load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i, e := range state.Events {
		if e.Seq != i+1 {
			t.Fatalf("sequence %d at %d", e.Seq, i)
		}
	}
	b, _, err = s.inbox(r.ID, false)
	if err != nil || len(b.Events) != 0 {
		t.Fatalf("repeated inbox: %#v %v", b, err)
	}
	if _, err = p.post(r.ID, "say", "too late", "", 0); err == nil {
		t.Fatal("posted to closed room")
	}
}
func TestWaitingInboxWakesOnDataAndExpiry(t *testing.T) {
	s, p, r := seats(t, 3)
	_, _, _ = p.inbox(r.ID, false)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	type observation struct {
		b   batch
		err error
	}
	result := make(chan observation, 1)
	go func() { b, err := p.next(ctx, r.ID, time.Second, false); result <- observation{b, err} }()
	if _, err := s.post(r.ID, "say", "a mid-run update", "", 0); err != nil {
		t.Fatal(err)
	}
	got := <-result
	if got.err != nil || got.b.Status != "messages" || len(got.b.Events) != 1 || got.b.Events[0].Text != "a mid-run update" {
		t.Fatalf("wait lost published event: %#v", got)
	}
	if _, err := s.edit(r.ID, func(x *room) (bool, error) { x.Expires = time.Now().Add(60 * time.Millisecond); return true, nil }); err != nil {
		t.Fatal(err)
	}
	b, err := p.next(ctx, r.ID, time.Second, false)
	if err != nil || b.Status != "expired" {
		t.Fatalf("expiry: %#v %v", b, err)
	}
}
func TestMembershipLimitsAndFinish(t *testing.T) {
	s, p, r := seats(t, 1)
	other := &store{root: s.root, actor: "third"}
	if _, err := other.join(r.ID, "PEER"); err == nil {
		t.Fatal("conflicting handle accepted")
	}
	if _, err := other.post(r.ID, "say", "unjoined", "", 0); err == nil {
		t.Fatal("unjoined send")
	}
	if _, err := p.post(r.ID, "say", "bad reference", "", 50); err == nil {
		t.Fatal("invalid reply accepted")
	}
	if _, err := p.post(r.ID, "say", "finding", "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.post(r.ID, "say", "out of budget", "", 0); err == nil {
		t.Fatal("budget ignored")
	}
	if _, err := p.post(r.ID, "done", "answer", "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := p.closeRoom(r.ID); err == nil {
		t.Fatal("peer closed room")
	}
	if _, err := s.resolve("../rooms"); err == nil {
		t.Fatal("invalid room id accepted")
	}
	if err := validText("hello\033[2J"); err == nil {
		t.Fatal("terminal escape accepted")
	}
}
func TestWatchReplayAndResume(t *testing.T) {
	s, p, r := seats(t, 10)
	for _, text := range []string{"first", "second"} {
		if _, err := p.post(r.ID, "say", text, "", 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.closeRoom(r.ID); err != nil {
		t.Fatal(err)
	}
	var rows []event
	if err := s.watch(context.Background(), r.ID, 3, func(e event) error { rows = append(rows, e); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Text != "second" || rows[1].Kind != "close" {
		t.Fatal(rows)
	}
}
func TestNativeIdentityAndRoomBinding(t *testing.T) {
	t.Setenv("ASIDE_HOME", t.TempDir()+"/store")
	t.Setenv("T3CODE_THREAD_ID", "t3-a")
	a, err := localStore()
	if err != nil {
		t.Fatal(err)
	}
	r, err := a.create("one", 2, time.Hour, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("T3CODE_THREAD_ID", "t3-b")
	b, err := localStore()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ASIDE_ROOM", "")
	if _, err = b.resolve(""); err == nil {
		t.Fatal("another session inherited binding")
	}
	if _, err = b.join(r.ID, "b"); err != nil {
		t.Fatal(err)
	}
	id, err := b.resolve("")
	if err != nil || id != r.ID {
		t.Fatalf("%s %v", id, err)
	}
	info, err := os.Stat(b.dir(id) + "/room.json")
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("journal must be private")
	}
	if err = validText(strings.Repeat("x", maxBody+1)); err == nil {
		t.Fatal("oversize message")
	}
}

func TestReadyHoldsPeerResultsForNextQuestion(t *testing.T) {
	host, peer, r := seats(t, 10)
	if _, err := peer.post(r.ID, "ready", "peer answer", "", 0); err != nil {
		t.Fatal(err)
	}
	pending, state, err := host.inbox(r.ID, true)
	if err != nil || len(pending.Events) != 0 || pending.Status != "waiting" || state.person(host.actor).Seen >= len(state.Events) {
		t.Fatalf("ready consumed an unsolicited conclusion: %#v %v", pending, err)
	}
	if _, err = peer.post(r.ID, "say", "changed question", "", 0); err != nil {
		t.Fatal(err)
	}
	b, err := host.next(context.Background(), r.ID, time.Second, true)
	if err != nil || b.Status != "messages" || len(b.Events) != 2 || b.Events[0].Kind != "ready" || b.Events[1].Kind != "say" {
		t.Fatalf("missing held conclusion or question: %#v %v", b, err)
	}
	if _, err = peer.post(r.ID, "done", "", "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err = host.closeRoom(r.ID); err != nil {
		t.Fatal(err)
	}
	b, err = host.next(context.Background(), r.ID, time.Second, true)
	if err != nil || b.Status != "closed" || len(b.Events) != 1 || b.Events[0].Kind != "done" {
		t.Fatalf("held result on close: %#v %v", b, err)
	}
}

func TestMessageFlagsAfterText(t *testing.T) {
	f := flag.NewFlagSet("ready", flag.ContinueOnError)
	wait := f.Duration("wait", time.Minute, "")
	reply := f.Int("reply-to", 0, "")
	args := []string{"--reply-to", "7", "flagged [4,7]", "--wait", "30s", "--", "--literal"}
	if err := parseFlags(f, args); err != nil {
		t.Fatal(err)
	}
	if *wait != 30*time.Second || *reply != 7 || strings.Join(f.Args(), " ") != "flagged [4,7] --literal" {
		t.Fatalf("flags leaked into the posted body: %v %v %q", *wait, *reply, f.Args())
	}
}

func TestCLIJoinAndSendDrainTheCorrectInbox(t *testing.T) {
	t.Setenv("ASIDE_HOME", t.TempDir()+"/store")
	t.Setenv("ASIDE_ROOM", "")
	call := func(actor string, args ...string) string {
		t.Helper()
		t.Setenv("T3CODE_THREAD_ID", actor)
		output, err := os.CreateTemp(t.TempDir(), "stdout")
		if err != nil {
			t.Fatal(err)
		}
		defer output.Close()
		previous := os.Stdout
		os.Stdout = output
		defer func() { os.Stdout = previous }()
		if err := run(context.Background(), args); err != nil {
			t.Fatal(err)
		}
		result, err := os.ReadFile(output.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(result)
	}
	var opened struct{ Room string }
	if err := json.Unmarshal([]byte(call("host", "--json", "open", "debate")), &opened); err != nil {
		t.Fatal(err)
	}
	call("host", "say", "first finding")
	join := call("peer", "join", opened.Room, "guest")
	if !strings.Contains(join, "#2 host  first finding") {
		t.Fatalf("missing join backfill: %q", join)
	}
	call("host", "say", "second finding")
	sent := call("peer", "say", "independent answer", "--reply-to", "2")
	if !strings.HasPrefix(sent, "Sent #5") || !strings.Contains(sent, "second finding") || strings.Contains(sent, "first finding") || strings.Contains(sent, "independent answer") {
		t.Fatalf("send receipt or pending inbox: %q", sent)
	}
	var parked struct {
		Sent  *event
		Inbox batch
	}
	if err := json.Unmarshal([]byte(call("peer", "--json", "ready", "--wait", "0s")), &parked); err != nil || parked.Sent != nil || parked.Inbox.Status != "timeout" {
		t.Fatalf("bare ready should only listen: %#v %v", parked, err)
	}
	hist := call("host", "history", "--after", "5")
	if hist != "" {
		t.Fatalf("bare ready repeated a post: %q", hist)
	}
	if next := call("peer", "next", "--wait", "0s"); next != "timeout\n" {
		t.Fatalf("repeated inbox: %q", next)
	}
}

func TestExplicitActorScopesAnInheritedSession(t *testing.T) {
	t.Setenv("ASIDE_HOME", t.TempDir()+"/store")
	t.Setenv("T3CODE_THREAD_ID", "enclosing")
	t.Setenv("ASIDE_ACTOR", "")
	host, err := localStore()
	if err != nil {
		t.Fatal(err)
	}
	r, err := host.create("test", 4, time.Minute, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ASIDE_ACTOR", "peer")
	peer, err := localStore()
	if err != nil {
		t.Fatal(err)
	}
	if peer.actor == host.actor || peer.thread != "" || host.thread != "enclosing" {
		t.Fatal("alias must have an independent seat and no shared steer target")
	}
	if _, err := peer.join(r.ID, "alias"); err != nil {
		t.Fatal(err)
	}
	resumed, err := localStore()
	if err != nil || resumed.actor != peer.actor {
		t.Fatal("alias lost its identity")
	}
	t.Setenv("T3CODE_THREAD_ID", "another-thread")
	other, err := localStore()
	if err != nil || other.actor == peer.actor {
		t.Fatal("alias escaped its enclosing thread")
	}
}

func TestSendAdvancesOnlyACaughtUpCursor(t *testing.T) {
	host, peer, r := seats(t, 4)
	if _, _, err := host.inbox(r.ID, false); err != nil {
		t.Fatal(err)
	}
	own, err := host.post(r.ID, "say", "first", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	state, err := host.load(r.ID)
	if err != nil || state.person(host.actor).Seen != own.Seq {
		t.Fatal("sender requires a redundant cursor write")
	}
	pending, err := peer.post(r.ID, "say", "peer finding", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := host.post(r.ID, "say", "second", "", 0); err != nil {
		t.Fatal(err)
	}
	b, _, err := host.inbox(r.ID, false)
	if err != nil || len(b.Events) != 1 || b.Events[0].Seq != pending.Seq {
		t.Fatalf("skipped unread peer evidence: %#v %v", b, err)
	}
}
