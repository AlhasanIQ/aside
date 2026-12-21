package hub

import (
	"context"
	"strings"
	"testing"
)

// BenchmarkPost is one durable post into a room that already holds 500.
// The cost must not grow with the transcript.
func BenchmarkPost(b *testing.B) {
	h, err := Open(b.TempDir() + "/state")
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	res, err := h.Do(ctx, &Request{Op: "open", Actor: who("host"), Board: "bench", Text: "bench", Limit: MaxRetention})
	if err != nil {
		b.Fatal(err)
	}
	q := &Request{Op: "post", Actor: who("host"), Room: res.Room.Room, Text: strings.Repeat("x", 256)}
	for range 500 {
		if _, err = h.Do(ctx, q); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for b.Loop() {
		if _, err = h.Do(ctx, q); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkReadCaughtUp is a seat checking an inbox with nothing new in a room that holds 500 posts.
func BenchmarkReadCaughtUp(b *testing.B) {
	h, err := Open(b.TempDir() + "/state")
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	res, err := h.Do(ctx, &Request{Op: "open", Actor: who("host"), Board: "bench", Text: "bench", Limit: MaxRetention})
	if err != nil {
		b.Fatal(err)
	}
	room := res.Room.Room
	if _, err = h.Do(ctx, &Request{Op: "join", Actor: who("peer"), Room: room, Name: "peer"}); err != nil {
		b.Fatal(err)
	}
	for range 500 {
		if _, err = h.Do(ctx, &Request{Op: "post", Actor: who("host"), Room: room, Text: strings.Repeat("x", 256)}); err != nil {
			b.Fatal(err)
		}
	}
	q := &Request{Op: "read", Actor: who("peer"), Room: room}
	for {
		r, err := h.Do(ctx, q)
		if err != nil {
			b.Fatal(err)
		}
		if len(r.Inbox.Events) == 0 {
			break
		}
	}
	b.ResetTimer()
	for b.Loop() {
		if _, err = h.Do(ctx, q); err != nil {
			b.Fatal(err)
		}
	}
}
