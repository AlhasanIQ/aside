package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"github.com/AlhasanIQ/aside/internal/hub"
	asideguide "github.com/AlhasanIQ/aside/skills/aside"
)

type app struct {
	id  *ident
	c   client
	f   *flags
	cmd string
	out io.Writer
}

// seat finds the seat this call acts as: --seat, or the one seat this session remembers.
func (a *app) seat(ctx context.Context) (seatRef, string, error) {
	if a.f.seat != "" {
		ref, err := parseSeat(a.f.seat)
		if err != nil {
			return ref, "", err
		}
		if a.f.room != "" && a.f.room != ref.room {
			return ref, "", usagef("--room %s and --seat %s name different rooms", a.f.room, ref)
		}
		actor, err := a.id.actor(ref.room, ref.name)
		if err != nil || a.id.participant == "" {
			return ref, actor, err
		}
		// A participant has one seat in a room whatever name is written: refuse a name that is not it.
		if res, serr := a.c.do(ctx, &hub.Request{Op: "status", Room: ref.room, Actor: actor}); serr == nil && res.Room.Seat != "" && !strings.EqualFold(res.Room.Seat, ref.name) {
			return ref, "", usagef("participant %s sits in %s as %s, not %s", a.id.participant, ref.room, res.Room.Seat, ref.name)
		}
		return ref, actor, nil
	}
	if a.f.room != "" && !hub.ValidRoom(a.f.room) {
		return seatRef{}, "", usagef("invalid room %q", a.f.room)
	}
	// Which seats this session holds depends on the hub. If the hub cannot be asked, say that,
	// not that there are no seats.
	if _, err := a.id.hubScope(); err != nil {
		return seatRef{}, "", err
	}
	var held []seatRef
	for _, s := range a.id.held() {
		if a.f.room == "" || s.room == a.f.room {
			held = append(held, s)
		}
	}
	if len(held) == 0 && a.id.participant != "" && a.f.room != "" {
		held = []seatRef{{room: a.f.room}} // a participant's credential does not depend on its seat name
	}
	if len(held) > 1 {
		held = a.live(ctx, held)
	}
	switch {
	case len(held) == 1:
		actor, err := a.id.actor(held[0].room, held[0].name)
		return held[0], actor, err
	case len(held) > 1:
		names := make([]string, len(held))
		for i, s := range held {
			names[i] = s.String()
		}
		return seatRef{}, "", usagef("this session holds several seats (%s); say which with --seat ROOM/NAME", strings.Join(names, ", "))
	case a.id.session == "":
		return seatRef{}, "", usagef("no seat selected: add --seat ROOM/NAME (join and open print it). This shell has no session id for Aside to remember a seat by")
	case a.f.room != "":
		return seatRef{}, "", usagef("this session has no seat in %s: take one with aside join %s NAME, or add --seat %s/NAME if you already did", a.f.room, a.f.room, a.f.room)
	}
	return seatRef{}, "", usagef("this session has no seat yet: start with aside open \"goal\" or aside join ROOM NAME, or add --seat ROOM/NAME")
}

// live drops remembered seats whose room has ended, so an old conversation never makes a new one ambiguous.
func (a *app) live(ctx context.Context, held []seatRef) []seatRef {
	var out []seatRef
	for _, s := range held {
		actor, err := a.id.actor(s.room, s.name)
		if err != nil {
			return held
		}
		res, err := a.c.do(ctx, &hub.Request{Op: "status", Room: s.room, Actor: actor})
		var he *hub.Error
		switch {
		case errors.As(err, &he) && he.Code == hub.NotFound:
			a.id.forget(s)
			continue
		case err != nil:
			out = append(out, s) // the hub is unreachable: do not guess
			continue
		}
		ended := res.Room.Status != "open"
		for _, m := range res.Room.Members {
			if m.Name == res.Room.Seat && m.State == "done" {
				ended = true
			}
		}
		if ended {
			a.id.forget(s)
			continue
		}
		out = append(out, s)
	}
	return out
}

// reader finds the room a read-only command is about, and a seat credential if the caller has one there.
func (a *app) reader(ctx context.Context) (room, actor string, err error) {
	ref, actor, err := a.seat(ctx)
	if err == nil {
		return ref.room, actor, nil
	}
	if a.f.seat == "" && a.f.room != "" && hub.ValidRoom(a.f.room) {
		return a.f.room, "", nil // an observer
	}
	return "", "", err
}

