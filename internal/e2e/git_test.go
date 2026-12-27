package e2e_test

import (
	"net/http"
	"strings"
	"testing"
)

func TestCloneAndSignedPush(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))

	c.clone()
	c.ok("cd a && git push origin HEAD:agent/one")

	if head := l.github.Head("savid/a", "agent/one"); head != strings.TrimSpace(c.ok("cd a && git rev-parse HEAD")) {
		t.Errorf("GitHub has %s", head)
	}

	// The signature has to check out with ssh-keygen, as it would at GitHub.
	var account struct{ SigningKey string }

	savid.call(http.MethodGet, "/accounts/container", nil, &account)

	out := c.ok(`echo "` + email + ` ` + account.SigningKey + `" > allowed && cd a && git -c gpg.ssh.allowedSignersFile=../allowed verify-commit -v HEAD`)
	if !strings.Contains(out, "Good \"git\" signature for "+email) {
		t.Errorf("signature: %s", out)
	}

	// Git's own commands keep working.
	c.ok("cd a && git fetch && git tag -s v1 -m v1 && git -c gpg.ssh.allowedSignersFile=../allowed tag -v v1")
}

func TestRefusedPushes(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	c.clone()

	for branch, reason := range map[string]string{
		"main-anything": "it may not push",
		"agentx/y":      "It may push to agent/*",
		"agent":         "it may not push",
	} {
		c.refused("cd a && git push origin HEAD:"+branch, reason)

		if head := l.github.Head("savid/a", branch); head != "" {
			t.Errorf("%s reached GitHub", branch)
		}
	}

	// One branch that is refused stops the whole push.
	c.refused("cd a && git push origin HEAD:agent/ok HEAD:other", "it may not push")

	if head := l.github.Head("savid/a", "agent/ok"); head != "" {
		t.Error("half a push reached GitHub")
	}

	c.refused("cd a && git push origin HEAD:refs/pull/1/head", "only branches and tags")
	c.refused("git clone https://github.com/savid/b", "it may not read")
	c.ok("git clone -q https://github.com/savid/open")
	c.refused("cd open && git commit -q --allow-empty -m x && git push origin HEAD:agent/x", "it may not push")
}

// What a push option does is up to the server, so none is passed on, not even
// to a branch the account may push to.
func TestPushOptionsAreRefused(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	c.clone()

	const reason = "push options are not passed on"

	c.refused("cd a && git push -o repo.private=false origin HEAD:agent/one", reason)
	c.refused("cd a && git -c push.pushOption=ci.skip push origin HEAD:agent/one", reason)

	// Refused at once: nobody is asked about it.
	c.refused("cd a && git push -o ci.skip origin HEAD:main", reason)

	for _, r := range l.github.Requests() {
		if r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/git-receive-pack") {
			t.Errorf("%s reached GitHub", r.Path)
		}
	}

	if got := savid.events("request.refused"); len(got) != 3 || !strings.Contains(got[0].Reason, reason) {
		t.Errorf("the log says %+v", got)
	}

	c.ok("cd a && git push origin HEAD:agent/one")
}

// What git sends differs with how it pushes.
func TestOrdinaryPushes(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	c.clone()
	c.ok("git clone -q --depth 1 https://github.com/savid/a shallow && cd shallow && git commit -q --allow-empty -m shallow")
	c.ok("cd a && head -c 3000000 /dev/urandom > big && git add big && git commit -q -m big")

	for _, script := range []string{
		"cd a && git push origin HEAD:agent/chunked", // after an empty push that tests the login
		"cd a && git -c http.postBuffer=50000000 push origin HEAD:agent/whole",
		"cd a && git push --atomic origin HEAD:agent/one HEAD:agent/two",
		"cd a && git push origin :agent/one",
		"cd a && git push origin :agent/two HEAD:agent/three",
		"cd a && git push -q origin HEAD:agent/quiet",
		"cd a && git -c protocol.version=0 push origin HEAD:agent/v0",
		"cd a && git -c protocol.version=1 push origin HEAD:agent/v1",
		"cd shallow && git push origin HEAD:agent/shallow",
	} {
		c.ok(script)
	}

	for branch, there := range map[string]bool{
		"chunked": true, "whole": true, "one": false, "two": false, "three": true, "quiet": true, "v0": true, "v1": true, "shallow": true,
	} {
		if (l.github.Head("savid/a", "agent/"+branch) != "") != there {
			t.Errorf("agent/%s is there: %v", branch, !there)
		}
	}
}
