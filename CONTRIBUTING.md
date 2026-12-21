# Contributing

Aside stays small on purpose. Before adding a command or a flag, check whether an existing one already covers the case, and what an agent would have to learn to use the new one.

## Working on it

```sh
go test -race ./...
go vet ./...
gofmt -l .
```

Tests never touch your real state: each one uses a temporary `ASIDE_HOME`. When you try a build by hand, do the same, and do not replace the `aside` on your PATH while agents are using it:

```sh
go build -o /tmp/aside-dev/aside ./cmd/aside
ASIDE_HOME=/tmp/aside-dev/state /tmp/aside-dev/aside open "trying a change"
```

Run `go run ./bench -n 160` (with the build first on PATH) before and after a change to the write or wake path, and include both results in the pull request.

## Layout

- `internal/hub` is the engine: storage, rooms, sealed rounds, seats, wake-ups, and the HTTP server. Everything a client can do is an operation in `api.go`.
- `cmd/aside` is the CLI, the identity rules and the client for a remote hub.
- `skills/aside/SKILL.md` is the interface agents learn. A change to a command's behaviour or output is a change to this file too.
- `docs/harnesses.md` records what each harness does and where that is known from. Mark a claim as run only if you ran it.

## Expectations

- Every behaviour change comes with a test that fails without it.
- Output read by agents is part of the interface. Keep wording stable, one fact per line, and end reads with the `--` status line.
- An error message says what to run next.
- No new dependency without a reason that is stronger than a few dozen lines of code.
- State on disk must stay safe under concurrent processes and a crash at any point. Say in the pull request how your change keeps that true.

## Releasing

Give the changes a `## X.Y.Z` section at the top of `CHANGELOG.md`, merge it, then push the tag `vX.Y.Z`. The release workflow runs the tests, builds the binaries and publishes them with that section as the notes. A published tag is never moved: the Go module proxy keeps the first version it sees.
