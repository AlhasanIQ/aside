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
	if a.f.json || len(args) > 1 || (a.f.room != "" && !a.f.roomEnv && len(args) > 0) {
		return usagef("usage: aside chat [--as NAME] [ROOM]; for a structured stream use aside watch --json")
	}
	ref := seatRef{room: a.f.room, name: a.f.as}
	if len(args) == 1 {
		// A room written on the command line is where this chat goes, whatever the environment says.
		if !hub.ValidRoom(args[0]) {
			return usagef("invalid room %q: a room is r- and 12 hex digits, a board is its name", args[0])
		}
		ref.room = args[0]
	}
	if a.f.seat != "" {
		seat, err := parseSeat(a.f.seat)
		switch {
		case err != nil:
			return err
		case len(args) == 0 || seat.room == args[0]:
			ref = seat
		case !a.f.seatEnv:
			return usagef("--seat %s is not a seat in %s", seat, args[0])
		}
	}
	if ref.room == "" || ref.name == "" {
		// Come back to the seat this terminal already has, if there is exactly one.
		held := a.id.held()
		if ref.room != "" {
			held = nil
			for _, s := range a.id.held() {
				if s.room == ref.room {
					held = append(held, s)
				}
			}
		}
		if len(held) == 1 && ref.name == "" {
			ref = held[0]
		}
	}
	if ref.name == "" {
		ref.name = "you"
	}
	if !hub.ValidRoom(ref.room) {
		return usagef("usage: aside chat [--as NAME] ROOM")
	}
	actor, err := a.id.actor(ref.room, ref.name)
	if err != nil {
		return err
	}
	res, err := a.c.do(ctx, &hub.Request{Op: "join", Room: ref.room, Name: ref.name, Via: a.id.via, Actor: actor, Observer: true})
	if err != nil {
		return err
	}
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
