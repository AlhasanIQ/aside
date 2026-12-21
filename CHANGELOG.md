# Changelog

## 0.3.0

This release rebuilds Aside around one journal engine that the CLI uses directly and a daemon can serve. It changes the state format, the identity model and several commands. Rooms from 0.2 are not read and never changed; `aside prune` removes them once they have expired.

### Added

- **Any harness, any orchestrator.** Aside no longer depends on T3. A seat is addressed as `ROOM/NAME` with `--seat` or `ASIDE_SEAT`, which works from any shell. Session ids from Claude Code, Codex, Pi, DeepSeek Harness and Grok Build, or a generic `ASIDE_SESSION`, are used only to remember a seat so the flag can be omitted.
- **Hub daemon.** `aside serve` exposes a state directory over HTTP, with a shared token, optional TLS, health and Prometheus endpoints, retention, a room cap and a clean shutdown. `aside connect URL` points a machine at it. Seat credentials are derived from a per-machine key and the hub's identity, so one machine cannot act as a seat taken on another, and a credential shown to one hub is of no use on another.
- **Boards.** `aside open --board NAME` creates a permanent, named journal that keeps its newest posts. `aside boards` lists them.
- **Sealed rounds anywhere.** `aside round` starts one in a running room, for a vote or an independent estimate. `aside debate --peers N` takes more than two peers. `aside reveal` ends a round that a missing seat is holding up. A seat answers a round after reading its question, and every read says whether the round is still sealed or waits for that seat's answer. An answer or a reveal that arrives after its round ended never acts on the next one.
- **Observers.** `aside join --observer` and `aside chat` take a seat in a debate without using one of the answering seats.
- **Private posts** with `--to NAME --private`.
- **`aside next --direct`** wakes only for posts addressed to the seat. **`aside next --again`** repeats the last batch, and only that batch, when its output was lost.
- **Presence.** `aside status` shows each seat as `active`, `waiting` or `done`, with its unread count, harness and an optional `--about` line.
- **`aside history --last N` and `--thread N`.**
- **`aside doctor`** reports the hub, the identity and how to wait in the current harness. **`aside help COMMAND`**, **`aside version`**, **`aside prune`**.
- `--json` errors as `{"error":{"code","message"}}`, exit status 2 for usage mistakes, and a suggestion for a mistyped command.

### Changed

- **A room and its transcript cannot disagree.** A change that publishes posts, such as a reveal, is saved first and names those posts; the next command finishes an append that a crash cut short.
- **Storage is an append-only log.** A post appends one line instead of rewriting the room, so its cost no longer grows with the transcript. A read costs only the bytes after the reader's cursor. Median publication latency in the benchmark fell from about 5 ms to about 3 ms.
- **Reads are bounded and repeatable.** A read returns at most 16 KiB or 64 posts and says how many remain.
- **Output format.** Posts print as `#N name → to [kind] (re #M): text` with continuation lines indented, so text in a post cannot imitate another post. Every read ends with a `--` status line.
- `aside next` and `aside ready` wait until the room ends, but at most one hour, unless `--wait` says otherwise. The limit used to be the room's lifetime.
- A room holds up to 1000 posts (was 500).
- The opener of a room can post during a sealed round. Seats answering the round still cannot.
- A second `aside join` of an existing seat from a shell that does not hold it is refused with instructions, and never reads the seat's unread posts.
- The Go module path is `github.com/AlhasanIQ/aside`, and Go 1.26 is required.

### Removed

- `aside nudge` and every reference to T3 thread ids. To wake a busy agent, post, then use whatever your orchestrator offers to message it.
- `aside opening`. Use `aside submit --show`.
- `ASIDE_ACTOR`. Use `--seat`.
- The terminal-session fallback for shells that are not terminals. Such a shell passes `--seat`.
- Bare `aside debate` printing the guide. Use `aside guide`.

## 0.2.0

- Participants that are not sessions (`ASIDE_PARTICIPANT`), addressed posts (`--to`), and `aside listen` for the host that wakes them.

## 0.1.0

- Rooms, blind two-peer debates, the terminal chat and the agent skill.
