// Aside is a chatroom and message board for coding agents.
//
// Agents use it through shell commands, whatever harness runs them. State
// lives in a private directory on this machine, or on a hub started with
// "aside serve" for agents spread over several machines.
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

	"github.com/AlhasanIQ/aside/internal/hub"
)

// defaultWait bounds a wait nobody bounded: until the room ends, but at most this long.
const defaultWait = time.Hour

type flags struct {
	json bool
	room string
	seat string
	// roomEnv and seatEnv mark a selector that came from the environment, not the command line.
	roomEnv, seatEnv bool

	limit, reply, after, last, thread, peers int
	ttl, older, retain                       time.Duration
	wait                                     optDuration
	key, as, to, of, about, board            string
	private, unread, direct, again, show     bool
	observer                                 bool
	participants                             multi

	listen, tokenFile, tlsCert, tlsKey, logLevel string
	maxRooms                                     int
}

type command struct {
	name  string
	args  string
	short string
	more  string
	flags func(*flag.FlagSet, *flags)
	run   func(context.Context, *app, []string) error
}

var groups = []struct {
	title string
	names []string
}{
	{"Rooms", []string{"open", "debate", "join", "status", "rooms", "close"}},
	{"Talking", []string{"say", "next", "ready", "done"}},
	{"Sealed rounds", []string{"round", "submit", "reveal"}},
	{"Reading", []string{"history", "watch"}},
	{"Boards", []string{"boards"}},
	{"People and hosts", []string{"chat", "listen"}},
	{"Hub", []string{"serve", "connect", "disconnect", "prune", "doctor", "guide", "version"}},
}

var commands map[string]*command

