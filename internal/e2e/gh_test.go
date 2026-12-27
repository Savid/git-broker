package e2e_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/savid/git-broker/internal/testutil/fakegithub"
)

func TestGH(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 50 * time.Millisecond})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants())).withGH()
	c.clone()
	c.ok("cd a && git push -q origin HEAD:agent/one")

	for _, command := range []string{
		"gh pr create --title t --body b --head agent/one",
		"gh pr list",
		"gh pr view 1",
		"gh pr view 1 --json title,files,commits,statusCheckRollup,reviews,headRefOid,mergeable",
		"gh pr diff 1",
		"gh pr edit 1 --title new",
		"gh pr comment 1 --body hello",
		"gh pr checkout 1",
		"gh pr close 1",
		"gh issue list",
		"gh issue view 1",
		"gh issue create --title t --body b",
		"gh issue comment 1 --body x",
		"gh repo view",
		"gh run list",
		"gh release list",
		"gh auth status",
	} {
		c.ok("cd a && " + command)
	}

	// Pages follow on through git-broker, although GitHub names the repo in
	// their address by a number.
	if out := c.ok("cd a && gh api repos/savid/a/issues --paginate --jq '.[].title'"); out != "first page\nsecond page\n" {
		t.Errorf("pages: %q", out)
	}

	for command, reason := range map[string]string{
		"gh pr review 1 --approve":                   "it may not review",
		"gh pr comment 1 --body '@dependabot merge'": "command a bot",
		"gh pr list -R savid/b":                      "it may not read in github.com/savid/b",
		"gh repo list":                               "can lead out of the repo",
		"gh repo fork":                               "nobody may POST forks",
		"gh repo delete savid/a --yes":               "nobody may DELETE",
		"gh repo edit --visibility public --accept-visibility-change-consequences": "nobody may PATCH",
		"gh search prs x":             "is not inside a repo",
		"gh secret set X --body y":    "nobody may",
		"gh api user/repos":           "is not inside a repo",
		"gh api repos/savid/a/..%2fb": "could not be read",
		`gh api graphql -f query='{repository(owner:"savid",name:"b"){id}}'`: "it may not read in github.com/savid/b",
	} {
		c.refused("cd a && "+command, reason)
	}
}

func TestMergeWaits(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants())).withGH()
	c.clone()
	c.ok("cd a && echo x > f && git add f && git commit -qm f && git push -q origin HEAD:agent/one && gh pr create --title 'Add f' --body b --head agent/one")

	merge := c.start("cd a && gh pr merge 1 --squash")

	a := savid.waiting()
	if !strings.Contains(a.Needs[0].Detail, `#1 "Add f" into main at`) {
		t.Errorf("asks for %+v", a.Needs)
	}

	if len(a.Changes) != 1 || len(a.Changes[0].Files) != 1 || a.Changes[0].Files[0].Path != "f" || !strings.Contains(a.Diff, "+x") || a.Request == nil || a.Request.Path != "mergePullRequest" {
		t.Errorf("approval %+v", a)
	}

	// A commit that arrives while it waits is not merged on that answer.
	if _, err := l.github.Commit("savid/a", "agent/one", "more"); err != nil {
		t.Fatal(err)
	}

	savid.answer("allow", "")

	if r := <-merge; r.err == nil || !strings.Contains(r.out, "it changed while it waited") {
		t.Errorf("merge: %v\n%s", r.err, r.out)
	}

	merge = c.start("cd a && gh pr merge 1 --squash")

	savid.answer("allow", "")

	if r := <-merge; r.err != nil {
		t.Errorf("merge: %v\n%s", r.err, r.out)
	}

	if n := len(slices.DeleteFunc(l.github.Writes(), func(s string) bool { return s != "mergePullRequest" })); n != 1 {
		t.Errorf("GitHub got %d merges, want 1", n)
	}
}

// Neither the real token nor any other credential of GitHub's reaches a client,
// and none of git-broker's reaches GitHub.
func TestNoCredentialGetsThrough(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 50 * time.Millisecond})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants())).withGH()
	c.clone()
	c.ok("cd a && git push -q origin HEAD:agent/one && gh pr create --title t --body b --head agent/one")

	out := c.ok("cd a && gh api -i repos/savid/a && gh api -i repos/savid/a/pulls/1 && gh repo view --json name,parent && gh api -i repos/savid/a/releases/9")
	for _, secret := range []string{realToken, fakegithub.TempCloneToken} {
		if strings.Contains(out, secret) {
			t.Errorf("%s reached the client:\n%s", secret, out)
		}
	}

	// Addresses in answers lead back here.
	if !strings.Contains(out, "https://example.com/uploads/repos/savid/a/releases/9/assets") || !strings.Contains(out, "https://example.com/repos/savid/a/releases/9") {
		t.Errorf("addresses: %s", out)
	}

	token := strings.TrimSpace(c.ok("git-broker token"))

	for _, r := range l.github.Requests() {
		for name, values := range r.Header {
			if strings.Contains(strings.Join(values, " "), token) || name == "Cookie" || strings.HasPrefix(name, "X-Forwarded") {
				t.Errorf("GitHub got %s: %v", name, values)
			}
		}

		if !r.Authorized {
			t.Errorf("%s %s went out without the real token", r.Method, r.Path)
		}
	}
}

