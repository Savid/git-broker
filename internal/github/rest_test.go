package github_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/savid/git-broker/internal/github"
)

func rest(t *testing.T, method, target, body string) *http.Request {
	t.Helper()

	r := httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json; charset=utf-8")
	}

	return r
}

type restCase struct {
	method, target, body string
	want                 []string // nil: refused
}

func testREST(t *testing.T, c *github.Client, cases []restCase) {
	t.Helper()

	for _, tc := range cases {
		call, err := c.ReadREST(rest(t, tc.method, tc.target, tc.body), everything)
		if (err != nil) != (tc.want == nil) {
			t.Errorf("%s %s %.200s: %v", tc.method, tc.target, tc.body, err)
		} else if err == nil && !slices.Equal(wants(call), tc.want) {
			t.Errorf("%s %s %.200s needs %v, want %v", tc.method, tc.target, tc.body, wants(call), tc.want)
		}
	}
}

func TestRESTReads(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)
	testREST(t, c, []restCase{
		{"GET", "/repos/savid/a", "", []string{"read a"}},
		{"GET", "/repos/Savid/A/pulls/1", "", []string{"read a"}},
		{"GET", "/repos/savid/a/branches/x%2Fy", "", []string{"read a"}},
		{"GET", "/repos/savid/a/contents/dir/file?ref=main", "", []string{"read a"}},
		{"GET", "/repos/savid/a/actions/runs/1/logs", "", []string{"read a"}},
		{"GET", "/user", "", []string{"read"}},

		// Out of the repo, or into a different one than it seems.
		{"GET", "/repos/savid/a/..%2fb", "", nil},
		{"GET", "/repos/savid/a%2F..%2Fb/pulls", "", nil},
		{"GET", "/repos/savid%2Fb/a/pulls", "", nil},
		{"GET", "/repos/savid/a/%2e%2e/b", "", nil},
		{"GET", "/repos/savid/a/contents/%252e%252e/b", "", nil},
		{"GET", "/repos/savid/a//pulls", "", nil},
		{"GET", "/repos/savid/a/contents/x%0ay", "", nil},
		{"GET", "/repositories/1", "", nil},
		{"GET", "/user/repos", "", nil},
		{"GET", "/users/savid/repos", "", nil},
		{"GET", "/search/code?q=x", "", nil},
		{"GET", "/graphql?query=%7Bviewer%7Blogin%7D%7D", "", nil},
		{"GET", "/repos/savid/a/forks", "", nil},
		{"GET", "/repos/savid/a/compare/main...other:main", "", nil},
		{"GET", "/repos/savid/a/issues/1/timeline", "", nil},
		{"GET", "/repos/savid/a/issues/1/sub_issues", "", nil},
		{"GET", "/repos/savid/a/commits/main/pulls", "", nil},
		{"GET", "/repos/savid/a/keys", "", nil},
		{"GET", "/repos/savid/a/hooks", "", nil},
		{"GET", "/repos/savid/a/actions/secrets", "", nil},
		{"GET", "/repos/savid/a/pulls", `{"x":1}`, nil},
		// GitHub would answer in JavaScript, with what cleaning takes out.
		{"GET", "/repos/savid/a?callback=x", "", nil},
		{"GET", "/repos/savid/a?Callback[]=x", "", nil},
		{"GET", "/repos/savid/a?x;callback=x", "", nil},
		{"GET", "/repos/savid/" + strings.Repeat("a", 101), "", nil},
	})
}

