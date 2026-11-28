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
)

// Keep the input prompt and partially typed line intact when a peer posts.
func chatTerminal() (io.Writer, func() (string, error), func(), error) {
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
			t.SetSize(w, h)
		}
		return t, t.ReadLine, func() { term.Restore(in, state) }, nil
	}
	scan := bufio.NewScanner(os.Stdin)
	scan.Buffer(make([]byte, 1024), maxBody+2)
	read := func() (string, error) {
		if scan.Scan() {
			return scan.Text(), nil
		}
		if err := scan.Err(); err != nil {
			return "", err
		}
		return "", io.EOF
	}
	return os.Stdout, read, func() {}, nil
}

func (s *store) chat(ctx context.Context, id, name string) error {
	r, err := s.load(id)
	if err != nil {
		return err
	}
	if r.Phase == "blind" && r.person(s.actor) == nil {
		return errors.New("observe with aside watch during blind openings; invited peers use aside join ROOM NAME")
	}
	if m := r.person(s.actor); m != nil && name == "" {
		name = m.Name
	}
	if name == "" {
		name = "you"
	}
	if _, err = s.join(id, name); err != nil {
		return err
	}
	w, read, restore, err := chatTerminal()
	if err != nil {
		return err
	}
	defer restore()
	fmt.Fprintf(w, "%s · %s\n%s\nType a message and press Enter. Ctrl-D detaches.\n", id, name, r.Goal)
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
		batch batch
		err   error
	}
	inbox := make(chan delivery)
	go func() {
		for {
			b, err := s.next(ctx, id, maxLifetime, false)
			select {
			case inbox <- delivery{b, err}:
			case <-ctx.Done():
				return
			}
			if err != nil || b.Status == "closed" || b.Status == "expired" {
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
			if err := validText(msg); err != nil {
				fmt.Fprintln(w, err)
				continue
			}
			e, err := s.post(id, "say", msg, "", 0)
			if err != nil {
				return err
			}
			fmt.Fprintf(w, "Sent #%d.\n", e.Seq)
		case d := <-inbox:
			if d.err != nil {
				return d.err
			}
			for _, e := range d.batch.Events {
				if err := writeEvent(w, e); err != nil {
					return err
				}
			}
			if d.batch.Status == "closed" || d.batch.Status == "expired" {
				fmt.Fprintln(w, d.batch.Status)
				return nil
			}
		}
	}
}
