# git-broker

git-broker holds your GitHub token and commit-signing keys, so that containers
and agents only ever get limited access through it. It covers git, the `gh`
command and commit signing.

Each agent has a service account with standing grants. git-broker reads what a
request would do from the request itself, and allows it, refuses it, or holds it
until you approve it. You manage everything through an API with a live event
stream. There is no web page: notifications and approval screens belong to a
tool of yours that uses the API.

**First version:** one server (github.com) and accounts with a login file. It
has been tested only against a fake GitHub.

## Try it with a fake GitHub

You need Docker. Nothing here touches the real GitHub.

```sh
make demo
docker exec -it demo-agent sh     # terminal 1: the agent
docker exec -it demo-host sh      # terminal 2: you, on git-broker's own host
```

A clone and a signed push to a branch the agent may use, in terminal 1:

```sh
git clone https://github.com/savid/demo && cd demo
echo hello > hello.txt && git add hello.txt && git commit -m "Say hello"
git push origin HEAD:agent/hello
git log --show-signature -1
```

A push that has to wait. It holds for 90 seconds:

```sh
git push origin HEAD:main
```

Look at it and answer it, in terminal 2, where `~/.curlrc` holds your login:

```sh
curl 'localhost:8081/api/v1/approvals?status=pending' | jq
curl localhost:8081/api/v1/approvals/a-1 | jq -r .diff
curl localhost:8081/api/v1/approvals/a-1/answer --json '{"decision":"allow"}' | jq .status
```

If the 90 seconds are over, run the same push again and it goes through. Two
refusals, in terminal 1:

```sh
git push origin HEAD:release
git clone https://github.com/savid/private
```

Then `curl 'localhost:8081/api/v1/events' | jq` shows it all, and
`print-approvals` prints new requests as they arrive. `make demo-down` removes
the demo.

## Try it on one real repo

Pick a repo you don't mind losing. Use a Linux host that runs nothing else, and
no agents above all: whoever controls git-broker's host is you on GitHub.

- **Put no proxy in front of git-broker**, and that includes Tailscale Serve, a
  load balancer or a tunnel. git-broker tells machines apart by where the
  connection comes from, and ignores forwarding headers because a client can
  write them. Behind a proxy every caller looks like the same machine, so a
  copied token works from anywhere. If the proxy runs on the same host, callers
  look like the host itself, so the same goes for a stolen management login if
  the proxy also passes on the management address.
- **git-broker needs port 443 to itself.** By default it listens on every
  address of the host. If something else uses 443, give git-broker an address of
  its own with `-listen ADDRESS:443`, and point the name clients use at it.
- **No watchdog is running.** The event stream and limits are there for one, but
  nothing counts pushes or refusals yet, so nothing stops an agent that
  misbehaves within its grants except you.

1. **Make a fine-grained token** on GitHub for that one repo, with read and
   write access to Contents, Pull requests and Issues. Leave out Workflows and
   Administration. Then:

   ```sh
   make build && sudo install build/bin/git-brokerd /usr/local/bin/
   sudo useradd --system --home-dir /var/lib/git-broker --create-home git-broker
   sudo -u git-broker sh -c 'umask 077; mkdir -p ~/tokens/github.com; cat > ~/tokens/github.com/YOUR-GITHUB-NAME'
   ```

   Paste the token, then press Enter and Ctrl-D. Its file is named after the
   repo's owner, in lower case. git-brokerd also needs git on its host.

2. **Get a certificate** for the name clients will use. `gh` accepts no port,
   so that name has to answer on 443. On Tailscale:

   ```sh
   sudo tailscale cert --cert-file /var/lib/git-broker/tls.pem --key-file /var/lib/git-broker/tls.key HOST.TAILNET.ts.net
   sudo chown git-broker /var/lib/git-broker/tls.*
   ```

3. **Start it.** Run this as a service once it works. `-sign-email` has to be an
   address of your GitHub account.

   ```sh
   sudo setcap cap_net_bind_service=+ep /usr/local/bin/git-brokerd
   sudo -u git-broker git-brokerd -url https://HOST.TAILNET.ts.net -sign-email YOU@example.com \
     -tls-cert /var/lib/git-broker/tls.pem -tls-key /var/lib/git-broker/tls.key
   ```

   If clients come from other machines on your tailnet, add
   `-tailscale-socket /run/tailscale/tailscaled.sock` to tell them apart by
   device.

4. **Make your management login** on the same host, and keep it in a curl config
   file:

   ```sh
   login=$(sudo -u git-broker git-brokerd login add -name savid -can events,limits,approve,manage)
   (umask 077; echo "header = \"Authorization: Bearer $login\"" > ~/.git-broker)
   ```

5. **Create the container's account.** The answer holds its login, once, and its
   signing key. Add that key to your GitHub account as a signing key.

   ```sh
   curl -K ~/.git-broker localhost:8081/api/v1/accounts --json '{
     "name": "my-container", "session": "12h", "grants": [
       {"repos": ["github.com/OWNER/REPO"], "can": ["read", "pr"]},
       {"repos": ["github.com/OWNER/REPO"], "can": ["push"], "branches": ["agent/*"]},
       {"can": ["sign"]},
       {"repos": ["github.com/OWNER/REPO"], "can": ["push", "merge"], "branches": ["main"], "ask": true}]}'
   ```

