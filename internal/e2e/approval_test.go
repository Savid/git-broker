package e2e_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestHeldPushIsAllowed(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	c.clone()
	c.ok(`cd a && printf 'one\ntwo\n' > parser.go && git add parser.go && git commit -qm "Fix parser"`)

	head := strings.TrimSpace(c.ok("cd a && git rev-parse HEAD"))
	old := l.github.Head("savid/a", "main")
	push := c.start("cd a && git push origin HEAD:main")

	// The question holds everything a tool needs to show.
	a := savid.waiting()
	if a.Account != "container" || a.Session != "container" || a.Machine != agentIP || !a.Exact || a.Note != "" || time.Until(a.ExpiresAt) < 50*time.Minute {
		t.Errorf("approval %+v", a)
	}

	if len(a.Needs) != 1 || a.Needs[0].Action != "push" || a.Needs[0].Repo != "github.com/savid/a" || a.Needs[0].Ref != "main" || a.Needs[0].Detail != head[:7]+" to main" {
		t.Errorf("asks for %+v", a.Needs)
	}

	if len(a.Changes) != 1 || a.Changes[0].OldCommit != old || a.Changes[0].NewCommit != head || a.Changes[0].RewritesHistory ||
		len(a.Changes[0].Files) != 1 || a.Changes[0].Files[0].Path != "parser.go" || a.Changes[0].Files[0].Additions != 2 {
		t.Errorf("changes %+v", a.Changes)
	}

	if !strings.Contains(a.Diff, "+two") {
		t.Errorf("diff %q", a.Diff)
	}

	if l.github.Head("savid/a", "main") != old {
		t.Fatal("the push did not wait")
	}

	savid.answer("allow", "")

	r := <-push
	if r.err != nil || !strings.Contains(r.out, "waiting for approval a-1") || !strings.Contains(r.out, "git-broker: allowed") {
		t.Errorf("push: %v\n%s", r.err, r.out)
	}

	if got := l.github.Head("savid/a", "main"); got != head {
		t.Errorf("main is %s, want %s", got, head)
	}

	// It was for that commit only.
	c.ok("cd a && git commit -q --allow-empty -m two")

	push = c.start("cd a && git push origin HEAD:main")

	savid.answer("refuse", "")

	if r = <-push; r.err == nil || !strings.Contains(r.out, "was not allowed") {
		t.Errorf("a second commit: %v\n%s", r.err, r.out)
	}

	// After a no, the same thing cannot be asked again for a while.
	c.refused("cd a && git push origin HEAD:main", "savid said no")

	l.later(61 * time.Minute)

	push = c.start("cd a && git push origin HEAD:main")

	savid.answer("allow", "")

	if r = <-push; r.err != nil {
		t.Errorf("asked again after an hour: %v\n%s", r.err, r.out)
	}
}

func TestAnswerAfterTheClientGaveUp(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 100 * time.Millisecond})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	c.clone()
	c.refused("cd a && git push origin HEAD:main", "nobody has answered yet (a-1)")
	// Asking again does not raise a second question.
	c.refused("cd a && git push origin HEAD:main", "(a-1)")

	savid.answer("allow", "")

	// Another commit does not get in on that answer, and does not use it up.
	c.refused("cd a && git checkout -qb other && git commit -q --allow-empty -m evil && git push origin other:main", "(a-2)")
	c.ok("cd a && git push origin main:main")
	c.refused("cd a && git push origin main:main other:agent/x && git push --force origin main~1:main", "needs approval")
}

// One yes is one push, even when the very same push comes again.
func TestOnceIsOnce(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 100 * time.Millisecond})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	c.clone()

	old := l.github.Head("savid/a", "main")

	c.refused("cd a && git push origin HEAD:main", "(a-1)")
	savid.answer("allow", "")
	c.ok("cd a && git push origin HEAD:main")

	if _, err := l.github.Git("savid/a", "update-ref", "refs/heads/main", old); err != nil {
		t.Fatal(err)
	}

	c.refused("cd a && git push origin HEAD:main", "(a-2)")
}

func TestForcePushIsShown(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 100 * time.Millisecond})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	c.clone()

	if _, err := l.github.Commit("savid/a", "main", "someone else's"); err != nil {
		t.Fatal(err)
	}

	c.refused("cd a && git fetch -q && git push --force origin HEAD:main", "needs approval")

	if a := savid.waiting(); len(a.Changes) != 1 || !a.Changes[0].RewritesHistory {
		t.Errorf("changes %+v", a.Changes)
	}

	savid.answer("refuse", "")
	c.refused("cd a && git push origin :main", "needs approval")

	if a := savid.waiting(); len(a.Changes) != 1 || a.Changes[0].NewCommit != "" || !strings.HasPrefix(a.Needs[0].Detail, "delete") {
		t.Errorf("changes %+v, needs %+v", a.Changes, a.Needs)
	}
}