func (a *app) noArgs(args []string) error {
	if len(args) > 0 {
		return usagef("aside %s takes no arguments; got %q", a.cmd, strings.Join(args, " "))
	}
	return nil
}

func names(list string) []string {
	var out []string
	for _, n := range strings.Split(list, ",") {
		if n = strings.TrimSpace(n); n != "" {
			out = append(out, n)
		}
	}
	return out
}

func runOpen(ctx context.Context, a *app, args []string) error {
	goal, err := body(args)
	if err != nil {
		return err
	}
	if goal == "" {
		return usagef("aside %s needs the goal or question as text; see aside help %s", a.cmd, a.cmd)
	}
	if a.cmd == "open" {
		a.f.peers = 0
	} else if a.f.peers < 2 {
		return usagef("--peers is at least 2: a sealed round needs two seats to answer")
	}
	if !hub.ValidName(a.f.as) {
		return usagef("--as needs a seat name of 1-32 letters, digits, underscores or hyphens; got %q", a.f.as)
	}
	q := &hub.Request{Op: "open", Text: goal, Name: a.f.as, About: a.f.about, Via: a.id.via, Limit: a.f.limit,
		TTLMS: a.f.ttl.Milliseconds(), Board: a.f.board, Peers: a.f.peers}
	id := a.f.board
	if id == "" {
		var nonce [6]byte
		if _, err = rand.Read(nonce[:]); err != nil {
			return err
		}
		id = "r-" + hex.EncodeToString(nonce[:])
		q.Room = id
	}
	ref := seatRef{id, a.f.as}
	if q.Actor, err = a.id.actor(id, ref.name); err != nil {
		return err
	}
	res, err := a.c.do(ctx, q)
	if err != nil {
		return err
	}
	ref.name = res.Room.Seat
	remembered := a.id.remember(ref)
	if a.f.json {
		return a.json(joined{View: res.Room, SeatRef: ref.String(), Unread: []hub.Event{}})
	}
	a.view(res.Room)
	fmt.Fprintf(a.out, "Invite a seat with: aside join %s NAME\n", id)
	if a.f.peers > 0 {
		fmt.Fprintf(a.out, "Give %d independent peers the same question and this room. Each runs aside join, tests alone, then aside submit. aside guide has the protocol.\n", a.f.peers)
	}
	a.seatHint(ref, remembered)
	return nil
}

type joined struct {
	*hub.View
	SeatRef string      `json:"seat_ref"`
	Unread  []hub.Event `json:"unread"`
	More    int         `json:"more,omitempty"`
}

// seatHint ends join and open with the one thing an agent must carry forward.
func (a *app) seatHint(ref seatRef, remembered bool) {
	if remembered {
		fmt.Fprintf(a.out, "Your seat is %s, remembered for this session. --seat %s selects it from anywhere.\n", ref, ref)
		return
	}
	fmt.Fprintf(a.out, "Your seat is %s. Add --seat %s to every later aside command: this shell has no session id to remember it by.\n", ref, ref)
}

