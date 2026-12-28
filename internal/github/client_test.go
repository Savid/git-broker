package github_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/savid/git-broker/internal/github"
	"github.com/savid/git-broker/pkg/policy"
)

func tokens(t *testing.T, files map[string]string) *github.Client {
	t.Helper()

	dir := t.TempDir()
	for name, token := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(token), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return github.New(github.Config{Server: "github.com", Tokens: dir})
}

func TestTokens(t *testing.T) {
	t.Parallel()

	c := tokens(t, map[string]string{"savid": "one", "other": "two", "default": "rest"})
	need := func(repos ...string) []policy.Need {
		var out []policy.Need
		for _, r := range repos {
			out = append(out, policy.Need{Action: policy.Read, Repo: r})
		}

		return out
	}

	for want, needs := range map[string][]policy.Need{
		"one":  need("github.com/savid/a", "github.com/savid/b"),
		"two":  need("github.com/other/a"),
		"rest": need("github.com/unlisted/a"),
		"":     need("github.com/savid/a", "github.com/other/a"), // it would run with one of them
	} {
		if got, err := c.Token(needs); got != want || (err == nil) != (want != "") {
			t.Errorf("Token(%v) = %q, %v, want %q", needs, got, err, want)
		}
	}

	// Another server can have an owner of the same name.
	for _, repo := range []string{"git.example.com/savid/a", "github.com.example/savid/a", "savid/a"} {
		if got, err := c.Token(need("github.com/savid/a", repo)); err == nil {
			t.Errorf("Token for %s = %q", repo, got)
		}
	}

	if got, err := c.Token(need("")); got != "rest" || err != nil {
		t.Errorf("without an owner = %q, %v, want the default", got, err)
	}

	if err := os.Chmod(filepath.Join(c.Tokens, "savid"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := c.Token(need("github.com/savid/a")); err == nil {
		t.Error("used a token that every user of the host can read")
	}
}

func TestServerIsLowerCase(t *testing.T) {
	t.Parallel()

	c := github.New(github.Config{Server: "Git.Example.com"})
	if err := c.CheckRepo("git.example.com/savid/a"); err != nil || c.Name() != "git.example.com" {
		t.Errorf("%s does not have its own repo: %v", c.Name(), err)
	}

	if public, err := c.Public(t.Context(), "git.example.com/savid/a", ""); public || err == nil {
		t.Errorf("without an API, public = %v, %v", public, err)
	}
}

// Neither a failure nor a redirect says that a repo is public, and the token
// does not follow a redirect.
func TestVisibilityFailsClosed(t *testing.T) {
	t.Parallel()

	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a redirect was followed, with %q", r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"visibility":"public"}`))
	}))
	t.Cleanup(elsewhere.Close)

	for _, status := range []int{http.StatusMovedPermanently, http.StatusInternalServerError, http.StatusForbidden, http.StatusNotFound} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", elsewhere.URL)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"visibility":"public"}`))
		}))

		c := tokens(t, map[string]string{"default": "real"})
		c.API, _ = url.Parse(srv.URL)

		if public, err := c.Public(t.Context(), "github.com/savid/a", "real"); public && err == nil {
			t.Errorf("%d counts as public", status)
		}

		srv.Close()
	}
}

func TestOneMutationAtATime(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)

	for _, query := range []string{
		`mutation{a:addComment(input:{subjectId:"I_savid/a_1",body:"x"}){clientMutationId} b:addComment(input:{subjectId:"I_savid/a_1",body:"y"}){clientMutationId}}`,
		`mutation{addComment(input:{subjectId:"I_savid/a_1",body:"x"}){clientMutationId} ...m} fragment m on Mutation{closeIssue(input:{issueId:"I_savid/a_1"}){clientMutationId}}`,
	} {
		if call, err := c.ReadGraphQL(t.Context(), body(t, query, nil), everything); err == nil {
			t.Errorf("%s was read as %v", query, wants(call))
		}
	}
}

// Looking IDs up costs one call however many there are, and there is an end
// to how many.
func TestLookupsAreFew(t *testing.T) {
	t.Parallel()

	c, fake := newClient(t)

	var query strings.Builder
	for i := range 90 {
		query.WriteString(` n` + strings.Repeat("x", i) + `:nodes(ids:["R_savid/a","R_savid/b"]){id}`)
	}

	before := len(fake.Requests())

	if _, err := c.ReadGraphQL(t.Context(), body(t, "{"+query.String()+"}", nil), everything); err != nil {
		t.Fatal(err)
	}

	if n := len(fake.Requests()) - before; n != 1 {
		t.Errorf("made %d calls to GitHub", n)
	}

	many := make([]string, 101)
	for i := range many {
		many[i] = "R_" + strings.Repeat("x", i)
	}

	if _, err := c.ReadGraphQL(t.Context(), body(t, `query($i:[ID!]!){nodes(ids:$i){id}}`, map[string]any{"i": many}), everything); err == nil || len(fake.Requests())-before != 1 {
		t.Errorf("101 IDs: %v, after %d calls", err, len(fake.Requests())-before)
	}
}

// A bad query is refused quickly. Working out what was meant took a minute.
func TestBadQueriesAreCheap(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)

	for name, query := range map[string]string{
		"a long type":     `{repository(owner:"savid",name:"a"){...f}} fragment f on ` + strings.Repeat("Repository", 6000) + `{id}`,
		"a long field":    `{repository(owner:"savid",name:"a"){` + strings.Repeat("name", 15000) + `}}`,
		"many fields":     `{repository(owner:"savid",name:"a"){` + strings.Repeat("nam ", 15000) + `}}`,
		"a long argument": `{repository(` + strings.Repeat("name", 15000) + `:"a"){id}}`,
	} {
		start := time.Now()

		if _, err := c.ReadGraphQL(t.Context(), body(t, query, nil), everything); err == nil {
			t.Errorf("%s was read", name)
		}

		if took := time.Since(start); took > 2*time.Second {
			t.Errorf("%s took %s", name, took)
		}
	}
}

// GitHub must not answer for the repo that now has another name.
func TestRenamesAreNotFollowed(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)

	for _, query := range []string{
		`{repository(owner:"savid",name:"a"){id}}`,
		`{repository(owner:"savid",name:"a",followRenames:true){id}}`,
	} {
		call, err := c.ReadGraphQL(t.Context(), body(t, query, nil), everything)
		if err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(string(call.Body), "followRenames: false") || strings.Contains(string(call.Body), "true") {
			t.Errorf("forwards %s", call.Body)
		}
	}
}
