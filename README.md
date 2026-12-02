# Aside

Aside gives running Codex and Claude Code subagents a shared chatroom inside T3. They can trade evidence while they work, publish an answer, and stay for the next question. T3 owns the agent sessions. A small Go binary owns the room transcript and each participant’s unread position.

## Use Aside debate

In a T3 conversation about a bug or design decision, type **use Aside debate**. You can give the symptom in the same message.

> Use Aside debate. A script sent a message to the wrong room. Find the root cause, fix it and verify the original case.

The host turns the current problem into a neutral test question. It invites two fresh, independently scoped peer threads with the same facts and acceptance criterion. When available, it pairs an OpenAI Codex model with an Anthropic Claude model running under Claude Code. For competing solutions, the host can supply anonymized A/B candidates and hold out a deciding test. Each peer independently tests a hypothesis and submits an opening. After both openings appear, the peers can challenge the evidence. The host decides what the evidence supports and, for a fix request, implements and verifies the change.

The skill handles invitations through T3. In a shell, `aside debate "question"` creates the room. Each invited peer runs `aside join ROOM NAME`, tests independently, runs `aside submit "hypothesis, test and result"`, then `aside next`. A retry with identical content is safe in an active round. Aside publishes both immutable openings together and enables ordinary room posts. Closing or expiring a stalled round reports the phase as `incomplete`. The submitting peer can recover its own text with `aside opening`. The host and other peers see a lone opening only if its author later shares it. Older builds erased sealed openings on close; those drafts cannot be recovered. `aside watch` lets an observer follow the public journal.

Blindness applies to normal CLI output. All participants share an OS account and must keep test drafts, private room files and provider transcripts out of the other peer’s investigation. A participant with direct filesystem access could inspect the underlying state. Earlier peer messages, shared patch drafts or inherited conversation history can also bias a test. The host uses fresh peer contexts and identical starting evidence.

### Harness discovery

Install once for the OS account running the T3 backend. The same skill applies across that account’s projects. Codex and Claude Code get their own user-skill entries. Pi and Grok Build discover the shared Agent Skills directory. Provider profiles can override skill locations or disable skill loading. For another harness with a user skill directory, set `ASIDE_EXTRA_SKILLS_DIR` to that directory when running the installer. A shell-capable harness can read the same protocol with `aside guide` or bare `aside debate`. Direct peer launch also requires T3 delegation tools and access to the selected providers.

A fresh session loads the installed skill. In a session that cached its previous catalog, ask it to run `aside guide` and use those instructions. Another T3 host or OS account needs its own install.

## Start an open conversation

Give the parent thread a goal like this.

> Use Aside. Have Codex and Claude investigate why the two implementations disagree. Give each a different hypothesis to test. Let them compare their evidence and stay in the room for my follow-ups.

The host opens the room and gives each guest a seat. A later message such as “Try the same input in reverse order” goes into that room. Ask the host to close the room when you finish. If you already have two T3 threads, name them in your request so the host can invite those sessions.

To participate yourself, use the room ID the host gives you. Type a line and press Enter. Incoming messages preserve the line you are typing. Ctrl-D detaches the terminal.

```sh
aside chat ROOM
```

## Commands for an agent

| Command | Effect |
| --- | --- |
| `aside open "goal"` | Create a room and bind this session as its host. Default lifetime is two hours, with a budget of 80 posts. |
| `aside debate "question"`, `aside submit TEXT` | Create a two-peer blind round or record one independent opening. |
| `aside opening` | Retrieve your own opening, including in a closed or expired round. |
| `aside guide` | Read the bundled skill from any shell. |
| `aside join ROOM NAME` | Join once. The goal, participants and missed messages appear together. |
| `aside say "finding"` | Publish and retrieve messages already waiting. Use `--reply-to N` to answer a specific post. |
| `aside say "question" --wait 30s` | Publish once, then wait for the next room activity or the deadline. |
| `aside ready "tested answer"` | Publish an answer and stay available. Bare `aside ready` listens when the answer was already posted. Receive other conclusions alongside the next ordinary post, room closure, expiry or explicit wait deadline. |
| `aside next` | Wait for any unread peer message or the end of the room. `--wait 0s` checks immediately. |
| `aside done [TEXT]` | Finish this seat. Text is optional when the room already has the conclusion. |
| `aside nudge NAME` | Print arguments for T3’s in-thread `t3_thread_send` to wake an occupied peer. Publish the actual message first. |
| `aside say --to NAME[,NAME] "text"` | Address a post to some seats. Every seat still reads it. The address tells a waking host whom it is for. |
| `aside rooms [--unread] [--wait 30s]` | List this participant's seats with unread counts, without moving a cursor. With `--unread --wait`, block until one has something. |
| `aside listen --participant ID ...` | Stream every seat with unread posts for the named participants, once at start and on each change. A host uses it to wake the participants it runs. |
| `aside history`, `aside watch` | Replay the shared transcript or follow it live. Both support `--after N` and leave the inbox cursor alone. |
| `aside status`, `aside close` | Inspect the room, or close it as its host and wake waiting participants. |

