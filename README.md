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

You need Docker with its buildx plugin. Nothing here touches the real GitHub.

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

Look at it and answer it, in terminal 2, where `~/.curlrc` holds your login. A
note, if there is one, says what the diff does not show:

```sh
curl 'localhost:8081/api/v1/approvals?status=pending' | jq
curl localhost:8081/api/v1/approvals/a-1 | jq -r '.note, .diff | values'
curl localhost:8081/api/v1/approvals/a-1/answer --json '{"decision":"allow"}' | jq .status
```

If the 90 seconds are over, run the same push again and it goes through. Two
refusals, in terminal 1:

```sh
git push origin HEAD:release
git clone https://github.com/savid/private
```

Then `curl 'localhost:8081/api/v1/events?limit=1000' | jq` shows the log, and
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
- **A push can reach what the repo's workflows can.** An agent that may push
  `agent/*` can change a script that an existing workflow runs there, and
  GitHub gives workflows the repo's Actions secrets. Set the repo's default
  workflow permissions to read-only, and keep no valuable secrets in it.
- **Protect `main` on GitHub too, and tick "Do not allow bypassing the above
  settings".** git-broker acts as you, and without that tick GitHub lets you
  past your own rule. Don't require an approving review: GitHub does not let you
  approve your own pull requests, and the agent's are yours.

1. **Make a fine-grained token** on GitHub for that one repo, with read and
   write access to Contents, Pull requests and Issues. Leave out Workflows and
   Administration. Then, in a checkout of this repo on the host, with make, git
   and the newest patch release of Go 1.27. Go 1.27.4 builds it too, but lacks
   later security fixes; `make vuln` shows which of them matter here.

   ```sh
   make build && sudo install build/bin/git-brokerd /usr/local/bin/
   sudo useradd --system --home-dir /var/lib/git-broker --create-home git-broker
   sudo -u git-broker sh -c 'umask 077; mkdir -p ~/tokens/github.com; cat > ~/tokens/github.com/YOUR-GITHUB-NAME'
   ```

   Paste the token, then press Enter and Ctrl-D. Its file is named after the
   repo's owner, in lower case. Use the same command to replace it, and leave no
   old token beside it. git-brokerd also needs `git` 2.32 or
   newer, with its https part, and `sh` in its PATH. It does not start without
   them.

2. **Get a certificate** for the name clients will use. `gh` accepts no port,
   so that name has to answer on 443. On Tailscale:

   ```sh
   sudo sh -c 'cd /var/lib/git-broker &&
     tailscale cert --min-validity 720h --cert-file tls.pem --key-file tls.key HOST.TAILNET.ts.net &&
     chown git-broker tls.pem tls.key'
   ```

   **Run the same command every week to renew it**, from cron for example. It
   fetches a new certificate once the old one has under 30 days left, which is
   used without a restart. Without the `chown` it cannot be read,
   and everything stops when the old one runs out; the daemon's log says so from
   two weeks before.

