package e2e_test

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// What a yes to signing one commit covers.
func TestSigningIsForOneCommit(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", []dict{
		{"repos": []string{"github.com/savid/a"}, "can": []string{"read"}},
		{"can": []string{"sign"}, "ask": true},
	}))
	c.ok("git clone -q https://github.com/savid/a")

	for _, decision := range []string{"allow", "refuse"} {
		commit := c.start("cd a && git commit --allow-empty -m " + decision)

		if a := savid.answer(decision, ""); !a.Exact || !strings.HasPrefix(a.Needs[0].Detail, "tree ") {
			t.Errorf("asks for %+v, exact %v", a.Needs, a.Exact)
		}

		if r := <-commit; (r.err == nil) != (decision == "allow") {
			t.Errorf("%s: %v\n%s", decision, r.err, r.out)
		}
	}
}

// Setting a machine up again for another account leaves nothing of the first.
func TestSetupForAnotherAccount(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	c := l.container(agentIP, savid.account("first", "12h", grants()))
	second := savid.account("second", "12h", grants())
	key := c.ok("git config user.signingKey")
	url := strings.TrimSpace(c.ok("git config http.http://github.com/.proxy"))

	c.refused("echo wrong > other && git-broker setup "+url+" other", "no valid git-broker login")
	c.ok("git-broker token")

	if out := c.ok("echo " + second + " > other && git-broker setup " + url + " other"); !strings.Contains(out, "as second") {
		t.Errorf("setup said %q", out)
	}

	if c.ok("git config user.signingKey") == key {
		t.Error("it still signs with the first account's key")
	}

	c.clone()

	for _, e := range savid.events("request.allowed") {
		if e.Account != "second" {
			t.Errorf("a request ran as %s", e.Account)
		}
	}
}

// A narrowed token that is not narrowed is refused, not handed out in full.
func TestNarrowingToNothing(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	login := l.admin().account("container", "12h", grants())

	for _, body := range []string{`{"only":null}`, `{"only":{}}`, `{"only":{"can":[]}}`, `{"only":{"actions":["read"]}}`, `{} {"only":{"can":["read"]}}`} {
		if code, out := l.raw(l.gateway, agentIP, http.MethodPost, "/broker/v1/token", login, nil, body); code != http.StatusBadRequest {
			t.Errorf("%s = %d %s", body, code, out)
		}
	}
}

// A repo that is made private is private at once.
func TestRepoMadePrivate(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	do := l.client(l.admin(), []dict{{"repos": []string{"github.com/savid/*"}, "can": []string{"read"}, "publicOnly": true}})

	if code, out := do("GET", "/repos/savid/open", ""); code != http.StatusOK {
		t.Fatalf("while public = %d %s", code, out)
	}

	l.github.MakePrivate("savid/open")

	if code, out := do("GET", "/repos/savid/open", ""); code != http.StatusForbidden {
		t.Errorf("once private = %d %s", code, out)
	}
}

// GitHub going quiet ends a request, which would otherwise be held for good.
func TestGitHubGoesQuiet(t *testing.T) {
	t.Parallel()

	quiet := make(chan struct{})

	l := newLab(t, options{patience: 100 * time.Millisecond, wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/labels") {
				<-quiet
			}

			next.ServeHTTP(w, r)
		})
	}})
	t.Cleanup(func() { close(quiet) })

	savid := l.admin()
	do := l.client(savid, grants())

	if code, out := do("GET", "/repos/savid/a/labels", ""); code != http.StatusBadGateway || !strings.Contains(out, "could not be reached") {
		t.Errorf("%d %s", code, out)
	}

	if e := savid.events("request.finished"); len(e) != 1 || e[0].Status != http.StatusBadGateway {
		t.Errorf("logged %+v", e)
	}
}