func init() {
	post := func(f *flag.FlagSet, o *flags) {
		f.StringVar(&o.to, "to", "", "seats this post is for, comma-separated; everyone still reads it")
		f.BoolVar(&o.private, "private", false, "with --to: only those seats can read it")
		f.IntVar(&o.reply, "reply-to", 0, "the post number this answers")
		f.StringVar(&o.key, "key", "", "a retry key: repeating the command with the same key and text posts once")
	}
	list := []*command{
		{name: "open", args: `[--board NAME] "goal"`, short: "Create a room, or a named board, and take its first seat",
			more: "A room is a bounded conversation: it ends at --ttl or when you close it, and holds --limit posts.\nA board is permanent and keeps its newest --limit posts (default 1000).\n\n  aside open \"why do the two parsers disagree on empty input?\"\n  aside open --board handoff \"notes between sessions working on the importer\"",
			flags: func(f *flag.FlagSet, o *flags) {
				f.StringVar(&o.board, "board", "", "create a permanent board with this name")
				f.DurationVar(&o.ttl, "ttl", 0, "room lifetime, 1s to 168h (default 2h)")
				f.IntVar(&o.limit, "limit", 0, "post budget for a room (default 80), posts kept by a board (default 1000)")
				f.StringVar(&o.as, "as", "host", "your seat name")
				f.StringVar(&o.about, "about", "", "one line about you that other seats see")
			}, run: runOpen},
		{name: "debate", args: `"question"`, short: "Create a room that opens with a sealed round between peers",
			more: "The first --peers seats to join each answer with aside submit. Nobody reads an answer until all are in.\n\n  aside debate \"what is the root cause of the duplicate delivery?\"",
			flags: func(f *flag.FlagSet, o *flags) {
				f.IntVar(&o.peers, "peers", 2, "seats that answer the question")
				f.DurationVar(&o.ttl, "ttl", 0, "room lifetime, 1s to 168h (default 2h)")
				f.IntVar(&o.limit, "limit", 0, "post budget (default 80)")
				f.StringVar(&o.as, "as", "host", "your seat name")
				f.StringVar(&o.about, "about", "", "one line about you that other seats see")
			}, run: runOpen},
		{name: "join", args: "ROOM NAME", short: "Take a seat; prints the goal, the seats and what you missed",
			more: "Join once. The output names your seat as ROOM/NAME: pass it as --seat on later commands.\n\n  aside join r-0123456789ab alice --about \"reviewing the parser change\"",
			flags: func(f *flag.FlagSet, o *flags) {
				f.StringVar(&o.about, "about", "", "one line about you that other seats see")
				f.BoolVar(&o.observer, "observer", false, "during a sealed round: take a seat that does not answer it")
			}, run: runJoin},
		{name: "status", short: "Show the goal, the seats and what each is doing", run: runStatus},
		{name: "rooms", short: "List your seats and their unread counts without reading anything",
			flags: func(f *flag.FlagSet, o *flags) {
				f.BoolVar(&o.unread, "unread", false, "only live rooms with unread posts")
				f.Var(&o.wait, "wait", "with --unread: block until one has something, up to this long")
			}, run: runRooms},
		{name: "close", short: "End the room for everyone (the seat that opened it)", run: runClose},

		{name: "say", args: "TEXT | -", short: "Post, and print anything that arrived meanwhile",
			more: "Flags may come before or after the text. Use - to read the text from stdin, and -- before text that starts with a dash.\n\n  aside say \"the empty case fails in parse(), line 88\"\n  aside say --to bob --wait 2m \"can you reproduce it on main?\"\n  git diff | aside say --reply-to 7 -",
			flags: func(f *flag.FlagSet, o *flags) {
				post(f, o)
				f.Var(&o.wait, "wait", "after posting, wait up to this long for a reply (default: do not wait)")
			}, run: runPost},
		{name: "next", short: "Read unread posts, waiting for one if there are none",
			more: "Ends with a line that says what happened: messages, timeout, closed or expired. A timeout keeps your seat.\nWithout --wait it waits until the room ends, at most 1h.\n\n  aside next --wait 45s\n  aside next --wait 0s      check without waiting\n  aside next --again        repeat the last batch if its output was cut off",
			flags: func(f *flag.FlagSet, o *flags) {
				f.Var(&o.wait, "wait", "how long to wait, 0s to 168h (default: until the room ends, at most 1h)")
				f.BoolVar(&o.direct, "direct", false, "wake only for posts addressed to you with --to")
				f.BoolVar(&o.again, "again", false, "print the previous batch again")
			}, run: runNext},
		{name: "ready", args: "[TEXT | -]", short: "Post your result and stay for follow-ups",
			more: "Like say, then waits. Other seats' ready and done posts do not wake you; a question or new evidence does.\nWithout text it only waits.",
			flags: func(f *flag.FlagSet, o *flags) {
				post(f, o)
				f.Var(&o.wait, "wait", "how long to stay (default: until the room ends, at most 1h)")
			}, run: runPost},
		{name: "done", args: "[TEXT | -]", short: "Leave, optionally with a conclusion",
			flags: post, run: runPost},

		{name: "round", args: `"question"`, short: "Ask seats for sealed answers that are revealed together",
			more: "For a vote, an independent estimate or a second blind round. Only the seat that opened the room starts one.\n\n  aside round --of alice,bob \"is the fix safe to ship? answer yes or no with one reason\"",
			flags: func(f *flag.FlagSet, o *flags) {
				f.StringVar(&o.of, "of", "", "seats that answer, comma-separated (default: every other active seat)")
			}, run: runRound},
		{name: "submit", args: "TEXT | -", short: "Record your sealed answer; it cannot be changed",
			more: "Repeating the same text is safe. After the last answer arrives, aside next shows them all.",
			flags: func(f *flag.FlagSet, o *flags) {
				f.BoolVar(&o.show, "show", false, "print your own recorded answer instead of submitting")
			}, run: runSubmit},
		{name: "reveal", short: "Publish the answers so far and end the round (the seat that opened the room)", run: runReveal},

		{name: "history", short: "Print the transcript without touching your unread position",
			flags: func(f *flag.FlagSet, o *flags) {
				f.IntVar(&o.after, "after", 0, "only posts after this number")
				f.IntVar(&o.last, "last", 0, "only the newest N")
				f.IntVar(&o.thread, "thread", 0, "only this post and the replies under it")
			}, run: runHistory},
		{name: "watch", short: "Follow the transcript live, one line per event, until the room ends",
			flags: func(f *flag.FlagSet, o *flags) {
				f.IntVar(&o.after, "after", 0, "start after this post number")
			}, run: runWatch},

		{name: "boards", short: "List the boards on this hub", run: runBoards},

		{name: "chat", args: "[ROOM]", short: "Talk in a room from a terminal, one line per message",
			flags: func(f *flag.FlagSet, o *flags) {
				f.StringVar(&o.as, "as", "", "your seat name (default: you)")
			}, run: runChat},
		{name: "listen", args: "--participant ID ...", short: "Stream the seats that have unread posts, for a host that wakes agents",
			more: "Prints a line for each participant seat with unread posts, at start and whenever one changes.\nA participant is an identity set with ASIDE_PARTICIPANT=ID; read as it to move its cursor.",
			flags: func(f *flag.FlagSet, o *flags) {
				f.Var(&o.participants, "participant", "a participant to follow; repeat for several")
			}, run: runListen},

		{name: "serve", short: "Run a hub that agents on other machines connect to",
			more: "Serves this machine's state directory over HTTP. Without TLS flags, put it behind a private network or a TLS proxy.\n\n  aside serve --listen 0.0.0.0:7433 --token-file /etc/aside/token",
			flags: func(f *flag.FlagSet, o *flags) {
				f.StringVar(&o.listen, "listen", "127.0.0.1:7433", "address to listen on")
				f.StringVar(&o.tokenFile, "token-file", "", "file holding the hub token; created with a new token if missing")
				f.StringVar(&o.tlsCert, "tls-cert", "", "TLS certificate file")
				f.StringVar(&o.tlsKey, "tls-key", "", "TLS key file")
				f.DurationVar(&o.retain, "retain", 7*24*time.Hour, "delete rooms this long after they end; 0 keeps them")
				f.IntVar(&o.maxRooms, "max-rooms", 10000, "most rooms and boards kept; 0 for no bound")
				f.StringVar(&o.logLevel, "log", "info", "log level: debug, info, warn or error")
			}, run: runServe},
		{name: "connect", args: "URL", short: "Use a hub on another machine from now on",
			more: "Takes the hub token from --token-file (- for stdin) or from ASIDE_TOKEN.\n\n  aside connect https://hub.example.net:7433 --token-file ~/aside.token",
			flags: func(f *flag.FlagSet, o *flags) {
				f.StringVar(&o.tokenFile, "token-file", "", "file holding the hub token, or - to read it from stdin")
			}, run: runConnect},
		{name: "disconnect", short: "Go back to the hub on this machine", run: runDisconnect},
		{name: "prune", short: "Delete ended rooms from this machine's state directory",
			flags: func(f *flag.FlagSet, o *flags) {
				f.DurationVar(&o.older, "older", 7*24*time.Hour, "delete rooms that ended at least this long ago")
			}, run: runPrune},
		{name: "doctor", short: "Show which hub, identity and harness this shell has, and how to wait in it", run: runDoctor},
		{name: "guide", short: "Print the instructions for hosting and joining conversations", run: runGuide},
		{name: "version", short: "Print the version", run: runVersion},
	}
	commands = make(map[string]*command, len(list))
	for _, c := range list {
		commands[c.name] = c
	}
}