func runJoin(ctx context.Context, a *app, args []string) error {
	if len(args) != 2 {
		return usagef("usage: aside join ROOM NAME")
	}
	ref := seatRef{args[0], args[1]}
	if !hub.ValidRoom(ref.room) {
		return usagef("invalid room %q: a room is r- and 12 hex digits, a board is its name", ref.room)
	}
	if !hub.ValidName(ref.name) {
		return usagef("invalid seat name %q: use 1-32 letters, digits, underscores or hyphens", ref.name)
	}
	actor, err := a.id.actor(ref.room, ref.name)
	if err != nil {
		return err
	}
	known := a.id.participant != ""
	for _, s := range a.id.held() {
		known = known || (s.room == ref.room && strings.EqualFold(s.name, ref.name))
	}
	// A session that took the seat, a participant and a board seat come back to it. Anyone else
	// asking for a seat that exists may be a second agent given the same name, and is refused.
	res, err := a.c.do(ctx, &hub.Request{Op: "join", Room: ref.room, Name: ref.name, About: a.f.about, Via: a.id.via, Actor: actor,
		Observer: a.f.observer, Resume: known})
	if err != nil {
		return err
	}
	inbox := res.Inbox
	if res.Resumed {
		r, err := a.c.do(ctx, &hub.Request{Op: "read", Room: ref.room, Actor: actor})
		if err != nil {
			return err
		}
		inbox = r.Inbox
		// Describe the room as of the posts just read, not as it was before them. The posts
		// are already taken from the inbox, so a description that cannot be had does not stop them.
		if st, err := a.c.do(ctx, &hub.Request{Op: "status", Room: ref.room, Actor: actor}); err == nil {
			res.Room = st.Room
		} else if v := res.Room; inbox.Phase == "blind" {
			v.Phase, v.Pending = "blind", inbox.Pending
		} else {
			ended := inbox.Status == "closed" || inbox.Status == "expired"
			if ended {
				v.Status = inbox.Status
			}
			if v.Phase == "blind" {
				// No longer sealed: revealed, or ended with answers missing.
				if v.Phase, v.Pending = "discussion", nil; ended {
					v.Phase = "incomplete"
				}
			}
		}
	}
	ref.name = res.Room.Seat
	remembered := a.id.remember(ref)
	if a.f.json {
		return a.json(joined{View: res.Room, SeatRef: ref.String(), Unread: inbox.Events, More: inbox.More})
	}
	a.view(res.Room)
	for _, e := range inbox.Events {
		a.event(e, false)
	}
	if inbox.More > 0 {
		fmt.Fprintf(a.out, "-- %d more unread: run aside next\n", inbox.More)
	}
	a.seatHint(ref, remembered)
	return nil
}

func runStatus(ctx context.Context, a *app, args []string) error {
	if err := a.noArgs(args); err != nil {
		return err
	}
	room, actor, err := a.reader(ctx)
	if err != nil {
		return err
	}
	res, err := a.c.do(ctx, &hub.Request{Op: "status", Room: room, Actor: actor})
	if err != nil {
		return err
	}
	if a.f.json {
		return a.json(res.Room)
	}
	a.view(res.Room)
	return nil
}

func runClose(ctx context.Context, a *app, args []string) error {
	if err := a.noArgs(args); err != nil {
		return err
	}
	ref, actor, err := a.seat(ctx)
	if err != nil {
		return err
	}
	res, err := a.c.do(ctx, &hub.Request{Op: "close", Room: ref.room, Actor: actor})
	if err != nil {
		return err
	}
	a.id.forget(ref)
	if a.f.json {
		return a.json(res.Room)
	}
	a.view(res.Room)
	return nil
}

// wait is how long a waiting command blocks: --wait, or the default bound.
func (a *app) wait(fallback time.Duration) time.Duration {
	if a.f.wait.set {
		return a.f.wait.d
	}
	return fallback
}

func runPost(ctx context.Context, a *app, args []string) error {
	text, err := body(args)
	if err != nil {
		return err
	}
	if a.cmd == "say" && text == "" {
		return usagef("aside say needs text: aside say \"...\", or - to read it from stdin")
	}
	ref, actor, err := a.seat(ctx)
	if err != nil {
		return err
	}
	var sent *hub.Event
	if a.cmd == "ready" && text == "" {
		if a.f.key != "" || a.f.reply != 0 || a.f.to != "" || a.f.private {
			return usagef("--key, --reply-to, --to and --private need text to post")
		}
	} else {
		res, err := a.c.do(ctx, &hub.Request{Op: "post", Room: ref.room, Actor: actor, Kind: a.cmd, Text: text, Key: a.f.key,
			ReplyTo: a.f.reply, To: names(a.f.to), Private: a.f.private})
		if err != nil {
			return err
		}
		sent = res.Sent
		if !a.f.json {
			fmt.Fprintf(a.out, "Sent #%d to %s as %s.\n", sent.Seq, ref.room, sent.From)
		}
	}
	if a.cmd == "done" {
		a.id.forget(ref)
		if a.f.json {
			return a.json(map[string]any{"sent": sent})
		}
		return nil
	}
	wait := a.wait(0)
	if a.cmd == "ready" {
		wait = a.wait(defaultWait)
	}
	res, err := a.c.do(ctx, &hub.Request{Op: "read", Room: ref.room, Actor: actor, WaitMS: wait.Milliseconds(), Hold: a.cmd == "ready"})
	if err != nil {
		if sent != nil {
			return fmt.Errorf("sent #%d, but reading the inbox failed: %w", sent.Seq, err)
		}
		return err
	}
	if a.f.json {
		return a.json(map[string]any{"sent": sent, "inbox": res.Inbox})
	}
	if sent != nil && wait == 0 && res.Inbox.Status == "timeout" {
		return nil // a plain say with nothing waiting: the receipt is the whole answer
	}
	a.batch(res.Inbox)
	return nil
}

