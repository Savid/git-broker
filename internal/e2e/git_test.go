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