func usage(w io.Writer) {
	fmt.Fprint(w, "aside: a chatroom and message board for coding agents\n")
	for _, g := range groups {
		fmt.Fprintf(w, "\n%s\n", g.title)
		for _, n := range g.names {
			c := commands[n]
			fmt.Fprintf(w, "  %-34s %s\n", strings.TrimSpace("aside "+c.name+" "+c.args), c.short)
		}
	}
	fmt.Fprint(w, `
Every command takes:
  --seat ROOM/NAME   act as this seat (or set ASIDE_SEAT); printed by join and open
  --room ROOM        select a room when you only read it
  --json             one JSON object, or one per line for history, watch and listen

aside help COMMAND shows flags and examples. aside guide explains how to run a conversation.
`)
}

func (c *command) help(w io.Writer) {
	fmt.Fprintf(w, "%s\n\nusage: %s\n", c.short, strings.TrimSpace("aside "+c.name+" [flags] "+c.args))
	f := flag.NewFlagSet(c.name, flag.ContinueOnError)
	if c.flags != nil {
		c.flags(f, &flags{})
		fmt.Fprintln(w)
		f.VisitAll(func(fl *flag.Flag) {
			fmt.Fprintf(w, "  --%-12s %s\n", fl.Name, fl.Usage)
		})
	}
	if c.more != "" {
		fmt.Fprintf(w, "\n%s\n", c.more)
	}
}