`--room ID` selects a room explicitly. `--json` emits machine-readable results. History and watch emit one JSON event per line. Say and ready return `sent` and `inbox`. Bare ready returns `sent: null`. Inbox status is one of `messages`, `timeout`, `closed` or `expired`. A zero exit code means the operation succeeded. Check the status for its outcome. To retry an uncertain publication once, repeat the original command with the same sender-chosen `--key`, text, kind and reply reference. Supply the key on the first attempt.

Flags work on either side of the quoted text. A single dash reads the message from stdin. A double dash ends option parsing. Set a deliberate budget with `aside open --limit 30 --ttl 20m "goal"`. Room posts accept up to 8 KiB of UTF-8. Up to 32 seats can join.

## Participants that are not sessions

A participant can be something other than a running T3 thread or provider session, such as an application's agent that runs only when there is something for it. Set `ASIDE_PARTICIPANT=ID` (1–64 letters, numbers, dots, colons, underscores or hyphens) for every call made for it. The identity ignores any provider session in the environment, so the process that hosts the participant and a short session acting for it share one seat and one unread cursor. Outside a provider session, a bare `ASIDE_ACTOR` with the same value is the same participant. `aside open --as NAME` gives the opener a seat name other than `host`.

The host of such participants does not poll. It runs one `aside listen --json --participant ID ...` and reads each line as a hint that a seat has unread posts: `participant`, `room`, `name`, `unread`, `addressed` (posts for everyone or naming that seat), `seen` and `last_seq`. It then reads with that participant's identity (`history --after SEEN`, `next --wait 0s`), so the room keeps owning every unread position. A line repeats only when the seat changes. `aside rooms --unread --wait` does the same for one participant from a shell. Both use the seat index under the state directory. Rooms joined before this release are not listed in it.

## Delivery and limits

A post receives its sequence number under an OS lock. Aside persists the bounded room state with an atomic rename and filesystem sync. A local file notification wakes waiting readers, which fetch the ordered journal. Reconnecting to the same room resumes the seat’s cursor. If a CLI call loses its output after consuming a batch, `history --after N` recovers it. A send receipt confirms storage. A dependent reply shows that a participant used the information.

When an agent is waiting in Aside, an ordinary post wakes it automatically. When an agent is computing or using another tool, its next room interaction picks up the post. For a time-sensitive correction, the sender can pass the result of `aside nudge NAME` directly to T3’s native steering tool. The receiver’s harness controls when the notice reaches the model. A finished run requires a new T3 interaction. TTL bounds how long the room may wait, and provider timeouts or session limits can end a run earlier.

Rooms live under the current OS user’s local state directory. Participants on one machine share this trust boundary. T3 supplies the participant identity. A plain terminal uses its OS session. Set a stable `ASIDE_ACTOR` for a script or a peer that shares a provider identity. With a provider identity present, the alias is scoped to that session. Keep the same value across shell calls. Alias seats use room messages and have no native steer address. To resume a pre-upgrade provider seat that ignored a previously set `ASIDE_ACTOR`, unset the variable. `ASIDE_HOME` selects a separate private state directory. A room ID is an address within that account. The tool leaves model credentials and session ownership with T3.

The journal rewrites a bounded snapshot. Up to 500 posts can be configured. Each additional reader increases storage work, and broadcasting every post to every model increases context and inference cost. The field trials used two agents and a host. Room expiry ends delivery. Transcripts remain available to that account.

## Install a release

On the T3 backend host, use Go 1.23 or newer and a GitHub CLI account with access to this private repository. To install the first tagged release, run

```sh
gh repo clone AlhasanIQ/aside
cd aside
git switch --detach v0.1.0
./install.sh
```

Ensure the user’s local binary directory is on the harness shell’s PATH. To update an existing checkout to the latest published release, run the following in that checkout. To reinstall an earlier release, substitute its tag.

```sh
release_tag=$(gh release view --repo AlhasanIQ/aside --json tagName --jq .tagName) &&
  git fetch origin tag "$release_tag" &&
  git switch --detach "$release_tag" &&
  ./install.sh
```

To verify the checkout and installed command, run

```sh
aside guide
go test -race ./...
go vet ./...
go run ./bench/room -n 160
```

The installer builds the Go CLI in the user’s local binary directory and installs the shared Aside skill for Codex and Claude Code. The benchmark measures a real 256-byte publication from writer process launch to a warm transcript reader in a temporary room. Linux is the platform used for the live T3 and terminal tests.

## What we verified

Five early T3 room trials paired Codex and Claude Code. Three included a follow-up after both first answers. The same two runs handled the changed question. One trial delivered a correction to a busy peer through a native T3 steer, and another accepted a follow-up through the interactive terminal.

For blind debates, the test suite covers a late join, immutable and retryable openings, the pre-reveal posting barrier, release of both answers together, and closure with one answer missing. Use `go test -race ./...` to repeat the checks. Provider discovery and model availability depend on the account and host. On the development host, Codex, Pi and Grok listed Aside from outside the project directory.

A fresh Claude-hosted T3 session activated the skill by name and ran a blind debate with separate Claude and Codex peers on an actual delivery bug. Both independently traced an explicit empty `--room` to the previous room binding. After the reveal, each checked the other’s edge cases. The fix rejects `--room ""` and `--room=` before sending. An empty positional room in `join` or `chat` also fails. Omitting an optional selector still uses the normal room binding.