func runNext(ctx context.Context, a *app, args []string) error {
	if err := a.noArgs(args); err != nil {
		return err
	}
	ref, actor, err := a.seat(ctx)
	if err != nil {
		return err
	}
	wait := a.wait(defaultWait)
	if a.f.again && !a.f.wait.set {
		wait = 0
	}
	res, err := a.c.do(ctx, &hub.Request{Op: "read", Room: ref.room, Actor: actor, WaitMS: wait.Milliseconds(), Direct: a.f.direct, Again: a.f.again})
	if err != nil {
		return err
	}
	if a.f.json {
		return a.json(res.Inbox)
	}
	a.batch(res.Inbox)
	return nil
}

func runRound(ctx context.Context, a *app, args []string) error {
	text, err := body(args)
	if err != nil {
		return err
	}
	if text == "" {
		return usagef("aside round needs the question as text")
	}
	ref, actor, err := a.seat(ctx)
	if err != nil {
		return err
	}
	res, err := a.c.do(ctx, &hub.Request{Op: "round", Room: ref.room, Actor: actor, Text: text, To: names(a.f.of)})
	if err != nil {
		return err
	}
	if a.f.json {
		return a.json(res.Room)
	}
	fmt.Fprintf(a.out, "Sealed round started in %s. Answers stay hidden until %s have submitted; aside reveal ends it early.\n", ref.room, strings.Join(res.Room.Pending, ", "))
	return nil
}

func runSubmit(ctx context.Context, a *app, args []string) error {
	ref, actor, err := a.seat(ctx)
	if err != nil {
		return err
	}
	if a.f.show {
		if err = a.noArgs(args); err != nil {
			return err
		}
		res, err := a.c.do(ctx, &hub.Request{Op: "submit", Room: ref.room, Actor: actor, Show: true})
		if err != nil {
			return err
		}
		if a.f.json {
			return a.json(map[string]string{"room": ref.room, "text": res.Text})
		}
		fmt.Fprintln(a.out, res.Text)
		return nil
	}
	text, err := body(args)
	if err != nil {
		return err
	}
	if text == "" {
		return usagef("aside submit needs your answer as text, or --show to print the one you recorded")
	}
	// The answer is for the round that is open now. If the request is delayed past the end
	// of that round, it must not become an answer to the next one.
	round, gen, err := a.round(ctx, ref.room, actor)
	if err != nil {
		return err
	}
	res, err := a.c.do(ctx, &hub.Request{Op: "submit", Room: ref.room, Actor: actor, Text: text, Round: round, Gen: gen})
	if err != nil {
		return err
	}
	if a.f.json {
		return a.json(map[string]any{"room": ref.room, "phase": res.Room.Phase, "pending": res.Room.Pending})
	}
	if res.Room.Phase == "discussion" {
		fmt.Fprintln(a.out, "Answer recorded. Every answer is in: read them with aside next.")
		return nil
	}
	fmt.Fprintln(a.out, "Answer recorded and sealed. Wait for the others with aside next. If it returns while its last line still says the round is sealed, run it again.")
	return nil
}

// round finds the question of the room's latest sealed round, by its post number, and the
// room's own random mark. A request that carries both cannot act on any other round.
func (a *app) round(ctx context.Context, room, actor string) (seq int, gen string, err error) {
	res, err := a.c.do(ctx, &hub.Request{Op: "status", Room: room, Actor: actor})
	if err != nil {
		return 0, "", err
	}
	if res.Room.Round == 0 {
		// Sent without a question to name, the request could act on a round that begins later.
		return 0, "", &hub.Error{Code: hub.Invalid, Msg: fmt.Sprintf("%s has had no sealed round; post with aside say", room)}
	}
	return res.Room.Round, res.Room.Gen, nil
}