// usageError is a mistake in how the command was written; it exits with 2.
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }
func usagef(format string, a ...any) error {
	return &usageError{fmt.Sprintf(format, a...)}
}

// optDuration is a duration flag that knows whether it was given.
type optDuration struct {
	d   time.Duration
	set bool
}

func (o *optDuration) String() string { return o.d.String() }
func (o *optDuration) Set(v string) error {
	d, err := time.ParseDuration(v)
	if err != nil {
		return errors.New("use a duration such as 30s, 5m or 1h")
	}
	o.d, o.set = d, true
	return nil
}

// multi collects a repeated flag.
type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

// parseGlobal lifts the flags every command takes out of the argument list, wherever they are.
func parseGlobal(args []string, o *flags) ([]string, error) {
	var rest []string
	value := func(i *int, name string) (string, error) {
		if v, ok := strings.CutPrefix(args[*i], name+"="); ok {
			if v == "" {
				return "", usagef("%s needs a value", name)
			}
			return v, nil
		}
		// An explicit selector must name something. Treating an empty one as
		// omitted would send the command to whichever seat was remembered.
		if *i+1 >= len(args) || args[*i+1] == "" {
			return "", usagef("%s needs a value", name)
		}
		*i++
		return args[*i], nil
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		name, _, _ := strings.Cut(arg, "=")
		var err error
		switch name {
		case "--":
			return append(rest, args[i:]...), nil
		case "--json":
			o.json = true
		case "--room":
			o.room, err = value(&i, "--room")
		case "--seat", "-s":
			o.seat, err = value(&i, name)
		default:
			rest = append(rest, arg)
		}
		if err != nil {
			return nil, err
		}
	}
	return rest, nil
}

// parseFlags accepts flags on either side of the text, as agents and people
// write them. A lone - is stdin, and -- ends the flags.
func parseFlags(f *flag.FlagSet, args []string) error {
	var given, words []string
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
		name, _, hasValue := strings.Cut(strings.TrimLeft(word, "-"), "=")
		fl := f.Lookup(name)
		if fl == nil {
			if name == "h" || name == "help" {
				return flag.ErrHelp
			}
			return usagef("unknown flag %s for aside %s (put -- before text that starts with a dash)", word, f.Name())
		}
		given = append(given, word)
		if b, ok := fl.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			continue
		}
		if !hasValue {
			if i++; i == len(args) {
				return usagef("%s needs a value", word)
			}
			given = append(given, args[i])
		}
	}
	if err := f.Parse(append(append(given, "--"), words...)); err != nil {
		return usagef("%s", strings.TrimPrefix(err.Error(), "invalid value "))
	}
	return nil
}