func TestRESTWrites(t *testing.T) {
	t.Parallel()

	c, fake := newClient(t)
	sha, main := strings.Repeat("a", 40), fake.Head("savid/a", "main")

	if _, err := fake.Git("savid/a", "tag", "taken", "main"); err != nil {
		t.Fatal(err)
	}

	testREST(t, c, []restCase{
		{"POST", "/repos/savid/a/issues/1/comments", `{"body":"hi"}`, []string{"pr a", "read a"}},
		{"POST", "/repos/savid/a/issues/1/comments", `{"body":"@dependabot merge"}`, []string{"merge a *", "pr a", "read a"}},
		{"POST", "/repos/savid/a/issues/1/labels", `["bug"]`, []string{"pr a", "read a"}},
		{"POST", "/repos/savid/a/issues/1/assignees", `{"assignees":["copilot-swe-agent[bot]"]}`, []string{"merge a *", "pr a", "read a"}},
		{"POST", "/repos/savid/a/issues", `{"title":"t","agent_assignment":{}}`, []string{"merge a *", "pr a", "read a"}},
		{"POST", "/repos/savid/a/pulls", `{"head":"agent/x","base":"main"}`, []string{"pr a", "read a"}},
		{"POST", "/repos/savid/a/pulls", `{"head":"savid:agent/x","base":"main"}`, []string{"pr a", "read a"}},
		{"POST", "/repos/savid/a/pulls", `{"head":"other:x","base":"main"}`, nil},
		{"POST", "/repos/savid/a/pulls", `{"head":"x","head_repo":"b","base":"main"}`, nil},
		{"POST", "/repos/savid/a/pulls/1/reviews", `{"event":"APPROVE","commit_id":"` + sha + `"}`, []string{"read a", "review a"}},
		{"PATCH", "/repos/savid/a/pulls/1", `{"title":"t"}`, []string{"pr a", "read a"}},
		{"PATCH", "/repos/savid/a/pulls/1", `{"base":"release"}`, []string{"merge a release", "pr a", "read a"}},
		{"PATCH", "/repos/savid/a/pulls/1", `{"body":"closes savid/b#1"}`, []string{"pr a", "pr b", "read a", "read b"}},
		{"PATCH", "/repos/savid/a/issues/1", `{"body":"_closes            savid/b#1_"}`, []string{"pr a", "pr b", "read a", "read b"}},
		{"PATCH", "/repos/savid/a/pulls/1", `{"body":"discloses savid/b#1"}`, []string{"pr a", "read a"}},
		{"PATCH", "/repos/savid/a/pulls/1", `{"body":"` + closing(19) + `"}`, nil},
		// Numbers that are not of this repo.
		{"POST", "/repos/savid/a/issues", `{"title":"t","parent_issue_id":1}`, nil},
		{"PATCH", "/repos/savid/a/issues/1", `{"state":"closed","duplicate_issue_id":1}`, nil},
		{"POST", "/repos/savid/a/pulls", `{"head":"agent/x","base":"main","issue":7}`, nil},
		{"POST", "/repos/savid/a/issues/1/assignees", `{"agent_assignment":{"target_repo":"savid/b"}}`, nil},
		{"POST", "/repos/savid/a/issues", `{"title":"t","body":"` + strings.Repeat("x", 1<<20) + `"}`, nil},
		// These do not say what they would change, or can change before a yes.
		{"PUT", "/repos/savid/a/pulls/1/merge", `{"sha":"` + sha + `"}`, nil},
		{"PUT", "/repos/savid/a/pulls/1/update-branch", ``, nil},
		{"POST", "/repos/savid/a/pulls/1/reviews/5/events", `{"event":"APPROVE"}`, nil},
		{"POST", "/repos/savid/a/pulls/1/reviews", `{"event":"APPROVE"}`, nil},
		{"POST", "/repos/savid/a/merges", `{"base":"main","head":"agent/x"}`, nil},
		{"POST", "/repos/savid/a/releases", `{"tag_name":"v1"}`, nil},
		{"POST", "/repos/savid/a/releases", `{"tag_name":"v1","target_commitish":"agent/x"}`, nil},
		{"PATCH", "/repos/savid/a/releases/1", `{"target_commitish":"agent/x"}`, nil},
		{"POST", "/repos/savid/a/releases", `{"tag_name":"taken","target_commitish":"` + sha + `"}`, nil},
		{"POST", "/repos/savid/a/releases", `{"tag_name":"taken","target_commitish":"` + main + `"}`, []string{"read a", "release a"}},
		{"POST", "/repos/savid/a/actions/workflows/x.yml/dispatches", `{"ref":"nowhere"}`, nil},
		{"DELETE", "/repos/savid/a/contents/f?branch=main", `{}`, nil},
		{"POST", "/uploads/repos/savid/a/releases/1/assets?name=x&draft=1", ``, nil},
		{"PUT", "/repos/savid/a/contents/f", `{"branch":"agent/x"}`, []string{"push a *", "read a"}},
		{"POST", "/repos/savid/a/git/refs", `{"ref":"refs/heads/agent/x"}`, []string{"push a *", "read a"}},
		{"PATCH", "/repos/savid/a/git/refs/heads/main", `{"force":true}`, []string{"push a main", "read a"}},
		{"DELETE", "/repos/savid/a/git/refs/heads/agent%2Fx", ``, []string{"push a agent/x", "read a"}},
		{"PUT", "/repos/savid/a/contents/f", `{"content":"` + strings.Repeat("x", 1<<20) + `"}`, []string{"push a *", "read a"}},
		{"DELETE", "/repos/savid/a/git/refs/tags/v1", ``, []string{"push a *", "read a", "release a"}},
		{"POST", "/repos/savid/a/git/refs", `{"ref":"refs/tags/v1"}`, []string{"push a *", "read a", "release a"}},
		{"POST", "/repos/savid/a/git/tags", `{"tag":"v1"}`, []string{"push a *", "read a", "release a"}},
		{"POST", "/repos/savid/a/merges", `{"base":"main","head":"` + sha + `"}`, []string{"push a *", "read a"}},
		{"POST", "/repos/savid/a/releases", `{"tag_name":"v1","target_commitish":"` + sha + `"}`, []string{"read a", "release a"}},
		{"POST", "/uploads/repos/savid/a/releases/1/assets?name=x", ``, []string{"read a", "release a"}},
		{"POST", "/repos/savid/a/actions/workflows/x.yml/dispatches", `{"ref":"main"}`, []string{"ci a", "read a"}},
		{"POST", "/repos/savid/a/actions/runs/1/rerun-failed-jobs", ``, []string{"ci a", "read a"}},
	})
}