func TestGitHubMovesWhileAPushWaits(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	c.clone()

	push := c.start("cd a && git push origin HEAD:main")
	savid.waiting()

	theirs, err := l.github.Commit("savid/a", "main", "someone else's")
	if err != nil {
		t.Fatal(err)
	}

	savid.answer("allow", "")

	if r := <-push; r.err == nil {
		t.Errorf("push went over a newer commit:\n%s", r.out)
	}

	// GitHub says so with a 200.
	if e := savid.events("request.finished"); e[len(e)-1].Reason != "GitHub refused the push" {
		t.Errorf("logged %+v", e[len(e)-1])
	}

	if got := l.github.Head("savid/a", "main"); got != theirs {
		t.Errorf("main is %s, want %s", got, theirs)
	}
}

func TestApprovalForAWhile(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	c.clone()

	ask := c.start("git-broker ask savid/a merge:main push:main")
	id := savid.waiting().ID

	// What was asked ahead names no commit, so it needs a time.
	if code := savid.call(http.MethodPost, "/approvals/"+id+"/answer", dict{"decision": "allow"}, nil); code != http.StatusBadRequest {
		t.Errorf("allowing it once = %d", code)
	}

	savid.answer("allow", "8h")

	if r := <-ask; r.err != nil {
		t.Fatalf("ask: %v\n%s", r.err, r.out)
	}

	c.ok("cd a && git push origin HEAD:main && git commit -q --allow-empty -m two && git push origin HEAD:main")
	c.refused("cd a && git push origin HEAD:main2", "it may not push")
	c.refused("git-broker ask savid/a review", "it may not review")

	l.later(8*time.Hour + time.Minute)

	push := c.start("cd a && git commit -q --allow-empty -m three && git push origin HEAD:main")

	savid.answer("refuse", "")

	if r := <-push; r.err == nil {
		t.Error("the approval did not end")
	}

	c.ok("cd a && git push origin HEAD:agent/still-works")
}

func TestQuestionExpires(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 50 * time.Millisecond})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	c.clone()
	c.refused("cd a && git push origin HEAD:main", "(a-1)")
	l.later(time.Hour + time.Minute)

	if code := savid.call(http.MethodPost, "/approvals/a-1/answer", dict{"decision": "allow"}, nil); code != http.StatusConflict {
		t.Errorf("answering an expired question = %d", code)
	}

	c.refused("cd a && git push origin HEAD:main", "(a-2)")
}

func TestTooManyQuestions(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 50 * time.Millisecond})
	c := l.container(agentIP, l.admin().account("container", "12h", grants()))
	c.clone()

	for i := range 3 {
		c.refused("cd a && git commit -q --allow-empty -m x && git push origin HEAD:main", fmt.Sprintf("(a-%d)", i+1))
	}

	c.refused("cd a && git commit -q --allow-empty -m x && git push origin HEAD:main", "already has 3 requests waiting")
}

func TestRevokedApproval(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 100 * time.Millisecond})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	c.clone()
	c.refused("git-broker ask savid/a push:main", "(a-1)")
	savid.answer("allow", "1h")
	savid.must(http.MethodPost, "/approvals/a-1/revoke", nil)
	c.refused("cd a && git push origin HEAD:main", "needs approval")
	c.ok("cd a && git push origin HEAD:agent/standing-access")
}