func runReveal(ctx context.Context, a *app, args []string) error {
	if err := a.noArgs(args); err != nil {
		return err
	}
	ref, actor, err := a.seat(ctx)
	if err != nil {
		return err
	}
	round, gen, err := a.round(ctx, ref.room, actor)
	if err != nil {
		return err
	}
	res, err := a.c.do(ctx, &hub.Request{Op: "reveal", Room: ref.room, Actor: actor, Round: round, Gen: gen})
	if err != nil {
		return err
	}
	if a.f.json {
		return a.json(res.Room)
	}
	fmt.Fprintf(a.out, "Round revealed in %s. Read the answers with aside next.\n", ref.room)
	return nil
}

func runHistory(ctx context.Context, a *app, args []string) error {
	if err := a.noArgs(args); err != nil {
		return err
	}
	room, actor, err := a.reader(ctx)
	if err != nil {
		return err
	}
	res, err := a.c.do(ctx, &hub.Request{Op: "history", Room: room, Actor: actor, After: a.f.after, Last: a.f.last, Thread: a.f.thread})
	if err != nil {
		return err
	}
	for _, e := range res.Events {
		if a.f.json {
			if err = a.json(e); err != nil {
				return err
			}
			continue
		}
		a.event(e, true)
	}
	if res.More > 0 && !a.f.json {
		if a.f.after > 0 && len(res.Events) > 0 {
			fmt.Fprintf(a.out, "-- %d more not shown: continue with aside history --after %d\n", res.More, res.Events[len(res.Events)-1].Seq)
		} else {
			fmt.Fprintf(a.out, "-- %d older posts not shown: page through them with aside history --after N\n", res.More)
		}
	}
	return nil
}

func runWatch(ctx context.Context, a *app, args []string) error {
	if err := a.noArgs(args); err != nil {
		return err
	}
	room, actor, err := a.reader(ctx)
	if err != nil {
		return err
	}
	return a.c.stream(ctx, &hub.Request{Op: "watch", Room: room, Actor: actor, After: a.f.after}, func(v any) error {
		e := v.(hub.Event)
		if a.f.json {
			return a.json(e)
		}
		a.event(e, true)
		return nil
	})
}

// mine returns the credentials and labels of every seat this caller could list.
func (a *app) mine() (actors, labels []string, err error) {
	if a.id.participant != "" {
		actor, err := a.id.actor("", "")
		return []string{actor}, []string{a.id.participant}, err
	}
	if _, err := a.id.hubScope(); err != nil {
		return nil, nil, err
	}
	refs := a.id.held()
	if a.f.seat != "" {
		ref, err := parseSeat(a.f.seat)
		if err != nil {
			return nil, nil, err
		}
		refs = []seatRef{ref}
	}
	for _, s := range refs {
		actor, err := a.id.actor(s.room, s.name)
		if err != nil {
			return nil, nil, err
		}
		actors, labels = append(actors, actor), append(labels, "")
	}
	return actors, labels, nil
}

func runRooms(ctx context.Context, a *app, args []string) error {
	if err := a.noArgs(args); err != nil {
		return err
	}
	if a.f.wait.set && a.f.wait.d > 0 && !a.f.unread {
		return usagef("--wait needs --unread")
	}
	actors, labels, err := a.mine()
	if err != nil {
		return err
	}
	list := []hub.Seat{}
	if len(actors) > 0 {
		res, err := a.c.do(ctx, &hub.Request{Op: "seats", Actors: actors, Labels: labels, Unread: a.f.unread, WaitMS: a.wait(0).Milliseconds()})
		if err != nil {
			return err
		}
		if res.Seats != nil {
			list = res.Seats
		}
	}
	if a.f.json {
		return a.json(map[string]any{"rooms": list})
	}
	for _, s := range list {
		fmt.Fprintf(a.out, "%s/%s · %s · %d unread (%d for this seat) · %s\n", s.Room, s.Name, s.Status, s.Unread, s.Addressed, oneLine(s.Goal, 80))
	}
	if len(list) == 0 {
		if a.f.unread {
			fmt.Fprintln(a.out, "nothing unread")
		} else {
			fmt.Fprintln(a.out, "no seats: start with aside open \"goal\" or aside join ROOM NAME")
		}
	}
	return nil
}