func TestRESTNever(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)
	testREST(t, c, []restCase{
		{"POST", "/repos/savid/a/actions/runs/1/pending_deployments", `{"state":"approved"}`, nil},
		{"POST", "/repos/savid/a/actions/runs/1/approve", ``, nil},
		{"DELETE", "/repos/savid/a", ``, nil},
		{"PATCH", "/repos/savid/a", `{"private":false}`, nil},
		{"POST", "/repos/savid/a/keys", `{"key":"x"}`, nil},
		{"POST", "/repos/savid/a/hooks", `{}`, nil},
		{"POST", "/repos/savid/a/forks", ``, nil},
		{"POST", "/repos/savid/a/transfer", `{}`, nil},
		{"PUT", "/repos/savid/a/collaborators/x", ``, nil},
		{"PUT", "/repos/savid/a/actions/secrets/x", `{}`, nil},
		{"POST", "/repos/savid/a/actions/runners/registration-token", ``, nil},
		{"POST", "/repos/savid/a/pulls/1/codespaces", ``, nil},
		{"POST", "/repos/savid/a/issues/1/sub_issues", `{"sub_issue_id":1}`, nil},
		{"POST", "/user/keys", `{"key":"x"}`, nil},
		{"POST", "/user/repos", `{"name":"x"}`, nil},
		{"POST", "/uploads/repos/savid/a/issues", ``, nil},
		{"POST", "/repos/savid/a/issues?_method=DELETE", `{}`, nil},
		{"POST", "/repos/savid/a/issues", `{} {}`, nil},
	})
}

// closing is text that closes issues in n other repos.
func closing(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "fixes savid/r%d#1 ", i)
	}

	return b.String()
}

// What has to be looked up first is not, in a repo the client cannot read.
func TestLookingUpNeedsReading(t *testing.T) {
	t.Parallel()

	c, fake := newClient(t)
	nothing := func(context.Context, string) (bool, error) { return false, nil }

	for target, body := range map[string]string{
		"/repos/savid/a/actions/workflows/x.yml/dispatches": `{"ref":"main"}`,
		"/repos/savid/a/releases":                           `{"tag_name":"v1","target_commitish":"` + strings.Repeat("a", 40) + `"}`,
	} {
		if _, err := c.ReadREST(rest(t, "POST", target, body), nothing); err == nil || !strings.Contains(err.Error(), "needs read access") {
			t.Errorf("%s: %v", target, err)
		}
	}

	if n := len(fake.Requests()); n != 0 {
		t.Errorf("made %d calls to GitHub", n)
	}
}

// Repeated keys reach GitHub once, as git-broker read them.
func TestRESTForwardsWhatItChecked(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)

	call, err := c.ReadREST(rest(t, "POST", "/repos/savid/a/pulls", `{"head":"other:x","head":"mine","milestone":12345678901234567890}`), everything)
	if err != nil {
		t.Fatal(err)
	}

	if want := `{"head":"mine","milestone":12345678901234567890}`; string(call.Body) != want {
		t.Errorf("forwards %s, want %s", call.Body, want)
	}

	r := rest(t, "POST", "/repos/savid/a/issues", "")
	r.Body = io.NopCloser(strings.NewReader("_method=DELETE"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	if _, err = c.ReadREST(r, everything); err == nil {
		t.Error("a form was accepted")
	}
}

// Rendered HTML shows whether what a text links to exists.
func TestMediaTypes(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)

	for accept, ok := range map[string]bool{
		"": true, "*/*": true, "application/vnd.github+json": true, "application/vnd.github.v3.diff; charset=utf-8": true,
		"application/vnd.github.merge-info-preview+json, application/vnd.github.nebula-preview": true, "application/octet-stream": true,
		"application/vnd.github.html+json": false, "application/vnd.github.v3.full+json": false,
		"application/json, application/vnd.github.HTML": false, "text/html": false, "application/vnd.github.v3.text+json": false,
	} {
		r := rest(t, "GET", "/repos/savid/a/issues/1", "")
		r.Header.Set("Accept", accept)

		if _, err := c.ReadREST(r, everything); (err == nil) != ok {
			t.Errorf("Accept: %s: %v", accept, err)
		}
	}
}

