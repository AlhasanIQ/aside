package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// An explicit but empty room selector (ROOM=""; aside --room "$ROOM" ...) must
// fail instead of falling back to ASIDE_ROOM or the session's bound room.
func TestParseGlobalRejectsEmptyRoom(t *testing.T) {
	for _, args := range [][]string{
		{"--room", "", "say", "hi"},
		{"--room=", "say", "hi"},
		{"say", "hi", "--room="},
		{"--room=", "--room", "r-0123456789ab", "say", "hi"},
		{"--room"},
	} {
		if _, _, err := parseGlobal(args); err == nil {
			t.Errorf("parseGlobal(%q) accepted an empty room", args)
		}
	}
	for _, tc := range []struct {
		args []string
		room string
		rest int
	}{
		{[]string{"say", "hi"}, "", 2},
		{[]string{"--room", "r-0123456789ab", "say", "hi"}, "r-0123456789ab", 2},
		{[]string{"--room=r-0123456789ab", "say", "hi"}, "r-0123456789ab", 2},
		{[]string{"say", "--", "--room="}, "", 3},
	} {
		o, rest, err := parseGlobal(tc.args)
		if err != nil || o.room != tc.room || len(rest) != tc.rest {
			t.Errorf("parseGlobal(%q) = %q %q %v", tc.args, o.room, rest, err)
		}
	}
}

// End to end: with a room bound, an empty explicit selector posts nothing.
func TestEmptyRoomFlagDoesNotPostToBoundRoom(t *testing.T) {
	home := t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ASIDE_HOME", home)
	t.Setenv("ASIDE_ROOM", "")
	t.Setenv("T3CODE_THREAD_ID", "parse-test")
	s, err := localStore()
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.create("bound", 10, time.Hour, false)
	if err != nil {
		t.Fatal(err)
	}
	before := len(r.Events)
	for _, args := range [][]string{{"--room", "", "say", "x"}, {"--room=", "say", "x"}} {
		if err := run(context.Background(), args); err == nil {
			t.Errorf("run(%q) succeeded", args)
		}
	}
	after, err := s.load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Events) != before {
		t.Fatalf("empty --room posted into bound room %s: %d -> %d events", r.ID, before, len(after.Events))
	}
}

func TestExplicitEmptyPositionalRoom(t *testing.T) {
	host, _, r := seats(t, 5)
	if _, err := host.closeRoom(r.ID); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ASIDE_ROOM", r.ID)
	for _, args := range [][]string{{"join", "", "guest"}, {"chat", ""}} {
		if err := run(context.Background(), args); err == nil || !strings.Contains(err.Error(), "invalid room ID") {
			t.Errorf("explicit empty positional room for %s: %v", args[0], err)
		}
	}
}
