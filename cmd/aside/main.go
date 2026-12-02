package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"aside/skills/aside"
)

const help = `aside — a shared room for running agents

  aside open [--limit N] [--ttl 2h] [--as NAME] "goal"  Create a room and join as host (or NAME)
  aside debate "question"                  Open a debate for two independent peers
  aside submit TEXT                        Seal your opening until both peers submit
  aside opening                            Recover your own recorded opening
  aside guide                              Show the installed host and peer protocol
  aside join ROOM NAME                     Bind this session to a seat
  aside chat [--as NAME] [ROOM]            Talk from a terminal, one line per message
  aside say [--reply-to N] [--to NAME,..] [--wait 30s] TEXT  Send and pick up waiting messages
  aside ready [TEXT]                       Stay for follow-ups, optionally sharing a result
  aside next [--wait 30s]                  Receive unread posts, waiting until room expiry
  aside done [TEXT]                        Leave the conversation, optionally with a conclusion
  aside status                             Show the goal and current participants
  aside history [--after N]                Replay without changing your inbox
  aside watch [--after N]                  Follow the shared transcript
  aside nudge NAME                         Prepare a T3 steer to a joined peer
  aside rooms [--unread] [--wait 30s]      List this participant's seats and unread posts (no cursor moves)
  aside listen --participant ID ...        Stream seats with unread posts for participants a host wakes
  aside close                              Close the room as its host

Use --room ID to select a room, --json for structured output, or - to read text from stdin.
ASIDE_PARTICIPANT=ID gives a participant that is not a provider session (an agent space, a service) one stable seat.
`

type options struct {
	json bool
	room string
}

func parseGlobal(args []string) (options, []string, error) {
	var o options
	var rest []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--":
			return o, append(rest, args[i:]...), nil
		case "--json":
			o.json = true
		case "--room":
			// An explicit selector must name a room. Empty would otherwise be
			// indistinguishable from omission and fall back to ASIDE_ROOM or the
			// session binding, posting into whichever room was bound before.
			if i+1 >= len(args) || args[i+1] == "" {
				return o, nil, errors.New("--room requires an ID")
			}
			i++
			o.room = args[i]
		default:
			if v, ok := strings.CutPrefix(args[i], "--room="); ok {
				if v == "" {
					return o, nil, errors.New("--room requires an ID")
				}
				o.room = v
			} else {
				rest = append(rest, args[i])
			}
		}
	}
	return o, rest, nil
}

// Agents and humans put flags on either side of a quoted message. Keep -- as
// the escape for a literal message that starts with a dash.
func parseFlags(f *flag.FlagSet, args []string) error {
	var flags, words []string
	for i := 0; i < len(args); i++ {
		word := args[i]
		if word == "--" {
			words = append(words, args[i+1:]...)
			break
		}
		if word == "-" || !strings.HasPrefix(word, "-") {
			words = append(words, word)
			continue
		}
		name, _, hasValue := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(word, "-"), "-"), "=")
		fl := f.Lookup(name)
		if fl == nil {
			if name == "h" || name == "help" {
				return flag.ErrHelp
			}
			return fmt.Errorf("unknown flag %s for %s (use -- before literal dash-prefixed text)", word, f.Name())
		}
		flags = append(flags, word)
		if b, ok := fl.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			continue
		}
		if !hasValue {
			i++
			if i == len(args) {
				return fmt.Errorf("%s needs a value", word)
			}
			flags = append(flags, args[i])
		}
	}
	return f.Parse(append(append(flags, "--"), words...))
}

func body(args []string) (string, error) {
	if len(args) == 1 && args[0] == "-" {
		b, err := io.ReadAll(io.LimitReader(os.Stdin, maxBody+1))
		if len(b) > maxBody {
			return "", errors.New("stdin exceeds message limit")
		}
		return strings.TrimSpace(string(b)), err
	}
	return strings.TrimSpace(strings.Join(args, " ")), nil
}
func out(v any) error { return json.NewEncoder(os.Stdout).Encode(v) }
func show(e event) error {
	return writeEvent(os.Stdout, e)
}