func TestGit(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)

	const (
		none = "0000000000000000000000000000000000000000"
		one  = "1111111111111111111111111111111111111111"

		create = none + " " + one + " refs/heads/agent"
	)

	receive := "/savid/a.git/git-receive-pack"

	for name, tc := range map[string]struct {
		method, target, body string
		want                 []string
	}{
		"fetch":                 {"GET", "/savid/a/info/refs?service=git-upload-pack", "", []string{"read a"}},
		"fetch, .git":           {"GET", "/Savid/a.git/info/refs?service=git-upload-pack", "", []string{"read a"}},
		"fetch data":            {"POST", "/savid/a/git-upload-pack", "0000", []string{"read a"}},
		"two services":          {"GET", "/savid/a/info/refs?service=git-upload-pack&service=git-receive-pack", "", []string{"read a"}},
		"push, first request":   {"GET", "/savid/a/info/refs?service=git-receive-pack", "", []string{"push a", "read a"}},
		"push, login test":      {"POST", receive, "0000", []string{"push a", "read a"}},
		"push":                  {"POST", receive, line(none+" "+one+" refs/heads/agent/x\x00 report-status side-band-64k") + "0000PACK", []string{"push a agent/x", "read a"}},
		"push, newline":         {"POST", receive, line(none+" "+one+" refs/heads/main\n") + "0000PACK", []string{"push a main", "read a"}},
		"two branches":          {"POST", receive, line(none+" "+one+" refs/heads/x\x00quiet") + line(one+" "+none+" refs/heads/main") + "0000", []string{"push a main", "push a x", "read a"}},
		"tag":                   {"POST", receive, line(none+" "+one+" refs/tags/v1") + "0000", []string{"read a", "release a"}},
		"shallow":               {"POST", receive, line("shallow "+one) + line(none+" "+one+" refs/heads/x") + "0000", []string{"push a x", "read a"}},
		"dumb protocol":         {"GET", "/savid/a/info/refs", "", nil},
		"objects":               {"GET", "/savid/a/objects/info/packs", "", nil},
		"wrong method":          {"POST", "/savid/a/info/refs?service=git-upload-pack", "", nil},
		"another path":          {"GET", "/savid/a/raw/main/README.md", "", nil},
		"dots":                  {"GET", "/savid/../info/refs?service=git-upload-pack", "", nil},
		"escaped slash":         {"GET", "/savid/a%2Fb/info/refs?service=git-upload-pack", "", nil},
		"pull request ref":      {"POST", receive, line(none+" "+one+" refs/pull/1/head") + "0000", nil},
		"odd branch":            {"POST", receive, line(none+" "+one+" refs/heads/a*") + "0000", nil},
		"hidden second command": {"POST", receive, line(none+" "+one+" refs/heads/agent/x "+none+" "+one+" refs/heads/main") + "0000", nil},
		"push options":          {"POST", receive, line(create+"/x\x00 report-status push-options") + "0000" + line("ci.skip") + "0000PACK", nil},
		"push options, none":    {"POST", receive, line(create+"/x\x00push-options") + "00000000PACK", nil},
		"push options, a value": {"POST", receive, line(create+"/x\x00push-options=1") + "0000" + line("ci.skip") + "0000PACK", nil},
		"push options, later":   {"POST", receive, line(create+"/x\x00report-status") + line(create+"/y\x00push-options") + "0000" + line("ci.skip") + "0000PACK", nil},
		"push options, hidden":  {"POST", receive, line(create+"/x\x00quiet\x00push-options") + "0000" + line("ci.skip") + "0000PACK", nil},
		"push options, unsaid":  {"POST", receive, line(create+"/x\x00report-status") + "0000" + line("ci.skip") + "0000PACK", nil},
		"every capability":      {"POST", receive, line(create+"/x\x00 report-status report-status-v2 side-band-64k quiet atomic object-format=sha1 agent=git/2.56.1-Linux session-id=a-b.1\n") + "0000PACK", []string{"push a agent/x", "read a"}},
		"other clients'":        {"POST", receive, line(create+"/x\x00report-status ofs-delta delete-refs") + "0000PACK", []string{"push a agent/x", "read a"}},
		"a word in a value":     {"POST", receive, line(create+"/x\x00agent=push-options") + "0000PACK", []string{"push a agent/x", "read a"}},
		"unknown capability":    {"POST", receive, line(create+"/x\x00report-status brand-new") + "0000PACK", nil},
		"capabilities, tab":     {"POST", receive, line(create+"/x\x00report-status\tquiet") + "0000PACK", nil},
		"newline in a branch":   {"POST", receive, line(create+"/x\n\x00report-status") + "0000PACK", nil},
		"shallow announces":     {"POST", receive, line("shallow "+one+"\x00report-status") + line(create+"/x") + "0000PACK", nil},
		"a second push":         {"POST", receive, line(create+"/x") + "0000" + line(create+"/y") + "0000PACK", nil},
		"a push after a test":   {"POST", receive, "0000" + line(create+"/y") + "0000PACK", nil},
		"commits for nothing":   {"POST", receive, "0000PACK", nil},
		"two flushes":           {"POST", receive, line(create+"/x") + "00000000PACK", nil},
		"cut before commits":    {"POST", receive, line(create+"/x") + "0000PA", nil},
		"delete":                {"POST", receive, line(one+" "+none+" refs/heads/x\x00report-status") + "0000", []string{"push a x", "read a"}},
		"push certificate":      {"POST", receive, line("push-cert\x00x") + "0000", nil},
		"broken off":            {"POST", receive, line(none + " " + one + " refs/heads/x"), nil},
		"bad length":            {"POST", receive, "zzzz", nil},
		"a long name":           {"POST", receive, line(none+" "+one+" refs/heads/"+strings.Repeat("x", 256)) + "0000", nil},
		"a long tag":            {"POST", receive, line(none+" "+one+" refs/tags/"+strings.Repeat("x", 256)) + "0000", nil},
		"too many":              {"POST", receive, strings.Repeat(line(none+" "+one+" refs/heads/x"), 101) + "0000", nil},
	} {
		call, err := c.ReadGit(httptest.NewRequestWithContext(t.Context(), tc.method, tc.target, strings.NewReader(tc.body)))
		if (err != nil) != (tc.want == nil) {
			t.Errorf("%s: %v", name, err)
		} else if err == nil && !slices.Equal(wants(call), tc.want) {
			t.Errorf("%s needs %v, want %v", name, wants(call), tc.want)
		}
	}

	// The second one counts too, because both are passed on.
	for _, encodings := range [][]string{{"gzip"}, {"", "gzip"}, {"identity", "gzip"}} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, receive, strings.NewReader("0000"))
		r.Header["Content-Encoding"] = encodings

		if _, err := c.ReadGit(r); err == nil {
			t.Errorf("a push in %q was read", encodings)
		}
	}
}