// Requests that try to change what git-broker checked, or to use it for
// something else.
func TestRawRequests(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 50 * time.Millisecond})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	login := strings.TrimSpace(c.ok("cat login"))
	token := strings.TrimSpace(c.ok("git-broker token"))

	do := func(method, target, secret string, header http.Header, body string) (int, string) {
		return l.raw(l.gateway, agentIP, method, target, secret, header, body)
	}

	for name, tc := range map[string]struct {
		method, target, secret string
		header                 http.Header
		code                   int
	}{
		"no login":                     {"GET", "/repos/savid/a", "", nil, 401},
		"a made-up token":              {"GET", "/repos/savid/a", "gbt_x", nil, 401},
		"a login is not a token":       {"GET", "/repos/savid/a", login, nil, 401},
		"a token is not a login":       {"POST", "/broker/v1/token", token, nil, 401},
		"another host through proxy":   {"GET", "http://example.org/", token, nil, 403},
		"GitHub's API through proxy":   {"GET", "http://api.github.com/repos/savid/b", token, nil, 403},
		"a tunnel":                     {"CONNECT", "github.com:443", token, nil, 403},
		"a method in a header":         {"GET", "/repos/savid/a", token, http.Header{"X-Http-Method-Override": {"DELETE"}}, 200},
		"a pretended address":          {"GET", "/repos/savid/b", token, http.Header{"X-Forwarded-For": {toolIP}}, 403},
		"management under the gateway": {"GET", "/api/v1/accounts", token, nil, 403},
	} {
		if code, out := do(tc.method, tc.target, tc.secret, tc.header, ""); code != tc.code {
			t.Errorf("%s = %d %s, want %d", name, code, out, tc.code)
		}
	}

	// Neither an ID nor a guessed name tells anything about a private repo.
	l.github.AddPull("savid/b", "SECRETTITLE", "main", "")

	for _, query := range []string{
		`{node(id:"PR_savid/b_1"){id}}`,
		`mutation($i:MergePullRequestInput!){mergePullRequest(input:$i){clientMutationId}}`,
	} {
		_, out := do("POST", "/graphql", token, nil, `{"query":"`+strings.ReplaceAll(query, `"`, `\"`)+`","variables":{"i":{"pullRequestId":"PR_savid/b_1"}}}`)
		if !strings.Contains(out, "an ID in the request does not belong to a repo this account may read") || strings.Contains(out, "savid/b") || strings.Contains(out, "SECRETTITLE") {
			t.Errorf("%s = %s", query, out)
		}
	}

	_, private := do("GET", "/repos/savid/b", token, nil, "")
	if _, none := do("GET", "/repos/savid/c", token, nil, ""); strings.ReplaceAll(none, "savid/c", "savid/b") != private {
		t.Errorf("a repo that does not exist = %s, a private one = %s", none, private)
	}

	for _, r := range l.github.Requests() {
		if r.Header.Get("X-Http-Method-Override") != "" {
			t.Errorf("GitHub got %v", r.Header)
		}
	}
}

// Read as a form, a body can hold a second query that nobody checked. GitHub
// is told that it is the JSON it was read as, whatever the client says.
func TestBodiesAreSentAsJSON(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 50 * time.Millisecond})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	token := strings.TrimSpace(c.ok("git-broker token"))

	const form = "application/x-www-form-urlencoded"

	l.github.AddPull("savid/a", "t", "main", "")

	calls := map[string]string{
		"/graphql":              `{"query":"mutation($i:AddCommentInput!){addComment(input:$i){clientMutationId}}","variables":{"i":{"subjectId":"PR_savid/a_1","body":"&query=mutation{deleteRef}&"}}}`,
		"/repos/savid/a/issues": `{"title":"&title=x&"}`,
	}

	for target, body := range calls {
		for _, header := range []http.Header{
			{"Content-Type": {form}},
			{"Content-Type": {"application/json", form}},
			{"Content-Type": {form, "application/json"}},
			{"Content-Type": {"", form}},
			{"Content-Type": {form + "/"}},
			{"Content-Type": {"application/json; charset=utf-7"}},
			{"Content-Encoding": {"gzip"}},
			{"Content-Encoding": {"", "gzip"}},
		} {
			if _, out := l.raw(l.gateway, agentIP, http.MethodPost, target, token, header, body); !strings.Contains(out, "git-broker: ") {
				t.Errorf("%s with %v = %s", target, header, out)
			}
		}
	}

	if n := len(l.github.Requests()); n != 0 {
		t.Fatalf("%d of them reached GitHub", n)
	}

	// gh sends each of these.
	for _, types := range [][]string{{}, {"application/json"}, {"application/json; charset=utf-8"}} {
		for target, body := range calls {
			if code, out := l.raw(l.gateway, agentIP, http.MethodPost, target, token, http.Header{"Content-Type": types}, body); code/100 != 2 || strings.Contains(out, "git-broker: ") {
				t.Errorf("%s as %q = %d %s", target, types, code, out)
			}
		}
	}

	if sent := l.sentTypes("title=x", "deleteRef"); len(sent) != 6 || len(slices.Compact(sent)) != 1 || sent[0] != `["application/json; charset=utf-8"] []` {
		t.Errorf("GitHub got them as %q", sent)
	}
}

// sentTypes returns what GitHub was told about each body that holds one of
// these texts. The rest are git-broker's own questions about IDs.
func (l *lab) sentTypes(texts ...string) []string {
	var out []string

	for _, r := range l.github.Requests() {
		if slices.ContainsFunc(texts, func(s string) bool { return strings.Contains(r.Body, s) }) {
			out = append(out, fmt.Sprintf("%q %q", r.Header["Content-Type"], r.Header["Content-Encoding"]))
		}
	}

	return out
}
