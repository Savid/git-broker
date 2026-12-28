package e2e_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/savid/git-broker/internal/gateway"
	"github.com/savid/git-broker/internal/github"
	"github.com/savid/git-broker/internal/testutil/fakegithub"
)

// anotherServer is a git server with an owner and a repo of the same names as
// GitHub's, and a token of its own. It has no API.
func anotherServer(t *testing.T, name string) (*github.Client, *fakegithub.Server) {
	t.Helper()

	const token = "token_of_the_other_server" //nolint:gosec // it opens only the fake

	dir := t.TempDir()

	fake, err := fakegithub.New(dir, map[string]string{"savid": token})
	if err != nil {
		t.Fatal(err)
	}

	for _, repo := range []string{"savid/a", "savid/open"} {
		if err = fake.AddRepo(repo, true); err != nil {
			t.Fatal(err)
		}
	}

	tokens := t.TempDir()
	if err = os.WriteFile(filepath.Join(tokens, "savid"), []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	at, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	return github.New(github.Config{Server: name, Web: at, Tokens: tokens}), fake
}

// Each server has its own repos, tokens and grants, whatever they are called.
func TestTwoServers(t *testing.T) {
	t.Parallel()

	const name = "git.example.com"

	other, fake := anotherServer(t, name)
	l := newLab(t, options{more: []gateway.Server{other}})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", append(grants(),
		dict{"repos": []string{name + "/savid/a"}, "can": []string{"read"}},
		dict{"repos": []string{name + "/savid/a"}, "can": []string{"push"}, "branches": []string{"there/*"}},
		dict{"repos": []string{name + "/savid/a"}, "can": []string{"push"}, "branches": []string{"main"}, "ask": true},
		dict{"repos": []string{name + "/savid/*"}, "can": []string{"read"}, "publicOnly": true})))

	c.clone()
	c.ok("git clone -q https://" + name + "/savid/a there && cd there && git commit -q --allow-empty -m two")

	// A grant for one is none for the other.
	c.ok("cd there && git push origin HEAD:there/x")
	c.refused("cd there && git push origin HEAD:agent/x", "it may not push")
	c.ok("cd a && git push origin HEAD:agent/x")
	c.refused("cd a && git push origin HEAD:there/x", "it may not push")

	if fake.Head("savid/a", "there/x") == "" || l.github.Head("savid/a", "there/x") != "" {
		t.Error("the push went to the wrong server")
	}

	// A push that waits is compared with the server it is for.
	push := c.start("cd there && echo x > only-there && git add . && git commit -q -m three && git push origin HEAD:main")

	if a := savid.answer("allow", ""); a.Needs[0].Repo != name+"/savid/a" || !strings.Contains(a.Diff, "only-there") {
		t.Errorf("the approval shows %+v", a)
	}

	if got := <-push; got.err != nil {
		t.Errorf("%v: %s", got.err, got.out)
	}

	c.ok("git-broker ask " + name + "/savid/a push:there/y")
	c.refused("git-broker ask nowhere.example.com/savid/a read", "ask for an action on a repo")
	c.refused("git -c http.proxy=$(git config http.http://github.com/.proxy) ls-remote http://nowhere.example.com/savid/a", "403")

	// Whoever has no login does not learn which servers there are.
	for _, target := range []string{"http://nowhere.example.com/savid/a/info/refs", "http://" + name + "/savid/a/info/refs?service=git-upload-pack"} {
		if status, body := l.raw(l.gateway, otherIP, http.MethodGet, target, "", nil, ""); status < 400 || strings.Contains(body, name) || strings.Contains(body, "github.com") {
			t.Errorf("%s = %d %s", target, status, body)
		}
	}

	// A repo with the same name is public at GitHub. This server cannot say.
	c.ok("git clone -q https://github.com/savid/open")
	c.refused("git clone https://"+name+"/savid/open closed", "it may not read")

	// The API is GitHub's only.
	call := l.client(savid, append(grants(), dict{"repos": []string{name + "/savid/a"}, "can": []string{"read"}}))
	if status, _ := call(http.MethodGet, "/repos/savid/a", ""); status != http.StatusOK {
		t.Errorf("GitHub's API answered %d", status)
	}

	for _, f := range []*fakegithub.Server{l.github, fake} {
		for _, r := range f.Requests() {
			if !r.Authorized {
				t.Errorf("%s %s came with the wrong token", r.Method, r.Path)
			}
		}
	}

	for _, r := range fake.Requests() {
		if !strings.Contains(r.Path, "/info/refs") && !strings.Contains(r.Path, "/git-") {
			t.Errorf("%s %s reached a server without an API", r.Method, r.Path)
		}
	}
}

