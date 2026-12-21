package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/AlhasanIQ/aside/internal/hub"
)

// Output is written for a model to read: one fact per line, stable wording,
// and a final line that says what happened and what to run next.

func (a *app) json(v any) error { return json.NewEncoder(a.out).Encode(v) }

var kindTag = map[string]string{"ready": " [ready]", "done": " [done]", "answer": " [answer]", "round": " [sealed round]",
	"open": " [open]", "join": " [join]", "close": " [close]"}

// event prints one post. Continuation lines are indented, so text inside a
// post can never look like the start of another post.
func (a *app) event(e hub.Event, stamp bool) {
	var b strings.Builder
	fmt.Fprintf(&b, "#%d ", e.Seq)
	if stamp || time.Since(e.Time) > time.Hour {
		b.WriteString(e.Time.UTC().Format("01-02 15:04Z "))
	}
	b.WriteString(e.From)
	if len(e.To) > 0 {
		b.WriteString(" → " + strings.Join(e.To, ","))
	}
	b.WriteString(kindTag[e.Kind])
	var notes []string
	if e.ReplyTo > 0 {
		notes = append(notes, fmt.Sprintf("re #%d", e.ReplyTo))
	}
	if e.Private {
		notes = append(notes, "private")
	}
	if len(notes) > 0 {
		b.WriteString(" (" + strings.Join(notes, ", ") + ")")
	}
	if e.Text != "" && e.Kind != "join" {
		b.WriteString(": " + strings.ReplaceAll(e.Text, "\n", "\n    "))
	}
	fmt.Fprintln(a.out, b.String())
}

// batch prints an inbox read and its closing line.
func (a *app) batch(b *hub.Batch) {
	for _, e := range b.Events {
		a.event(e, false)
	}
	seat := b.Room + "/" + b.Seat
	more := ""
	if b.More > 0 {
		more = fmt.Sprintf("; %d more unread: run aside next", b.More)
	}
	// An agent that has answered a sealed round waits for its reveal. Say whether that has happened.
	round := ""
	switch {
	case b.Phase == "blind" && slices.Contains(b.Pending, b.Seat):
		round = ". A sealed round waits for your answer: aside submit"
	case b.Phase == "blind" && len(b.Pending) > 0:
		round = ". The round is still sealed, waiting for " + strings.Join(b.Pending, ", ")
	case b.Phase == "blind":
		round = ". The round is still sealed"
	case b.Revealed:
		round = ". The round is revealed"
	}
	switch b.Status {
	case "messages":
		fmt.Fprintf(a.out, "-- %d new for %s, read through #%d%s%s\n", len(b.Events), seat, b.Through, more, round)
	case "timeout":
		fmt.Fprintf(a.out, "-- timeout: nothing new for %s after #%d. The seat stays active%s\n", seat, b.Through, round)
	case "closed":
		fmt.Fprintf(a.out, "-- closed: %s has ended%s\n", b.Room, more)
	case "expired":
		fmt.Fprintf(a.out, "-- expired: %s reached its time limit%s\n", b.Room, more)
	}
}

// view prints a room: one header line, the goal, the round if any, then one line per seat.
func (a *app) view(v *hub.View) {
	head := v.Room + " · " + v.Status
	if v.Board {
		head += fmt.Sprintf(" · board, keeps %d posts · last #%d", v.Limit, v.LastSeq)
	} else {
		if v.Status == "open" {
			head += fmt.Sprintf(" until %s (%s left)", v.Expires.UTC().Format("15:04Z"), short(time.Until(v.Expires)))
		}
		head += fmt.Sprintf(" · %d/%d posts · last #%d", v.Posts, v.Limit, v.LastSeq)
	}
	fmt.Fprintf(a.out, "%s\nGoal: %s\n", head, strings.ReplaceAll(v.Goal, "\n", "\n    "))
	switch v.Phase {
	case "blind":
		line := "Sealed round: answers are hidden until all are in"
		if len(v.Pending) > 0 {
			line += "; waiting for " + strings.Join(v.Pending, ", ")
		}
		if v.OpenSeats > 0 {
			line += fmt.Sprintf("; %d answering seats not yet joined", v.OpenSeats)
		}
		fmt.Fprintln(a.out, line)
	case "incomplete":
		fmt.Fprintln(a.out, "Sealed round: incomplete, the room ended before every answer was in")
	}
	fmt.Fprintf(a.out, "Seats (%d):\n", len(v.Members))
	for _, m := range v.Members {
		line := "  " + m.Name
		if m.Name == v.Seat {
			line += " (you)"
		}
		line += " · " + m.State
		if m.Unread > 0 {
			line += fmt.Sprintf(" · %d unread", m.Unread)
		}
		if m.Via != "" {
			line += " · " + m.Via
		}
		if m.About != "" {
			line += " · " + m.About
		}
		fmt.Fprintln(a.out, line)
	}
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > max {
		return strings.ToValidUTF8(s[:max], "") + "…"
	}
	return s
}

// short prints a duration to the minute: 1h52m, 45m, 30s.
func short(d time.Duration) string {
	if d < time.Minute {
		return d.Round(time.Second).String()
	}
	return strings.TrimSuffix(d.Round(time.Minute).String(), "0s")
}