// GitHub must not be told that a body is in a form it was not read in.
func TestRESTBodyIsPlainJSON(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)

	for _, tc := range []struct {
		name   string
		values []string
		ok     bool
	}{
		{"Content-Type", nil, true},
		{"Content-Type", []string{"application/json; charset=utf-8"}, true},
		{"Content-Type", []string{"application/x-www-form-urlencoded"}, false},
		{"Content-Type", []string{"application/json", "application/x-www-form-urlencoded"}, false},
		{"Content-Type", []string{"", "application/x-www-form-urlencoded"}, false},
		{"Content-Type", []string{"application/json; charset=utf-16"}, false},
		{"Content-Type", []string{"application/json; boundary=x"}, false},
		{"Content-Type", []string{"application/json, application/x-www-form-urlencoded"}, false},
		{"Content-Type", []string{"application/x-www-form-urlencoded/"}, false},
		{"Content-Encoding", []string{"gzip"}, false},
		{"Content-Encoding", []string{"", "gzip"}, false},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/repos/savid/a/issues", strings.NewReader(`{"title":"x"}`))
		r.Header[tc.name] = tc.values

		if _, err := c.ReadREST(r, everything); (err == nil) != tc.ok {
			t.Errorf("%s %q: %v", tc.name, tc.values, err)
		}
	}
}

func line(s string) string {
	const hex = "0123456789abcdef"

	n := len(s) + 4

	return string([]byte{hex[n>>12&15], hex[n>>8&15], hex[n>>4&15], hex[n&15]}) + s
}