func TestLimitOnALiveSession(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 100 * time.Millisecond})
	savid := l.admin()
	watchdog := &tool{lab: l, ip: toolIP, login: l.login("watchdog", "limits")}
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	c.clone()
	c.refused("git-broker ask savid/a push:main", "(a-1)")
	savid.answer("allow", "1h")
	c.ok("cd a && git push origin HEAD:main")

	var limit struct{ ID string }

	if code := watchdog.call(http.MethodPost, "/limits", dict{
		"on": dict{"kind": "session", "id": "container"}, "only": dict{"can": []string{"read"}}, "why": "6 pushes in 10 minutes", "for": "15m",
	}, &limit); code != http.StatusCreated {
		t.Fatalf("setting a limit = %d", code)
	}

	// It beats the grant and the approval, on the token already handed out.
	for _, branch := range []string{"agent/two", "main"} {
		c.refused("cd a && git push origin HEAD~1:"+branch, "blocked by a limit on session container, set by watchdog: 6 pushes in 10 minutes (only read until")
	}

	c.refused("cd a && git commit --allow-empty -m x", "blocked by a limit")
	c.ok("cd a && git fetch")

	if code := watchdog.call(http.MethodDelete, "/limits/"+limit.ID, nil, nil); code != http.StatusForbidden {
		t.Errorf("the watchdog lifting its limit = %d", code)
	}

	savid.must(http.MethodDelete, "/limits/"+limit.ID, nil)
	c.ok("cd a && git push origin HEAD:agent/two")

	// One that is left alone ends by itself.
	watchdog.must(http.MethodPost, "/limits", dict{"on": dict{"kind": "everyone"}, "stop": true, "for": "15m"})
	c.refused("cd a && git fetch", "blocked by a limit on everyone")
	l.later(16 * time.Minute)
	c.ok("cd a && git fetch")
}

func TestNarrowedToken(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	c.clone()

	with := func(only string) string {
		return `cd a && T=$(git-broker token -only '` + only + `' -for 30m) && git -c credential.helper= -c credential.http://github.com.helper= ` +
			`-c http.http://github.com/.extraHeader="Authorization: Basic $(printf x:$T | base64 -w0)" `
	}

	c.refused("git-broker token -for 59s", "at least 1m")
	c.ok(with(`{"repos":["github.com/savid/a"],"can":["read"]}`) + "fetch")
	c.refused(with(`{"repos":["github.com/savid/a"],"can":["read"]}`)+"push origin HEAD:agent/x", "blocked by this token's own limit (only read, github.com/savid/a until")
	c.refused(with(`{"repos":["github.com/savid/b"]}`)+"fetch", "blocked by this token's own limit")
	// Asking for more than the account has gets nothing more.
	c.refused(with(`{"can":["read","push"],"branches":["*"]}`)+"push origin HEAD:other", "blocked by account container")
	c.ok("cd a && git push origin HEAD:agent/full-token")
}

func TestGrantsChangeAtOnce(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	c.clone()
	c.ok("cd a && git push origin HEAD:agent/one")

	less := slices.Delete(grants(), 1, 2)
	savid.must(http.MethodPut, "/accounts/container", dict{"session": "12h", "grants": less})
	c.refused("cd a && git push origin HEAD:agent/two", "it may not push")
}

func TestCopiedToken(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	login := savid.account("container", "12h", grants())
	c := l.container(agentIP, login)
	c.clone()

	token := strings.TrimSpace(c.ok("git-broker token"))
	thief := l.container(otherIP, savid.account("other", "12h", []dict{}))
	thief.refused(`git -c credential.helper= -c credential.http://github.com.helper= -c http.http://github.com/.extraHeader="Authorization: Basic $(printf x:`+token+
		` | base64 -w0)" clone https://github.com/savid/a`, "fatal: ")

	if e := savid.events("token.refused"); len(e) != 1 || e[0].Machine != otherIP || e[0].Account != "container" {
		t.Errorf("logged %+v", e)
	}

	c.ok("cd a && git fetch")

	// The container comes back with a new address. It gets a new token by
	// itself, and the old one is dead even at the old address.
	moved := l.container("10.0.0.7", login)
	moved.ok("git clone -q https://github.com/savid/a")

	if e := savid.events("token.moved"); len(e) != 1 || !strings.Contains(e[0].Reason, agentIP) {
		t.Errorf("logged %+v", e)
	}

	if _, _, err := l.broker.Authenticate(t.Context(), token, agentIP); err == nil {
		t.Error("the old token still works")
	}
}

func TestTokenExpires(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	c := l.container(agentIP, l.admin().account("container", "12h", grants()))
	c.clone()

	token := strings.TrimSpace(c.ok("git-broker token"))

	l.later(61 * time.Minute)

	if _, _, err := l.broker.Authenticate(t.Context(), token, agentIP); err == nil {
		t.Error("the token outlived its hour")
	}

	c.ok("cd a && git fetch") // with a new one
}

