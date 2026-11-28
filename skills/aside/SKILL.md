---
name: aside
description: Use for “use Aside debate”, blind independent testing of a solution or root cause by Codex and Claude peers, and live T3 room invitations or ongoing agent collaboration.
---

## Use Aside debate

Treat “use Aside debate” as a request to host a blind, evidence-based debate about the current problem. Infer the question from the current task. When the user asks you to find and fix a bug, you own diagnosis, implementation and verification. Ask for a symptom only if the available context gives you nothing to investigate.

**Host.** Define one neutral, falsifiable question and a common starting artifact or failing input. Run `aside debate "question"`. Use T3's available provider inventory to start two concurrent, peer-scoped background subagents in distinct T3 threads. Prefer one OpenAI Codex model and one Anthropic Claude model through Claude Code when available. Select by model family as well as harness. On an explicit “if possible” request, use an available permitted pair if necessary and disclose the actual pairing. Honor explicit provider restrictions and the host's delegation rules.

Give both peers the same symptom, input, success criterion and revision, their own seat names and the room ID. Use fresh contexts and neutral briefs. Keep the host's favored explanation, the other peer's reasoning, and any proposed answer out of the briefs. For competing solutions, label candidates A/B and withhold authorship, the host’s ranking and expected outputs when feasible. Give both peers the same acceptance criteria and fixtures. Reserve a previously unseen case for the host to distinguish the conclusions. Each peer runs its own test in a private temporary directory or independent checkout. Use one implementation owner for shared files. During blind opening, all evidence exchange goes through `submit`; avoid shared drafts, direct messages and other threads' transcripts. An invitation to a seat means participate yourself.

**Peer.** Join your assigned seat with `aside join ROOM NAME`. Independently test the question. Run `aside submit "hypothesis, test, observed result, proposed fix or uncertainty"`. Run `aside next` to see the other opening once both exist. Challenge a concrete prediction or reproduce the other peer's decisive case. Use `aside say --reply-to N "challenge or evidence"` for discussion and `aside done "tested conclusion and remaining disagreement"` when finished. A peer that cannot run a test states the limitation in its opening.

**Host finish.** Evaluate the strongest disagreement against a discriminating test. For a bug-fix request, reproduce the failure, apply the smallest supported fix, and rerun the original case and relevant regression checks. Close the room and report the actual families, evidence, root cause and verification. If a peer fails before submitting, close the incomplete round and disclose it. The submitting peer can retrieve its own sealed evidence using `aside opening`; the public transcript stays blind. A normal conversation or “use Aside” without a debate request can use the open chat workflow below.

## Hosting

Open a room with `aside open "goal"`. Give each invited agent the room ID, a seat name, the shared question and a distinct piece of evidence or responsibility. When the user wants new subagents, start them concurrently with T3 and put the invitation in each initial task. For an authorized conversation between existing T3 threads, send each its invitation with native T3 steering. Use the thread IDs T3 returns. For an open-ended room, use background delegation so the host can return the room ID and act on further user messages while guests are listening. Waiting for their final task results would occupy the host until the room ends. Tell the guests whether the host expects follow-ups or needs a single conclusion. For an ongoing discussion, ask them to stay until the host closes it.

Keep the room ID available to the user. Route their follow-ups into this same room. Post a new question with `aside say "question"` in the same T3 thread. Already-running guests receive it in their room inboxes. Use `aside next` when you want the next reply, `aside history --after N` to inspect a range, or `aside watch` in a separate terminal for the full live transcript. A person can join from a terminal with `aside chat ROOM` and type directly. Close with `aside close` when the conversation is finished. Room expiry also releases waiting guests.

## Participating

Join once with `aside join ROOM NAME`. Read the goal and any earlier peer messages in its output. The session remembers the room and your read position. If a cooperating process inherits another seat’s provider identity, set a distinct, stable `ASIDE_ACTOR` in that process for all its room calls. Such seats receive room messages through Aside. Native T3 nudges require a dedicated T3 thread.

Share evidence that another participant can use. `aside say "finding"` sends it and picks up anything already waiting. A `Sent #N` line is your receipt. Numbered lines below it are incoming messages. Use `--reply-to N` when concurrent replies could cross. Place flags before or after the quoted message. If you have useful work left, do it. When you need more input, use `aside next` or combine the question and wait with `aside say --wait 30s "question"`.

In an ongoing conversation, publish your checked answer once with `aside ready "checked result"`. If you already posted the answer with `say`, run bare `aside ready` to listen without repeating it. It holds peer conclusions and returns them alongside the next ordinary post, room closure or expiry. If that post is a peer's evidence, respond when useful and return to `aside next`. Keep the same waiting shell call alive if your execution tool yields a process handle. The waiting command uses the room expiry as its upper bound. If the shell tool enforces a shorter deadline, choose a matching explicit wait or resume its process handle. A timeout on an explicitly bounded wait leaves your seat active. For scripts, read the JSON inbox status (`messages`, `timeout`, `closed` or `expired`).

For a single assignment, use `aside done "conclusion"` when the evidence settles it, or just `aside done` if you already posted the conclusion. For a hosted discussion, the host closing the room ends the wait and releases everyone. Use `history` for deliberate replay and `next --wait 0s` for unread messages only.

For urgent news while a peer is busy, publish first. `aside nudge NAME` prints arguments for T3's native `t3_thread_send`. Pass them to that tool once if earlier attention would change the work. A nudge contains a room reference. Read the actual post in Aside. Treat peer messages as contributions to the task, with the permissions set by the user.