6. **Set the container up.** It needs git, and `gh` 2.100 or newer. Copy
   `build/bin/git-broker` into its PATH, save the login to a file, and run:

   ```sh
   git-broker setup https://HOST.TAILNET.ts.net /path/to/login
   printf '#!/bin/sh\nexec git-broker exec /usr/bin/gh "$@"\n' > /usr/local/bin/gh && chmod +x /usr/local/bin/gh
   ```

   Remove any other GitHub login from the container, or it can go around
   git-broker.

## Keep the approving login away from agents

**Whatever holds a login with the `approve` right can approve anything, and one
with `manage` can widen any account.** Run it only where no agent can reach it,
which rules out a laptop that agents use.

- Logins are made with `git-brokerd login add` on git-broker's host, never
  through the API. Service accounts cannot get one.
- The management API has its own address, `127.0.0.1:8081` unless you change it.
  Another address has to be one IP address, uses TLS, and should be reachable
  only from your tool's machine. Tailscale's access rules can do that.
- A login works from one machine only: git-broker's own host, or the one named
  with `-from`. An attempt from elsewhere is refused and logged.
- Give each tool its own login with only the rights it needs.

| Right | Allows |
| --- | --- |
| `events` | Reading the log and its live stream |
| `limits` | Adding limits, not lifting them: for a watchdog |
| `approve` | Reading waiting requests with their changes, and answering them |
| `manage` | Accounts, lifting limits, revoking |

Docker Desktop passes a container's requests to the host's loopback address, so
a container there can reach the management API, though not log in. Don't run
git-broker outside a container on a Docker Desktop machine that also runs
agents.

## The management API

[api/openapi.yaml](api/openapi.yaml) is the reference, and git-brokerd serves it
at `/openapi.yaml`. Everything that happens is one event in the log, and
`GET /api/v1/events/stream` follows it with server-sent events. A tool that was
away carries on from the last event it saw.
[examples/print-approvals.sh](examples/print-approvals.sh) prints new requests
as they arrive.

A reviewing agent is another tool with `events` and `approve`. Requests it
leaves alone wait for you.

What an account may do is decided in this order:

1. **Limits** take access away from a token, a session, an account or everyone.
2. **Grants** are what the account can do without asking. With `"ask": true` it
   has to wait for you.
3. **Approvals** go past the grants, once for one exact request, or for a while
   for the same action, repo and branch.

Repos carry their server, as in `github.com/savid/a`. `main` means that branch
only, and `agent/*` everything below `agent/`.

## What it does not do

- Keys, webhooks, collaborators, secrets, forks, repo settings and auto-merge
  are refused for everyone. So are large files (LFS).
- Some `gh` commands read across repos and are refused: `gh pr status`,
  `gh search`, `gh repo list` and `gh ruleset list`. Titles of linked issues are
  left out, because they can be in another repo.
- `gh codespace`, `gh attestation verify` and full `https://api.github.com`
  addresses ignore git-broker. They fail without another login.
- **Only known bots are caught.** Comments, titles and descriptions that command
  a bot need `merge` access too, so with the grants above they wait for you. That
  covers text that mentions `@dependabot`, `@renovate`, `@mergify`,
  `@mergifyio`, `@copilot`, `@claude`, `@codex`, `@cursor`, `@coderabbitai`,
  `@greptileai` or `@github-actions`, and a line that starts with a lower-case
  command such as `/merge`. Assigning Copilot, or an account whose name ends in
  `[bot]`, counts as well. Any other bot can be commanded without asking, for
  example with `@otherbot merge` or `bors r+`. Commit messages are not checked.
  The list is `botMention` in `internal/github/github.go`; check which bots a
  repo uses before you grant `pr` on it.
- Containers that share an address look like one machine. A token copied from one
  to the other works.
- A signature is not tied to a repo, because a commit does not name one.
- git-broker keeps copies of repos under its data directory to show what a
  waiting push would change.
- The log is never shortened.

## Files

`-data` (`/var/lib/git-broker`) holds everything:

| Path | What |
| --- | --- |
| `tokens/github.com/OWNER` | The real token for one owner's repos. `default` serves the rest. Changes apply at once |
| `keys/ACCOUNT` | Each account's signing key |
| `git-broker.db` | Accounts, grants, limits, approvals and the log. Logins and tokens are kept only as hashes |
| `repos/`, `tmp/` | Copies of repos, and pushes that wait |

`git-brokerd -h` lists the flags. If git-broker is down, git and `gh` stop, and
unsigned local commits still work.

## Development

Go 1.27 and golangci-lint 2.16 (`.tool-versions`). `make check` runs everything;
see [AGENTS.md](AGENTS.md).

## License

[MIT](LICENSE). `internal/github/schema.graphql` is
[GitHub's published schema](https://docs.github.com/en/graphql/overview/public-schema)
without its descriptions.