func TestSessionRunsOut(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "2h", grants()))
	c.clone()
	l.later(2*time.Hour + time.Minute)

	fetch := c.start("cd a && git fetch")

	asks := savid.waiting()
	if asks.ExtendsBy != "2h0m0s" {
		t.Errorf("a yes gives %q", asks.ExtendsBy)
	}

	// It gets the account's 2 hours, so a yes for one hour would be wrong.
	if code := savid.call(http.MethodPost, "/approvals/"+asks.ID+"/answer", dict{"decision": "allow", "for": "1h"}, nil); code != http.StatusBadRequest {
		t.Errorf("extending it for an hour = %d", code)
	}

	if a := savid.answer("allow", ""); a.Needs[0].Action != "extend" {
		t.Errorf("asks for %+v", a.Needs)
	}

	if r := <-fetch; r.err != nil {
		t.Errorf("fetch: %v\n%s", r.err, r.out)
	}

	c.ok("cd a && git push origin HEAD:agent/x")
	l.later(2*time.Hour + time.Minute)

	fetch = c.start("cd a && git fetch")

	savid.answer("refuse", "")

	if r := <-fetch; r.err == nil {
		t.Error("a refused session carried on")
	}

	want := []string{"session.opened", "session.expired", "session.extended", "session.expired"}

	var got []string
	for _, e := range savid.events("session.opened", "session.expired", "session.extended", "session.revoked") {
		got = append(got, e.Type)
	}

	if !slices.Equal(got, want) {
		t.Errorf("logged %v, want %v", got, want)
	}
}

func TestRevoking(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 100 * time.Millisecond})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	other := l.container(otherIP, savid.account("other", "12h", grants()))
	c.clone()
	other.clone()
	c.refused("git-broker ask savid/a push:main", "(a-1)")
	savid.answer("allow", "8h")

	// A token: its machine fetches another.
	var sessions struct {
		Sessions []struct {
			ID     string
			Tokens []struct{ ID string }
		}
	}

	savid.call(http.MethodGet, "/sessions", nil, &sessions)
	savid.must(http.MethodPost, "/tokens/"+sessions.Sessions[0].Tokens[0].ID+"/revoke", nil)
	c.ok("cd a && git fetch && git push origin HEAD:main")

	for _, path := range []string{"/sessions/container/revoke", "/accounts/container/revoke"} {
		var limit struct{ ID string }

		if code := savid.call(http.MethodPost, path, dict{"why": "odd pushes"}, &limit); code != http.StatusOK {
			t.Fatalf("%s = %d", path, code)
		}

		// Nothing works, a new token included, until it is lifted.
		c.refused("cd a && git fetch", "odd pushes")
		c.refused("cd a && git commit --allow-empty -m x", "odd pushes")
		other.ok("cd a && git fetch")

		savid.must(http.MethodDelete, "/limits/"+limit.ID, nil)
		c.ok("cd a && git fetch && git push origin HEAD:agent/back")
	}

	// The approval did not come back with the session.
	c.refused("cd a && git commit -q --allow-empty -m x && git push origin HEAD:main", "needs approval")

	// A deleted account is gone, and one with its name starts from nothing.
	savid.must(http.MethodDelete, "/accounts/container", nil)
	c.refused("cd a && git fetch", "no valid git-broker login")
	savid.account("container", "12h", grants())
	c.refused("cd a && git fetch", "no valid git-broker login")
}

func TestNewLogin(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	c.clone()

	var out struct{ Login string }

	savid.call(http.MethodPost, "/accounts/container/login", nil, &out)
	c.refused("cd a && git fetch", "no valid git-broker login")
	c.ok("echo " + out.Login + " > login && cd a && git fetch")
}

