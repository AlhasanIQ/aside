package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"

	"github.com/AlhasanIQ/aside/internal/hub"
)

// chatTerminal keeps the prompt and a half-typed line intact when a post arrives.
func chatTerminal(plain io.Writer) (io.Writer, func() (string, error), func(), error) {
	in, out := int(os.Stdin.Fd()), int(os.Stdout.Fd())
	if term.IsTerminal(in) && term.IsTerminal(out) {
		state, err := term.MakeRaw(in)
		if err != nil {
			return nil, nil, nil, err
		}
		t := term.NewTerminal(struct {
			io.Reader
			io.Writer
		}{os.Stdin, os.Stdout}, "> ")
		if w, h, err := term.GetSize(out); err == nil && w > 0 && h > 0 {
			_ = t.SetSize(w, h)
		}
		return t, t.ReadLine, func() { _ = term.Restore(in, state) }, nil
	}
	scan := bufio.NewScanner(os.Stdin)
	scan.Buffer(make([]byte, 1024), hub.MaxText+2)
	read := func() (string, error) {
		if scan.Scan() {
			return scan.Text(), nil
		}
		if err := scan.Err(); err != nil {
			return "", err
		}
		return "", io.EOF
	}
	return plain, read, func() {}, nil
}

func runChat(ctx context.Context, a *app, args []string) error {
	if a.f.json || len(args) > 1 {
		return usagef("usage: aside chat [--as NAME] [ROOM]; for a structured stream use aside watch --json")
	}
	// Where the chat goes: what the command line says, then the environment, then the one
	// seat this terminal already has. Two explicit selectors that disagree are a mistake.
	var ref seatRef
	explicit := false // the command line names an existing seat
	pick := func(room, what string) error {
		if !hub.ValidRoom(room) {
			return usagef("invalid room %q: a room is r- and 12 hex digits, a board is its name", room)
		}
		if ref.room != "" && ref.room != room {
			return usagef("%s is not in %s; name one room", what, ref.room)
		}
		ref.room = room
		return nil
	}
	if a.f.seat != "" && !a.f.seatEnv {
		seat, err := parseSeat(a.f.seat)
		if err != nil {
			return err
		}
		if a.f.as != "" && !strings.EqualFold(a.f.as, seat.name) {
			return usagef("--as %s and --seat %s name different seats", a.f.as, seat)
		}
		ref, explicit = seat, true
	}
	if len(args) == 1 {
		if err := pick(args[0], "the room "+args[0]); err != nil {
			return err
		}
	}
	if a.f.room != "" && !a.f.roomEnv {
		if err := pick(a.f.room, "--room "+a.f.room); err != nil {
			return err
		}
	}
	if ref.name == "" {
		ref.name = a.f.as
	}
	if a.f.seatEnv {
		// ASIDE_SEAT is a default: it supplies the room, and the name unless --as gave one.
		if seat, err := parseSeat(a.f.seat); err != nil {
			return err
		} else if ref.room == "" || ref.room == seat.room {
			if ref.room = seat.room; ref.name == "" {
				ref.name = seat.name
			}
		}
	}
	if ref.room == "" && a.f.roomEnv {
		ref.room = a.f.room
	}
	held := false
	if ref.name == "" {
		// Come back to the seat this terminal already has there, if there is exactly one.
		var seats []seatRef
		for _, s := range a.id.held() {
			if ref.room == "" || s.room == ref.room {
				seats = append(seats, s)
			}
		}
		if len(seats) == 1 {
			ref, held = seats[0], true
		}
	}
	if ref.name == "" {
		ref.name = "you"
	}
	if !hub.ValidRoom(ref.room) {
		return usagef("usage: aside chat [--as NAME] ROOM")
	}
	for _, s := range a.id.held() {
		held = held || (s.room == ref.room && strings.EqualFold(s.name, ref.name))
	}
	actor, err := a.id.actor(ref.room, ref.name)
	if err != nil {
		return err
	}
	// A seat this terminal took, one named with --seat and a participant's are come back to.
	res, err := a.c.do(ctx, &hub.Request{Op: "join", Room: ref.room, Name: ref.name, Via: a.id.via, Actor: actor, Observer: true,
		Resume: held || explicit || a.id.participant != ""})
	if err != nil {
		return err
	}
	ref.name = res.Room.Seat
	a.id.remember(ref)
	w, read, restore, err := chatTerminal(a.out)
	if err != nil {
		return err
	}
	defer restore()
	a.out = w
	a.view(res.Room)
	if res.Inbox != nil {
		for _, e := range res.Inbox.Events {
			a.event(e, false)
		}
	}
	fmt.Fprintln(w, "Type a message and press Enter. Ctrl-D detaches and keeps the seat.")
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	type line struct {
		text string
		err  error
	}
	input := make(chan line)
	go func() {
		for {
			text, err := read()
			select {
			case input <- line{text, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	type delivery struct {
		batch *hub.Batch
		err   error
	}
	inbox := make(chan delivery)
	go func() {
		for {
			res, err := a.c.do(ctx, &hub.Request{Op: "read", Room: ref.room, Actor: actor, WaitMS: hub.MaxLifetime.Milliseconds()})
			d := delivery{err: err}
			if err == nil {
				d.batch = res.Inbox
			}
			select {
			case inbox <- d:
			case <-ctx.Done():
				return
			}
			if err != nil || d.batch.Status == "closed" || d.batch.Status == "expired" {
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case l := <-input:
			if errors.Is(l.err, io.EOF) {
				return nil
			}
			if l.err != nil {
				return l.err
			}
			msg := strings.TrimSpace(l.text)
			if msg == "" {
				continue
			}
			res, err := a.c.do(ctx, &hub.Request{Op: "post", Room: ref.room, Actor: actor, Kind: "say", Text: msg})
			if err != nil {
				var he *hub.Error
				if errors.As(err, &he) && he.Code != hub.Gone {
					fmt.Fprintln(w, "not sent:", err)
					continue
				}
				return err
			}
			fmt.Fprintf(w, "Sent #%d.\n", res.Sent.Seq)
		case d := <-inbox:
			if d.err != nil {
				return d.err
			}
			for _, e := range d.batch.Events {
				a.event(e, false)
			}
			if d.batch.Status == "closed" || d.batch.Status == "expired" {
				a.batch(&hub.Batch{Room: d.batch.Room, Seat: d.batch.Seat, Status: d.batch.Status})
				return nil
			}
		}
	}
}
