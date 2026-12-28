# git-broker

`git-brokerd` holds GitHub tokens and signing keys and gives service accounts
limited access through it. `git-broker` is the small client on their machines.
[README.md](README.md) says what it does and how to run it.

This program has access to a whole GitHub account. When unsure whether a request
is safe, refuse it. Every change to what is allowed needs a test for what must
stay refused.

## Commands

```bash
make lint test      # golangci-lint, and every Go test with -race
make generate       # regenerate api/rest from api/openapi.yaml
make check          # lint, generate-check, test, govulncheck, tidy-check
make fmt            # gofumpt, goimports
make demo           # git-broker, a fake GitHub and an agent's container in Docker
```

- Before finishing, run `make lint test`.
- `make generate-check` compares generated code with git, so it fails until
  regenerated code is committed.
- The end-to-end tests run the real git, ssh-keygen and, if it is installed, gh.
- Toolchain pins, each bumped in every place it appears: Go in `go.mod`'s
  `toolchain` line, `.tool-versions` and both Dockerfiles; golangci-lint in
  `.tool-versions` and CI. Images are pinned by tag and digest, actions by
  commit. A test compares the Go pins.
- `go.mod`'s `go` line is not a pin but the oldest Go that may build this, for
  distributions that are a patch release behind and fetch no other. Raise it
  when the code or a dependency needs it, or when a later release fixes
  something in the standard library that matters to git-brokerd.
- Run Go through `make`. Run directly, Go needs `GOWORK=off`.
- Never use a real token or a real account in a test or the demo.

## Layout

| Package | What it owns |
| --- | --- |
| `pkg/policy` | The decision: limits, grants, approvals. Pure, no clock |
| `internal/github` | Turning git, REST and GraphQL calls into actions |
| `internal/gateway` | What agents reach: git, gh, signing, tokens |
| `internal/server` | The management API |
| `internal/broker` | Accounts, sessions, tokens, limits, approvals, logins and the log, in SQLite |
| `internal/changes` | What a waiting push would change |
| `internal/visible` | Showing characters that would hide or rewrite text |
| `internal/machine` | Which machine a request comes from |
| `internal/signing` | Signing keys |
| `internal/httpd` | The HTTP servers: TLS, request IDs, access log, shutdown |
| `internal/e2e` | End-to-end tests, against `internal/testutil/fakegithub` |

- One package under `internal/` per concern. It takes an injected `*slog.Logger`
  and returns concrete types.
- `pkg/` holds pure decisions. Lint and the boundary test keep it free of
  `internal/`, `api/`, `net/http`, `database/sql`, the process clock and `rand`.
- `internal/testutil/importguard/boundary_test.go` lists who may import what.
  The gateway and the management API never import each other.
- The gateway knows a git server through `Server` in `internal/gateway/upstream.go`,
  and picks one by the name that repos start with. Only GitHub's API is served. A
  real token never goes with a repo of another server.

## Reading GitHub's calls

- Everything is a list of what is allowed, in `rest.go`, `graphql.go` and
  `graphql_fields.go`. Never block a known bad case where a list of good ones can
  do.
- A GraphQL field that returns an object needs an entry in `sameRepo` or `links`.
  Before adding one, check that it cannot lead to another repo, a fork included.
  Before adding a type, check its plain fields for credentials.
- An ID never says which repo it belongs to. Look it up.
- Forward what was parsed, never the bytes that came in, so GitHub cannot read a
  request differently.
- Refusal texts are logged. They never quote a request's content.
- What a client learns from an ID is decided in `resolve`. Every ID it cannot use
  gets the same answer, and nothing after it may tell them apart.
- Whatever is looked up and shown to whoever approves a request belongs in its
  digest (`Call.facts`), or a yes covers something else once it changes.
- `testdata/open.txt` lists everything that is let through. A test fails when
  something new opens; `UPDATE=1 go test ./internal/github` accepts it.
- To update the schema, download it, strip descriptions and `@deprecated`, and
  read what `testdata/open.txt` gains.
- `testdata/gh-*.jsonl` holds the bodies that a real `gh` sent to `/graphql`
  while it ran the commands in `TestGH` and about 25 more, one per distinct query.
  To record a newer gh, wrap the gateway in `internal/e2e` and save them.

## State

- Every change goes through `Broker.write` and logs an event in the same
  transaction. Nothing is forwarded before its event is saved.
- An event never holds a token, a key or a file's contents.
- Pruning (`prune.go`) is the one change without an event. It keeps what
  explains something in force and what the owner did, and moves
  `pruning.through`, which is how readers learn that they missed events. An
  event that an account can cause at will, through a tool that answers it too,
  must not count as the owner's in `byOwner`.
- What a client sends is cut before it is stored for long (`shorten.go`), by its
  size as JSON. Whoever approves sees all of `needs`, and `note` says what is
  left out of the rest.
- `schema.sql` is version 3, and `migrate` brings older ones up to it, a version
  at a time. Every change to it needs another such step. A new field in stored
  JSON raises the version too: an older build refuses to read a grant or a limit
  it does not fully know.

## API

- `api/openapi.yaml` is the source of truth. `api/rest/` is generated from it by
  ogen: never edit it; commit it.
- To add or change an operation: edit the spec, run `make generate`, implement
  the method on `operations` in `internal/server`, and test it. Name the one
  right it needs in `security`; the tests check every operation against it.
- Approvals, events, limits and sessions hold text from clients. Answer with them
  through `present`, which makes hidden characters visible, and never `convert`.
- Management has to be possible through the API alone, apart from what needs the
  host: management logins, GitHub tokens and certificates.
- Paths live under `/api/v1/`; JSON fields are camelCase. Every operation's
  `default` response is the RFC 9457 `Problem`. Return one of the broker's errors
  for a client error; any other error is logged and answered as a 500.
- Times in the API are UTC.

## Go

- Use the injected logger and its `…Context` methods when a context is in scope.
  A request's context adds its ID to every line.
- Where a test needs to control time, read it from an injected clock.
- Fix lint findings rather than suppressing them. A suppression covers one line,
  names the rule and says why: `//nolint:<linter> // why`.