3. **Start it.** Edit [examples/git-brokerd.service](examples/git-brokerd.service),
   which has the commands to install it. `-sign-email` has to be an address of
   your GitHub account. To upgrade, install the new binary and restart the
   service.

   If the host reaches GitHub only through a proxy, set `HTTPS_PROXY` for the
   service. If that proxy opens TLS, its certificate has to be in the system's
   store.

   If clients come from other machines on your tailnet, add
   `-tailscale-socket /run/tailscale/tailscaled.sock` to tell them apart by
   device. Then every client has to be on the tailnet: containers on
   git-broker's own host are refused unless they join it themselves.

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
   git config --global user.name "YOUR NAME"
   printf '#!/bin/sh\nexec git-broker exec /usr/bin/gh "$@"\n' > /usr/local/bin/gh && chmod +x /usr/local/bin/gh
   ```

   If `gh` is not at `/usr/bin/gh`, put its real path there, and the script
   somewhere earlier in the PATH.

   Remove any other GitHub login from the container, or it can go around
   git-broker. If you install `gh` later, run `setup` again.

**The session lasts as long as you set.** After 12 hours here, everything the
container does waits for you to approve an `extend`, reading and signing too. A
no holds for an hour. To undo it sooner, revoke the session and lift that limit.
A yes gives the account's full session length again, which the approval shows as
`extendsBy`.

It can be up to `720h`, 30 days, for an agent that nobody watches. The end of a
session is when git-broker asks you whether the account is still needed, so with
a long one a forgotten container, or a copied login, keeps the account's
standing access for that much longer. Approvals still end after a day at most. If
you make it longer, the open session keeps its end. To start the new length now,
revoke the session and lift that limit.

**Keep the container's login file as safe as a password.** It works from any
machine and gives the account's standing access, signing included. A token it
fetched, and anything you approved, works only on the machine that asked. If the
login is used on another machine, the first one's tokens stop. The log says
`token.moved` if it still had any: after an hour without use there is only a
`token.issued` that names the other machine.

**If a login may have been copied, replace it.** The old one and its tokens stop
at once. Revoking the session is not enough: the login stays valid, and once you
lift the limit the copy works again.

```sh
curl -K ~/.git-broker -X POST localhost:8081/api/v1/accounts/my-container/login | jq -r .login
```

## Several machines with one login

For sandboxes that come and go, one account can work on several machines at once.
Set `"machines": 10` next to its `session`. Without it an account has one, as
above.

- **Each machine has its own session**, called `ACCOUNT@MACHINE`. It runs out, is
  extended, limited and revoked by itself, and what you approve for one machine
  does not count on another. Limits on the account, and revoking it, still cover
  all of them. A no counts for one machine too: another can ask you the same.
- **An address that was used before continues its old session**, with whatever is
  left of its time, its approvals and its limits. A new sandbox can so find the
  last one's extra access, or a session that ran out. Give sandboxes addresses
  that are not used again, or a Tailscale device each, and approve for minutes
  rather than hours.
- **One machine too many is refused**, and the log says `token.refused`. The
  others keep their places. A machine keeps its place until an hour after its
  last token would have ended, also if you revoked that token: up to two hours
  after it was last used. Allow for the sandboxes that ended in that time.
  `GET /api/v1/sessions` shows who has a place, as `heldUntil`.
- **A copied login is harder to notice, and can shut your machines out.** There is
  no `token.moved`, only a `session.opened` from a machine you don't know. It
  takes free places and keeps them for as long as it goes on fetching tokens, and
  then your own are turned away. Replacing the login frees every place and stops
  the copy. Every new machine also starts a full session without asking. Set
  `machines` no higher than you need, and give such an account few grants.
- **A revoked machine stays out** until you lift the limit on its session, and
  its place is free. You can revoke one that was turned away as well, under the
  name in the log. A no to extending a session is less: the machine can ask again
  after an hour, and 30 days after its session ended it starts a new one. A
  sandbox that comes back under another address, or as another Tailscale device,
  is another machine: to shut out whoever has the login, replace the login or
  revoke the account.
- All machines of an account together can have 20 requests waiting for you.
- Lowering the number, or going from one to several or back, ends the account's
  sessions, and its machines start again.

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

Approvals and the log show characters that would hide or rewrite text on a
terminal, or look like a space, as their code, such as `<U+001B>`. What is
passed on keeps them.

A reviewing agent is another tool with `events` and `approve`. Requests it
leaves alone wait for you.

What an account may do is decided in this order:

1. **Limits** take access away from a token, a session, an account or everyone.
2. **Grants** are what the account can do without asking. With `"ask": true` it
   has to wait for you.
3. **Approvals** go past the grants, once for one exact request, or for a while
   for the same action, repo and branch. **For a while covers a lot:** an hour of
   pushing to `main` includes force pushes and deleting it, and an hour of merging
   into `main` includes every pull request into it. GitHub's branch protection
   still applies, if you cannot bypass it.

Repos carry their server, as in `github.com/savid/a`. `main` means that branch
only, and `agent/*` everything below `agent/`. Branches apply to `push`, and to
`merge` as the branch that is merged into. A field the API does not know is
refused, so a misspelt `ask` cannot turn into standing access. An account is
refused too if one of its grants allows without asking what another one asks
for. To allow every branch but `main`, use `["*", "!main"]`.

## What it does not do

- Keys, webhooks, collaborators, secrets, forks, repo settings and auto-merge
  are refused for everyone. So are large files (LFS).
- Push options (`git push -o`) are refused, because some servers change a repo's
  settings by them. A `push.pushOption` in the git config counts too. So is a
  push that announces anything else that git-broker does not know.
- Some `gh` commands read across repos and are refused: `gh pr status`,
  `gh search`, `gh repo list`, `gh ruleset list` and
  `gh pr view --json closingIssuesReferences`. Titles of linked issues are left
  out, because they can be in another repo.
- What you approve has to name its commit. So merging works through
  `gh pr merge` only, and `gh release create` needs `--target <commit>`.
- A release with files cannot be allowed once, because each file is a request of
  its own. Run `git-broker ask OWNER/REPO release` first and allow it for `5m`.
- `gh pr edit --base` needs `merge` access to the new branch. Changing a tag
  through `gh api` needs `release` as well as `push` to every branch.
- Workflows can be started, run again, stopped, turned on and off. Nobody can
  approve a deployment that waits, or a run from a fork.
- A renamed or transferred repo stops working until a grant has its new name.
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
  to the other works, and with one login they share a session and what you
  approved for it, whatever `machines` says.
- A signature is not tied to a repo, because a commit does not name one.
- Commits in a repo's forks can be read through the repo, private forks
  included, by anyone who knows their ID. That is how GitHub stores forks.
- git-broker keeps copies of repos under its data directory to show what a
  waiting push would change. The first push to a large repo can come up before
  its copy is there. Then the approval says so. A new branch or tag is compared
  with the default branch.
- One machine can fetch 100 tokens an hour, and what `-only` narrows one to can
  have 4 KB. Containers that share a login by mistake push each other out with
  every command, and use this up.
- One account can run 32 requests at a time and have 3 pushes waiting, on all its
  machines together. How many
  it makes over time is not limited, so it can use up GitHub's hourly allowance.
- **A full disk stops everything**, because nothing is forwarded before it is
  logged. git-broker limits what it takes itself (see [Files](#files)), and its
  daemon log warns while the disk is nearly full.
- After a write, `may or may not have happened` means that GitHub's answer was
  lost. Look at GitHub before you try again.

## Files

`-data` (`/var/lib/git-broker`) holds everything:

| Path | What |
| --- | --- |
| `tokens/github.com/OWNER` | The real token for one owner's repos. `default` serves the rest. Changes apply at once |
| `keys/ACCOUNT` | Each account's signing key |
| `git-broker.db` | Accounts, grants, limits, approvals and the log. Logins and tokens are kept only as hashes |
| `repos/`, `tmp/` | Copies of repos, and pushes that wait |

**git-broker removes old data by itself.** These flags say when, and `0` keeps
everything:

| Flag | Default | What is removed |
| --- | --- | --- |
| `-keep-log` | `2160h` (90 days) | Events, and approvals that ended, once they are older |
| `-max-log` | `1024` MB | Above that size, the oldest events and ended approvals of the account that takes the most, however new |
| `-max-copies` | `10240` MB | The copies of repos that were used longest ago. They are fetched again when a push needs them |

- Events about a limit you set, a session or an approval that is still in force
  stay.
- 1 GB is about 1.7 million ordinary requests, or 270,000 made as large as
  possible. An agent can make that many within minutes. **It then erases its
  own past**, the evidence of what it did included, and no other account's while
  it takes more than they do. All machines of an account count as one. If the
  account that takes the most has nothing left that may go, such as approvals of
  the last two hours, the log goes over the limit instead. `-max-log` never
  removes changes to accounts and logins, limits you set or lift, or what you
  revoke, but it does remove your answers to the agent's requests. The daemon's
  log warns when it happens. To keep everything, follow the event stream with a
  tool that saves it elsewhere.
- `-max-log` counts what the log holds. The database file can take twice that,
  because of how it fills its pages.
- At most an hour of the log goes by its age each minute, the oldest first. A
  clock that is far ahead takes a day and a half to cost you 90 days of it.
- An approval that has ended keeps which commits it was about, but not the list
  of files or the request's body.
- A tool that follows the log and was away for too long gets `stream.missed`.
- The database file does not get smaller; the room is used again. The copy used
  last always stays, so one large repo can go over the limit.

**To back it up**, stop git-brokerd and copy the whole directory; the database
is more than one file.

**A restore brings back what you took away since:** logins you replaced, sessions
that are open again for up to 30 days, wider grants, and limits that are missing.
Checking once it runs is too late, so start it with clients cut off:

1. Compare the management logins with what you remember, with
   `git-brokerd login list`, and remove the ones that should be gone.
2. Start it with `-listen 127.0.0.1:443`. The management API works, and no other
   machine reaches the rest.
3. Replace the login of every account whose login you replaced since the backup,
   or of all of them if you are not sure. Repeat what you revoked, deleted,
   limited or narrowed.
4. Start it with its usual `-listen`.

Tools
that follow the log have to read it again from the start, with `after=0`: new
events get IDs that they have seen already.

`git-brokerd -h` lists the flags. If git-broker is down, git and `gh` stop, and
unsigned local commits still work.

## Development

Go 1.27.4 or newer and golangci-lint 2.16 (`.tool-versions`). `make check` runs everything;
see [AGENTS.md](AGENTS.md).

## License

[MIT](LICENSE). `internal/github/schema.graphql` is
[GitHub's published schema](https://docs.github.com/en/graphql/overview/public-schema)
without its descriptions.