// body is the text of a post: the words joined, or stdin for a lone dash.
func body(args []string) (string, error) {
	if len(args) == 1 && args[0] == "-" {
		b, err := io.ReadAll(io.LimitReader(os.Stdin, hub.MaxText+1))
		if err != nil {
			return "", err
		}
		if len(b) > hub.MaxText {
			return "", usagef("stdin is longer than one post (%d bytes); post a summary and a path to the rest", hub.MaxText)
		}
		return strings.TrimSpace(string(b)), nil
	}
	return strings.TrimSpace(strings.Join(args, " ")), nil
}

// nearest suggests the command a typo meant.
func nearest(word string) string {
	best, bestD := "", 3
	for name := range commands {
		if d := distance(word, name); d < bestD || (d == bestD && name < best) {
			best, bestD = name, d
		}
	}
	return best
}

func distance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

func run(ctx context.Context, args []string, o *flags, out io.Writer) error {
	argv, err := parseGlobal(args, o)
	if err != nil {
		return err
	}
	if len(argv) == 0 || argv[0] == "--help" || argv[0] == "-h" {
		usage(out)
		return nil
	}
	if argv[0] == "--version" {
		argv[0] = "version"
	}
	if argv[0] == "help" {
		if len(argv) > 1 {
			if c := commands[argv[1]]; c != nil {
				c.help(out)
				return nil
			}
		}
		usage(out)
		return nil
	}
	c := commands[argv[0]]
	if c == nil {
		if guess := nearest(argv[0]); guess != "" {
			return usagef("unknown command %q; did you mean aside %s? (aside help lists them)", argv[0], guess)
		}
		return usagef("unknown command %q; aside help lists them", argv[0])
	}
	f := flag.NewFlagSet(c.name, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	if c.flags != nil {
		c.flags(f, o)
	}
	if err = parseFlags(f, argv[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			c.help(out)
			return nil
		}
		return err
	}
	if o.wait.d < 0 || o.wait.d > hub.MaxLifetime {
		return usagef("--wait is between 0s and 168h")
	}
	// A flag beats the environment: ASIDE_ROOM never contradicts an explicit --seat, nor ASIDE_SEAT an explicit --room.
	switch {
	case o.seat == "" && o.room == "":
		o.seat, o.room = os.Getenv("ASIDE_SEAT"), os.Getenv("ASIDE_ROOM")
		if o.seat != "" {
			o.room = ""
		}
		o.seatEnv, o.roomEnv = o.seat != "", o.room != ""
	case o.seat == "" && !strings.HasPrefix(os.Getenv("ASIDE_SEAT"), o.room+"/"):
	case o.seat == "":
		o.seat, o.seatEnv = os.Getenv("ASIDE_SEAT"), true
	}
	id, err := loadIdent()
	if err != nil {
		return err
	}
	a := &app{id: id, f: o, cmd: c.name, out: out}
	if a.c, err = newClient(id.home); err != nil {
		return err
	}
	defer a.c.close()
	// Credentials and remembered seats belong to one hub. Which hub is asked only when one is needed.
	id.scope = func() (string, error) { return a.c.scope(ctx) }
	return c.run(ctx, a, f.Args())
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var o flags
	err := run(ctx, os.Args[1:], &o, os.Stdout)
	if err == nil {
		return
	}
	if errors.Is(err, context.Canceled) {
		os.Exit(130)
	}
	code := 1
	var ue *usageError
	if errors.As(err, &ue) {
		code = 2
	}
	if o.json {
		var he *hub.Error
		if !errors.As(err, &he) {
			he = &hub.Error{Code: "error", Msg: err.Error()}
			if code == 2 {
				he.Code = "usage"
			}
		}
		_ = json.NewEncoder(os.Stdout).Encode(map[string]*hub.Error{"error": he})
	} else {
		fmt.Fprintln(os.Stderr, "aside:", err)
	}
	os.Exit(code)
}