// With GitHub alone, setup leaves the files it always did.
func TestSetupForGitHubAlone(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	c := l.container(agentIP, l.admin().account("container", "12h", grants()))

	if saved := c.ok("cat .config/git-broker/client.json"); strings.Contains(saved, "servers") {
		t.Errorf("client.json holds %s", saved)
	}

	if hosts := c.ok("git config --global --get-regexp '^(url|http|credential)' | grep -v github.com || true"); hosts != "" {
		t.Errorf("git config has %s", hosts)
	}
}

// setUp points a container at another git-broker, and returns what setup says.
func (c *container) setUp(h http.Handler, login string) (string, error) {
	c.t.Helper()

	srv := httptest.NewTLSServer(h)
	c.t.Cleanup(srv.Close)

	return c.run("printf %s " + login + " > login && git-broker setup " + srv.URL + " login")
}

// A git-broker with fewer servers must not leave the others going to the one
// before, which would get its token.
func TestSetupLeavesOldServers(t *testing.T) {
	t.Parallel()

	const name = "git.example.com"

	other, _ := anotherServer(t, name)
	first, second := newLab(t, options{more: []gateway.Server{other}}), newLab(t, options{})
	c := first.container(agentIP, first.admin().account("container", "12h", grants()))
	login := second.admin().account("container", "12h", grants())

	c.ok("git config --global http.http://" + name + "/.sslVerify true") // not from setup

	if out := c.ok("git config --global --get-regexp insteadof"); !strings.Contains(out, name) {
		t.Fatalf("the first setup left %s", out)
	}

	out, err := c.setUp(from(agentIP, second.gateway), login)
	if err != nil || !strings.Contains(out, "no longer goes through git-broker for "+name) || !strings.Contains(out, "as container, for github.com\n") {
		t.Errorf("setup said %q, %v", out, err)
	}

	if left := c.ok("git config --global --get-regexp example.com"); left != "http.http://"+name+"/.sslverify true\n" {
		t.Errorf("git config still has %s", left)
	}

	c.clone()
}

// What git-broker says goes into the git config, so it has to be a host.
func TestSetupChecksServers(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	login := l.admin().account("container", "12h", grants())
	c := l.container(agentIP, login)

	files := "cat .gitconfig .config/git-broker/client.json .cache/git-broker/token.json"
	before := c.ok(files)

	serve := func(servers ...string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == "/broker/v1/token" {
				_ = json.NewEncoder(w).Encode(dict{"account": "container", "servers": servers}) //nolint:errchkjson // strings

				return
			}

			from(agentIP, l.gateway).ServeHTTP(w, r)
		})
	}

	for _, server := range []string{"", "*.com", "a/b", "x\ny", "GitHub.com", "user@git.example.com", "git.example.com:", "git.example.com:80/x", ".com", "https://git.example.com"} {
		if out, err := c.setUp(serve("github.com", server), login); err == nil || !strings.Contains(out, "not a host's name") {
			t.Errorf("%q: %v: %s", server, err, out)
		}
	}

	if c.ok(files) != before {
		t.Error("a refused setup changed something")
	}

	if out, err := c.setUp(serve("github.com", "git.example.com:3000"), login); err != nil || !strings.Contains(out, "for github.com, git.example.com:3000\n") {
		t.Errorf("setup said %q, %v", out, err)
	}

	// An older git-broker does not say, and has GitHub alone.
	if out, err := c.setUp(serve(), login); err != nil || !strings.Contains(out, "for github.com\n") {
		t.Errorf("setup said %q, %v", out, err)
	}
}