// An upload that is running is cut off when its access ends, but not when its
// time does.
func TestRunningUpload(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change func(l *lab, savid *tool)
		cut    bool
	}{
		"session revoked": {func(_ *lab, savid *tool) { savid.must(http.MethodPost, "/sessions/container/revoke", nil) }, true},
		"token revoked": {func(_ *lab, savid *tool) {
			tokens := savid.events("token.issued")
			savid.must(http.MethodPost, "/tokens/"+tokens[len(tokens)-1].Token+"/revoke", nil)
		}, true},
		"limit set": {func(_ *lab, savid *tool) {
			savid.must(http.MethodPost, "/limits", dict{"on": dict{"kind": "account", "id": "container"}, "only": dict{"can": []string{"read"}}})
		}, true},
		"other limit": {func(_ *lab, savid *tool) {
			savid.must(http.MethodPost, "/limits", dict{"on": dict{"kind": "everyone"}, "only": dict{"branches": []string{"agent/*"}}})
		}, false},
		"token expired": {func(l *lab, _ *tool) { l.later(2 * time.Hour) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			l := newLab(t, options{})
			savid := l.admin()
			c := l.container(agentIP, savid.account("container", "1h30m", grants()))
			c.clone()

			// 6 MB at 2 MB a second.
			upload := c.start(`cd a && head -c 6000000 /dev/urandom > big && git add big && git commit -qm big && NEW=$(git rev-parse HEAD) &&
				{ L="0000000000000000000000000000000000000000 $NEW refs/heads/agent/big"; printf '%04x%s0000' $((${#L} + 4)) "$L"; git rev-list --objects HEAD | cut -d' ' -f1 | git pack-objects -q --stdout; } > ../push &&
				curl -s --cacert ../ca.pem --proxy-cacert ../ca.pem --proxy "$(git config http.http://github.com/.proxy)" --limit-rate 2M -u "x:$(git-broker token)" \
				-H 'Content-Type: application/x-git-receive-pack-request' --data-binary @../push http://github.com/savid/a/git-receive-pack; echo " exit $?"`)

			for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
				if e := savid.events("request.allowed"); len(e) > 0 && savid.running() {
					break
				}

				if time.Since(start) > 15*time.Second {
					t.Fatal("the upload did not start")
				}
			}

			tc.change(l, savid)

			r := <-upload
			if arrived := l.github.Head("savid/a", "agent/big") != ""; arrived == tc.cut {
				t.Errorf("arrived: %v\n%s", arrived, r.out)
			}

			last := savid.events("request.finished")
			if got := strings.HasPrefix(last[len(last)-1].Reason, "cut off: "); got != tc.cut {
				t.Errorf("logged %+v", last[len(last)-1])
			}
		})
	}
}

// running reports whether the newest allowed request has not finished, and is
// the upload: it asks to push to a named branch.
func (c *tool) running() bool {
	c.t.Helper()

	var out struct {
		Events []struct {
			ID, Request int64
			Type        string
			Needs       []struct{ Action, Ref string }
		}
	}

	c.call(http.MethodGet, "/events?limit=1000&type=request.allowed&type=request.finished", nil, &out)

	last := out.Events[len(out.Events)-1]

	return last.Type == "request.allowed" && slices.ContainsFunc(last.Needs, func(n struct{ Action, Ref string }) bool { return n.Ref == "agent/big" })
}

// A new branch or tag shows what the default branch does not have, even if
// another branch has it already: nobody may have looked at that one.
func TestNewBranchIsShown(t *testing.T) {
	t.Parallel()

	for _, target := range []string{"release/1", "refs/tags/v1"} {
		l := newLab(t, options{hold: 100 * time.Millisecond})
		savid := l.admin()
		c := l.container(agentIP, savid.account("container", "12h", append(grants(),
			dict{"repos": []string{"github.com/savid/a"}, "can": []string{"push"}, "branches": []string{"release/*"}, "ask": true})))
		c.clone()
		c.ok("cd a && echo evil > evil && git add evil && git commit -qm evil && git push -q origin HEAD:agent/evil")
		c.refused("cd a && git push origin HEAD:"+target, "needs approval")

		if a := savid.waiting(); len(a.Changes) != 1 || len(a.Changes[0].Files) != 1 || a.Changes[0].Files[0].Path != "evil" || !strings.Contains(a.Diff, "+evil") {
			t.Errorf("%s: shows %+v, note %q", target, a.Changes, a.Note)
		}
	}
}

// Without push access, a tag can still be pushed by an account that may.
func TestTagNeedsNoPush(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	c := l.container(agentIP, l.admin().account("container", "12h", []dict{
		{"repos": []string{"github.com/savid/a"}, "can": []string{"read", "release"}}, {"can": []string{"sign"}},
	}))
	c.clone()
	c.ok("cd a && git push origin HEAD:refs/tags/v1")
	c.refused("cd a && git push origin HEAD:agent/x", "it may not push")
}

func TestAskingAhead(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 10 * time.Millisecond})
	c := l.container(agentIP, l.admin().account("container", "12h", []dict{
		{"repos": []string{"github.com/savid/a"}, "can": []string{"push", "merge"}, "branches": []string{"*"}, "ask": true},
		{"can": []string{"sign"}, "ask": true},
	}))
	c.refused("git-broker ask savid/a sign", "sign commits needs approval")
	c.refused("git-broker ask savid/a 'push:*'", "needs approval")
	// It would allow every command to a bot, unseen.
	c.refused("git-broker ask savid/a 'merge:*'", "with a branch")
}
