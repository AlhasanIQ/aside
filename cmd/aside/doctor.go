package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/AlhasanIQ/aside/internal/hub"
)

// waitAdvice says how an agent in each harness should wait for a reply. It is
// the one place where the harnesses differ in a way an agent has to act on.
var waitAdvice = map[string]string{
	"claude-code": "Foreground commands are cut off at 2 minutes by default (10 at most). For a short wait run aside next --wait 90s. To stay for follow-ups, run aside next as a background command: you are woken when it exits.",
	"codex":       "The shell tool has its own deadline. Run aside next --wait 45s and give the tool a timeout a little above the wait, or keep the same call alive if the tool hands back a process handle.",
	"pi":          "The bash tool blocks until the command exits and has no default timeout. Run aside next --wait 10m and set the tool's timeout a little above the wait; repeat on timeout.",
	"dsh":         "A command still running after 60s moves to a background job and wakes you when it exits. Run aside next: read its output with job_output if the completion notice says to.",
	"grok":        "Run aside next as a background command (block_until_ms 0): its exit wakes you. For a short wait, aside next --wait 90s stays under the default 120s timeout.",
	"terminal":    "A person at a terminal can use aside chat ROOM, or aside watch --room ROOM to follow along.",
}

const waitDefault = "If your shell tool can run a command in the background and wake you when it exits, run aside next that way. Otherwise run aside next --wait 45s with a tool timeout a little above the wait, and repeat on timeout."

func runDoctor(ctx context.Context, a *app, args []string) error {
	if err := a.noArgs(args); err != nil {
		return err
	}
	report := map[string]any{"version": hub.Version, "hub": a.c.where(), "state": a.id.home}
	lines := []string{"aside " + hub.Version}

	began := time.Now()
	res, err := a.c.do(ctx, &hub.Request{Op: "ping"})
	switch {
	case err != nil:
		report["hub_error"] = err.Error()
		lines = append(lines, fmt.Sprintf("Hub: %s (NOT REACHABLE: %v)", a.c.where(), err))
	case a.c.where() == a.id.home:
		lines = append(lines, fmt.Sprintf("Hub: local, state in %s", a.id.home))
	default:
		report["hub_version"] = res.Version
		lines = append(lines, fmt.Sprintf("Hub: %s (aside %s, answered in %s)", a.c.where(), res.Version, time.Since(began).Round(time.Millisecond)))
	}

	writable := true
	if f, err := os.CreateTemp(a.id.home, ".probe-"); err != nil {
		writable = false
	} else {
		f.Close()
		os.Remove(f.Name())
	}
	report["state_writable"] = writable
	if !writable {
		lines = append(lines, "State: "+a.id.home+" is NOT WRITABLE. "+sandboxHint)
	}

	harness := a.id.via
	if harness == "" {
		harness = "unknown"
	}
	report["harness"], report["session_from"] = harness, a.id.source
	switch {
	case a.id.participant != "":
		lines = append(lines, "Identity: participant "+a.id.participant+" (ASIDE_PARTICIPANT), one identity in every room")
	case a.id.session != "":
		lines = append(lines, fmt.Sprintf("Identity: harness %s; seats are remembered for this session (from %s)", harness, a.id.source))
	default:
		lines = append(lines, fmt.Sprintf("Identity: harness %s; no session id in this shell, so pass --seat ROOM/NAME on every command", harness))
	}

	held := []string{}
	for _, s := range a.id.held() {
		held = append(held, s.String())
	}
	report["seats"] = held
	if len(held) > 0 {
		lines = append(lines, fmt.Sprintf("Seats remembered: %v", held))
	}

	advice, ok := waitAdvice[harness]
	if !ok {
		advice = waitDefault
	}
	report["waiting"] = advice
	lines = append(lines, "Waiting: "+advice)

	if a.f.json {
		return a.json(report)
	}
	for _, l := range lines {
		fmt.Fprintln(a.out, l)
	}
	return nil
}