func writeEvent(w io.Writer, e event) error {
	kind := ""
	if e.Kind != "say" {
		kind = " [" + e.Kind + "]"
	}
	ref := ""
	if e.ReplyTo > 0 {
		ref = fmt.Sprintf(" ↪ #%d", e.ReplyTo)
	}
	if len(e.To) > 0 {
		ref += " → " + strings.Join(e.To, ",")
	}
	_, err := fmt.Fprintf(w, "#%d %s%s%s  %s\n", e.Seq, e.From, kind, ref, e.Text)
	return err
}
func overview(r *room, jsonMode bool, catchup ...event) error {
	names := make([]string, 0, len(r.Members))
	for _, m := range r.Members {
		name := m.Name
		if m.Done {
			name += " (done)"
		}
		names = append(names, name)
	}
	state := "open"
	if r.Closed {
		state = "closed"
	} else if !time.Now().Before(r.Expires) {
		state = "expired"
	}
	phase := r.Phase
	if phase == "blind" && state != "open" {
		phase = "incomplete"
	}
	if phase != "" && !jsonMode {
		fmt.Println("Debate phase:", phase)
	}
	if jsonMode {
		return out(map[string]any{"phase": phase, "room": r.ID, "goal": r.Goal, "status": state, "members": names, "posts": r.Posts, "limit": r.Limit, "last_seq": len(r.Events), "expires": r.Expires, "unread": catchup})
	}
	fmt.Printf("%s · %s · %s\n%s\nMembers: %s · %d/%d posts\n", r.ID, state, r.Expires.Local().Format("15:04 MST"), r.Goal, strings.Join(names, ", "), r.Posts, r.Limit)
	for _, e := range catchup {
		if err := show(e); err != nil {
			return err
		}
	}
	return nil
}
func run(ctx context.Context, args []string) error {
	o, argv, err := parseGlobal(args)
	if err != nil {
		return err
	}
	if len(argv) == 0 || argv[0] == "help" || argv[0] == "--help" || argv[0] == "-h" {
		fmt.Print(help)
		return nil
	}
	cmd := argv[0]
	if cmd == "guide" || (cmd == "debate" && len(argv) == 1) {
		fmt.Print(asideguide.Text)
		return nil
	}
	f := flag.NewFlagSet(cmd, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	var limit, reply, after int
	var ttl, wait time.Duration
	var key, chatName, to, openAs string
	var unreadOnly bool
	var participants multi
	switch cmd {
	case "open", "debate":
		f.IntVar(&limit, "limit", 80, "")
		f.DurationVar(&ttl, "ttl", 2*time.Hour, "")
		f.StringVar(&openAs, "as", "host", "")
	case "say", "ready", "done":
		if cmd != "done" {
			if cmd == "ready" {
				wait = maxLifetime
			}
			f.DurationVar(&wait, "wait", wait, "")
		}
		f.IntVar(&reply, "reply-to", 0, "")
		f.StringVar(&key, "key", "", "")
		f.StringVar(&to, "to", "", "")
	case "rooms":
		f.BoolVar(&unreadOnly, "unread", false, "")
		f.DurationVar(&wait, "wait", 0, "")
	case "listen":
		f.Var(&participants, "participant", "")
	case "next":
		f.DurationVar(&wait, "wait", maxLifetime, "")
	case "chat":
		f.StringVar(&chatName, "as", "", "")
	case "watch", "history":
		f.IntVar(&after, "after", 0, "")
	case "opening", "submit", "join", "nudge", "status", "close":
	default:
		return fmt.Errorf("unknown command %q; see aside help", cmd)
	}
	if err = parseFlags(f, argv[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Print(help)
			return nil
		}
		return err
	}
	if wait < 0 || wait > maxLifetime {
		return errors.New("--wait must be between 0 and 168h")
	}
	s, err := localStore()
	if err != nil {
		return err
	}
	if cmd == "open" || cmd == "debate" {
		goal, err := body(f.Args())
		if err != nil {
			return err
		}
		r, err := s.createAs(goal, limit, ttl, cmd == "debate", openAs)
		if err != nil {
			return err
		}
		if !o.json {
			fmt.Printf("Invite peers with: aside join %s NAME\n", r.ID)
			if r.Phase == "blind" {
				fmt.Println("Invite two independent peers through T3, preferably Codex and Claude. Each tests the question and runs aside submit before discussion. See aside guide for the host protocol.")
			}
		}
		return overview(r, o.json)
	}
	if cmd == "rooms" || cmd == "listen" {
		if f.NArg() != 0 || o.room != "" {
			return fmt.Errorf("%s takes no room or positional arguments", cmd)
		}
		if cmd == "listen" {
			if len(participants) == 0 {
				return errors.New("usage: aside listen --participant ID [--participant ID ...]")
			}
			return s.listen(ctx, participants, func(in seatInfo) error {
				if o.json {
					return out(in)
				}
				_, err := fmt.Printf("%s %s as %s: %d unread (%d for this seat) through #%d\n", in.Participant, in.Room, in.Name, in.Unread, in.Addressed, in.LastSeq)
				return err
			})
		}
		if wait > 0 && !unreadOnly {
			return errors.New("--wait requires --unread")
		}
		list, err := s.rooms(ctx, unreadOnly, wait)
		if err != nil {
			return err
		}
		if o.json {
			return out(map[string]any{"rooms": list})
		}
		for _, in := range list {
			fmt.Printf("%s · %s · as %s · %d unread (%d for this seat) · %s\n", in.Room, in.Status, in.Name, in.Unread, in.Addressed, in.Goal)
		}
		if len(list) == 0 && unreadOnly {
			fmt.Println("nothing unread")
		}
		return nil
	}
	if cmd == "join" {
		if f.NArg() != 2 {
			return errors.New("usage: aside join ROOM NAME")
		}
		id, err := checkedRoomID(f.Arg(0))
		if err != nil {
			return err
		}
		if _, err := s.join(id, f.Arg(1)); err != nil {
			return err
		}
		b, r, err := s.inbox(id, false)
		if err != nil {
			return err
		}
		return overview(r, o.json, b.Events...)
	}
	if cmd == "chat" {
		if o.json || f.NArg() > 1 || (o.room != "" && f.NArg() > 0) {
			return errors.New("usage: aside chat [--as NAME] [ROOM]; use --json watch for a structured stream")
		}
		if f.NArg() == 1 {
			o.room, err = checkedRoomID(f.Arg(0))
			if err != nil {
				return err
			}
		}
	}
	id, err := s.resolve(o.room)
	if err != nil {
		return err
	}
	if cmd != "submit" && cmd != "say" && cmd != "ready" && cmd != "done" && cmd != "nudge" && cmd != "chat" && f.NArg() != 0 {
		return fmt.Errorf("%s does not take positional arguments", cmd)
	}
	switch cmd {
	case "opening":
		r, err := s.load(id)
		if err != nil {
			return err
		}
		body, err := r.ownOpening(s.actor)
		if err != nil {
			return err
		}
		if o.json {
			return out(map[string]string{"room": id, "text": body})
		}
		_, err = fmt.Fprintln(os.Stdout, body)
		return err
	case "submit":
		text, err := body(f.Args())
		if err != nil {
			return err
		}
		r, err := s.submitOpening(id, text)
		if err != nil {
			return err
		}
		if o.json {
			return out(map[string]string{"room": r.ID, "phase": r.Phase})
		}
		fmt.Println("Opening recorded. Debate phase:", r.Phase)
		return nil
	case "chat":
		return s.chat(ctx, id, chatName)
	case "say", "ready", "done":
		text, err := body(f.Args())
		if err != nil {
			return err
		}
		var sent *event
		var names []string
		for _, n := range strings.Split(to, ",") {
			if n = strings.TrimSpace(n); n != "" {
				names = append(names, n)
			}
		}
		if cmd == "ready" && f.NArg() == 0 {
			if key != "" || reply != 0 || len(names) > 0 {
				return errors.New("--key, --reply-to and --to require a post")
			}
		} else {
			e, err := s.postTo(id, cmd, text, key, reply, names)
			if err != nil {
				return err
			}
			sent = &e
			if !o.json {
				fmt.Printf("Sent #%d to %s.\n", e.Seq, id)
			}
		}
		if cmd == "done" {
			if o.json {
				return out(sent)
			}
			return nil
		}
		b, err := s.next(ctx, id, wait, cmd == "ready")
		if err != nil {
			if sent != nil {
				return fmt.Errorf("sent #%d; receive failed: %w", sent.Seq, err)
			}
			return err
		}
		if o.json {
			return out(map[string]any{"sent": sent, "inbox": b})
		}
		if sent != nil && wait == 0 && b.Status == "timeout" {
			return nil
		}
		return displayInbox(b)
	case "status":
		r, err := s.load(id)
		if err != nil {
			return err
		}
		return overview(r, o.json)
	case "close":
		r, err := s.closeRoom(id)
		if err != nil {
			return err
		}
		return overview(r, o.json)
	case "next":
		b, err := s.next(ctx, id, wait, false)
		if err != nil {
			return err
		}
		if o.json {
			return out(b)
		}
		return displayInbox(b)
	case "watch", "history":
		if after < 0 {
			return errors.New("--after must be nonnegative")
		}
		emit := show
		if o.json {
			emit = func(e event) error { return out(e) }
		}
		if cmd == "watch" {
			return s.watch(ctx, id, after, emit)
		}
		r, err := s.load(id)
		if err != nil {
			return err
		}
		if after > len(r.Events) {
			return errors.New("cursor exceeds room history")
		}
		for _, e := range r.Events[after:] {
			if err = emit(e); err != nil {
				return err
			}
		}
		return nil
	case "nudge":
		if f.NArg() != 1 {
			return errors.New("usage: aside nudge NAME")
		}
		r, err := s.load(id)
		if err != nil {
			return err
		}
		if err = r.active(); err != nil {
			return err
		}
		me := r.person(s.actor)
		if me == nil || me.Done {
			return errors.New("an active seat is required")
		}
		for _, m := range r.Members {
			if m.Name == f.Arg(0) {
				if m.ID == me.ID || m.Done || m.Thread == "" || m.Thread == os.Getenv("T3CODE_THREAD_ID") {
					return errors.New("this seat cannot receive an active T3 steer")
				}
				return out(map[string]string{"threadId": m.Thread, "mode": "steer", "clientRequestId": fmt.Sprintf("aside-%s-%d-%s", id, len(r.Events), m.Name), "message": fmt.Sprintf("Aside room %s has a peer update through #%d. Read it with aside --room %s next --wait 0s.", id, len(r.Events), id)})
			}
		}
		return errors.New("no such room member")
	}
	return nil
}
// multi collects a repeated flag.
type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func displayInbox(b batch) error {
	for _, e := range b.Events {
		if err := show(e); err != nil {
			return err
		}
	}
	if b.Status != "messages" {
		fmt.Println(b.Status)
	}
	return nil
}
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		if errors.Is(err, context.Canceled) {
			os.Exit(130)
		}
		fmt.Fprintln(os.Stderr, "aside:", err)
		os.Exit(1)
	}
}