func runBoards(ctx context.Context, a *app, args []string) error {
	if err := a.noArgs(args); err != nil {
		return err
	}
	res, err := a.c.do(ctx, &hub.Request{Op: "boards"})
	if err != nil {
		return err
	}
	if res.Rooms == nil {
		res.Rooms = []hub.View{}
	}
	if a.f.json {
		return a.json(map[string]any{"boards": res.Rooms})
	}
	for _, v := range res.Rooms {
		fmt.Fprintf(a.out, "%s · %s · %d seats · last #%d · %s\n", v.Room, v.Status, v.Seats, v.LastSeq, oneLine(v.Goal, 80))
	}
	if len(res.Rooms) == 0 {
		fmt.Fprintln(a.out, "no boards: create one with aside open --board NAME \"purpose\"")
	}
	return nil
}

func runListen(ctx context.Context, a *app, args []string) error {
	if err := a.noArgs(args); err != nil {
		return err
	}
	if len(a.f.participants) == 0 {
		return usagef("usage: aside listen --participant ID [--participant ID ...]")
	}
	q := &hub.Request{Op: "listen", Labels: a.f.participants}
	for _, p := range a.f.participants {
		if !participantName.MatchString(p) {
			return usagef("invalid participant %q", p)
		}
		actor, err := a.id.mac("participant:" + p)
		if err != nil {
			return err
		}
		q.Actors = append(q.Actors, actor)
	}
	return a.c.stream(ctx, q, func(v any) error {
		s := v.(hub.Seat)
		if a.f.json {
			return a.json(s)
		}
		_, err := fmt.Fprintf(a.out, "%s %s as %s: %d unread (%d for this seat) through #%d\n", s.Participant, s.Room, s.Name, s.Unread, s.Addressed, s.LastSeq)
		return err
	})
}

func runGuide(_ context.Context, a *app, _ []string) error {
	_, err := io.WriteString(a.out, asideguide.Body())
	return err
}

func init() {
	// A build made with "go install module@version" carries its version without any flags.
	if info, ok := debug.ReadBuildInfo(); ok && hub.Version == "dev" && info.Main.Version != "" && info.Main.Version != "(devel)" {
		hub.Version = info.Main.Version
	}
}

func runVersion(_ context.Context, a *app, _ []string) error {
	if a.f.json {
		return a.json(map[string]string{"version": hub.Version})
	}
	fmt.Fprintln(a.out, "aside", hub.Version)
	return nil
}

func runPrune(_ context.Context, a *app, args []string) error {
	if err := a.noArgs(args); err != nil {
		return err
	}
	if a.f.older < 0 {
		return usagef("--older takes a positive duration")
	}
	h, err := hub.Open(a.id.home)
	if err != nil {
		return err
	}
	defer h.Close()
	n, unreadable, err := h.Prune(a.f.older)
	if err != nil {
		return err
	}
	pruneSessions(a.id.home, a.f.older)
	if unreadable == nil {
		unreadable = []string{}
	}
	if a.f.json {
		return a.json(map[string]any{"removed": n, "unreadable": unreadable})
	}
	fmt.Fprintf(a.out, "Removed %d ended rooms from %s.\n", n, a.id.home)
	if len(unreadable) > 0 {
		fmt.Fprintf(a.out, "Left %d in place because they could not be read: %s\n", len(unreadable), strings.Join(unreadable, ", "))
	}
	return nil
}

// pruneSessions forgets seats remembered by sessions that have not used them for a while.
func pruneSessions(home string, older time.Duration) {
	root := home + "/sessions"
	cutoff := time.Now().Add(-max(older, 24*time.Hour))
	dirs, _ := os.ReadDir(root)
	for _, d := range dirs {
		files, _ := os.ReadDir(root + "/" + d.Name())
		left := len(files)
		for _, f := range files {
			if info, err := f.Info(); err == nil && info.ModTime().Before(cutoff) {
				if os.Remove(root+"/"+d.Name()+"/"+f.Name()) == nil {
					left--
				}
			}
		}
		if left == 0 {
			os.Remove(root + "/" + d.Name())
		}
	}
}
