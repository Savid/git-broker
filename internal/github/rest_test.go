package github_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func rest(t *testing.T, method, target, body string) *http.Request {
	t.Helper()

	r := httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json; charset=utf-8")
	}

	return r
}

func TestREST(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)
	sha := strings.Repeat("a", 40)

	for _, tc := range []struct {
		method, target, body string
		want                 []string // nil: refused
	}{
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
		// These do not say what they would change, or can change before a yes.
		{"PUT", "/repos/savid/a/pulls/1/merge", `{"sha":"` + sha + `"}`, nil},
		{"PUT", "/repos/savid/a/pulls/1/update-branch", ``, nil},
		{"POST", "/repos/savid/a/pulls/1/reviews/5/events", `{"event":"APPROVE"}`, nil},
		{"POST", "/repos/savid/a/pulls/1/reviews", `{"event":"APPROVE"}`, nil},
		{"POST", "/repos/savid/a/merges", `{"base":"main","head":"agent/x"}`, nil},
		{"POST", "/repos/savid/a/releases", `{"tag_name":"v1"}`, nil},
		{"POST", "/repos/savid/a/releases", `{"tag_name":"v1","target_commitish":"agent/x"}`, nil},
		{"PATCH", "/repos/savid/a/releases/1", `{"target_commitish":"agent/x"}`, nil},
		{"POST", "/repos/savid/a/actions/workflows/x.yml/dispatches", `{"ref":"nowhere"}`, nil},
		{"DELETE", "/repos/savid/a/contents/f?branch=main", `{}`, nil},
		{"POST", "/uploads/repos/savid/a/releases/1/assets?name=x&draft=1", ``, nil},
		{"PUT", "/repos/savid/a/contents/f", `{"branch":"agent/x"}`, []string{"push a *", "read a"}},
		{"POST", "/repos/savid/a/git/refs", `{"ref":"refs/heads/agent/x"}`, []string{"push a *", "read a"}},
		{"PATCH", "/repos/savid/a/git/refs/heads/main", `{"force":true}`, []string{"push a main", "read a"}},
		{"DELETE", "/repos/savid/a/git/refs/heads/agent%2Fx", ``, []string{"push a agent/x", "read a"}},
		{"DELETE", "/repos/savid/a/git/refs/tags/v1", ``, []string{"push a *", "read a"}},
		{"POST", "/repos/savid/a/merges", `{"base":"main","head":"` + sha + `"}`, []string{"push a *", "read a"}},
		{"POST", "/repos/savid/a/releases", `{"tag_name":"v1","target_commitish":"` + sha + `"}`, []string{"read a", "release a"}},
		{"POST", "/uploads/repos/savid/a/releases/1/assets?name=x", ``, []string{"read a", "release a"}},
		{"POST", "/repos/savid/a/actions/workflows/x.yml/dispatches", `{"ref":"main"}`, []string{"ci a", "read a"}},

		// Never, for anyone.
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
	} {
		call, err := c.ReadREST(rest(t, tc.method, tc.target, tc.body), everything)
		if (err != nil) != (tc.want == nil) {
			t.Errorf("%s %s %s: %v", tc.method, tc.target, tc.body, err)
		} else if err == nil && !slices.Equal(wants(call), tc.want) {
			t.Errorf("%s %s %s needs %v, want %v", tc.method, tc.target, tc.body, wants(call), tc.want)
		}
	}
}

// Repeated keys reach GitHub once, as git-broker read them.
func TestRESTForwardsWhatItChecked(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)

	call, err := c.ReadREST(rest(t, "POST", "/repos/savid/a/pulls", `{"head":"other:x","head":"mine","n":12345678901234567890}`), everything)
	if err != nil {
		t.Fatal(err)
	}

	if want := `{"head":"mine","n":12345678901234567890}`; string(call.Body) != want {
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
		"application/json, application/vnd.github.HTML": false, "text/html": false,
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
		"two branches":          {"POST", receive, line(none+" "+one+" refs/heads/x\x00x") + line(one+" "+none+" refs/heads/main") + "0000", []string{"push a main", "push a x", "read a"}},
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
		"push certificate":      {"POST", receive, line("push-cert\x00x") + "0000", nil},
		"broken off":            {"POST", receive, line(none + " " + one + " refs/heads/x"), nil},
		"bad length":            {"POST", receive, "zzzz", nil},
	} {
		call, err := c.ReadGit(httptest.NewRequestWithContext(t.Context(), tc.method, tc.target, strings.NewReader(tc.body)))
		if (err != nil) != (tc.want == nil) {
			t.Errorf("%s: %v", name, err)
		} else if err == nil && !slices.Equal(wants(call), tc.want) {
			t.Errorf("%s needs %v, want %v", name, wants(call), tc.want)
		}
	}

	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, receive, strings.NewReader("0000"))
	r.Header.Set("Content-Encoding", "gzip")

	if _, err := c.ReadGit(r); err == nil {
		t.Error("a compressed push was read")
	}
}

func line(s string) string {
	const hex = "0123456789abcdef"

	n := len(s) + 4

	return string([]byte{hex[n>>12&15], hex[n>>8&15], hex[n>>4&15], hex[n&15]}) + s
}
