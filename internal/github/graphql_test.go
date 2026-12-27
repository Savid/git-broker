package github_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/savid/git-broker/internal/github"
	"github.com/savid/git-broker/internal/testutil/fakegithub"
	"github.com/savid/git-broker/pkg/policy"
)

// newClient returns a client for a fake GitHub whose token reaches savid/a,
// savid/b and savid/fork.
func newClient(t *testing.T) (*github.Client, *fakegithub.Server) {
	t.Helper()

	dir := t.TempDir()

	fake, err := fakegithub.New(dir, map[string]string{"savid": "real"})
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"savid/a", "savid/b", "savid/fork"} {
		if err = fake.AddRepo(name, true); err != nil {
			t.Fatal(err)
		}
	}

	for _, p := range []struct{ repo, fork string }{{"savid/a", ""}, {"savid/b", ""}, {"savid/a", "savid/fork"}} {
		from := p.repo
		if p.fork != "" {
			from = p.fork
		}

		if _, err = fake.Commit(from, "agent/x", "work"); err != nil {
			t.Fatal(err)
		}

		fake.AddPull(p.repo, "Fix parser", "agent/x", p.fork)
	}

	tokens := filepath.Join(dir, "tokens")
	if err = os.Mkdir(tokens, 0o700); err != nil {
		t.Fatal(err)
	}

	if err = os.WriteFile(filepath.Join(tokens, "savid"), []byte("real"), 0o600); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	return github.New(github.Config{Server: "github.com", Web: u, API: u, Uploads: u, Tokens: tokens}), fake
}

// everything is a client that can read every repo.
func everything(context.Context, string) (bool, error) { return true, nil }

func body(t *testing.T, query string, vars map[string]any) []byte {
	t.Helper()

	b, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		t.Fatal(err)
	}

	return b
}

// wants lists what a call needs, as "action repo ref".
func wants(call *github.Call) []string {
	var out []string

	for _, n := range call.Needs {
		out = append(out, strings.TrimSpace(string(n.Action)+" "+strings.TrimPrefix(n.Repo, "github.com/savid/")+" "+n.Ref))
	}

	slices.Sort(out)

	return out
}

// Every way a query names a repo counts, however it is written.
func TestQueryNamesItsRepos(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)

	for name, tc := range map[string]struct {
		query string
		vars  map[string]any
		want  []string
	}{
		"inline":          {`{repository(owner:"savid",name:"a"){id}}`, nil, []string{"read a"}},
		"variables":       {`query($o:String!,$n:String!){repository(owner:$o,name:$n){id}}`, map[string]any{"o": "savid", "n": "b"}, []string{"read b"}},
		"another case":    {`{repository(owner:"Savid",name:"B"){id}}`, nil, []string{"read b"}},
		"default":         {`query($n:String!="b"){repository(owner:"savid",name:$n){id}}`, nil, []string{"read b"}},
		"default unused":  {`query($n:String!="a"){repository(owner:"savid",name:$n){id}}`, map[string]any{"n": "b"}, []string{"read b"}},
		"alias":           {`{x:repository(owner:"savid",name:"a"){id} y:repository(owner:"savid",name:"b"){id}}`, nil, []string{"read a", "read b"}},
		"root fragment":   {`{...f repository(owner:"savid",name:"a"){id}} fragment f on Query{y:repository(owner:"savid",name:"b"){id}}`, nil, []string{"read a", "read b"}},
		"inline fragment": {`{...on Query{repository(owner:"savid",name:"b"){id}}}`, nil, []string{"read b"}},
		"skipped":         {`{repository(owner:"savid",name:"b")@skip(if:true){id}}`, nil, []string{"read b"}},
		"node":            {`{node(id:"I_savid/b_1"){id}}`, nil, []string{"read b"}},
		"nodes":           {`{nodes(ids:["PR_savid/a_1","R_savid/b"]){id}}`, nil, []string{"read a", "read b"}},
		"viewer":          {`{viewer{login}}`, nil, []string{"read"}},
		"schema":          {`{__type(name:"Repository"){fields{name}}}`, nil, []string{"read"}},
	} {
		call, err := c.ReadGraphQL(t.Context(), body(t, tc.query, tc.vars), everything)
		if err != nil {
			t.Errorf("%s: %v", name, err)
		} else if got := wants(call); !slices.Equal(got, tc.want) {
			t.Errorf("%s needs %v, want %v", name, got, tc.want)
		}
	}
}

// A query that starts in a granted repo must not leave it, and must not fetch
// a credential.
func TestQueryStaysInItsRepo(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)

	inA := func(s string) string { return `{repository(owner:"savid",name:"a"){` + s + `}}` }
	pull := func(s string) string { return inA(`pullRequest(number:1){` + s + `}`) }

	for name, query := range map[string]string{ //nolint:gosec // field names, not credentials
		"owner's repos":              inA(`owner{...on User{repositories(first:9){nodes{name}}}}`),
		"owner's repo":               inA(`owner{repository(name:"b"){id}}`),
		"viewer's repos":             `{viewer{repositories(first:9){nodes{name}}}}`,
		"viewer's repo":              `{viewer{repository(name:"b"){id}}}`,
		"viewer's email settings":    `{viewer{email bio}}`,
		"author's pull requests":     pull(`author{...on User{pullRequests(first:9){nodes{title}}}}`),
		"forks":                      inA(`forks(first:9){nodes{name}}`),
		"parent's code":              inA(`parent{object(expression:"main"){id}}`),
		"template's issues":          inA(`templateRepository{issues(first:1){nodes{title}}}`),
		"fork's code by head":        pull(`headRepository{object(expression:"main"){id}}`),
		"fork's code by ref":         pull(`headRef{target{oid}}`),
		"back up from a commit":      pull(`commits(first:1){nodes{commit{repository{issues(first:1){nodes{title}}}}}}`),
		"back up from a comment":     inA(`issue(number:1){comments(first:1){nodes{repository{owner{...on User{repositories(first:1){nodes{id}}}}}}}}`),
		"base repo's refs":           pull(`baseRepository{refs(refPrefix:"refs/heads/",first:1){nodes{name}}}`),
		"compare with a fork":        inA(`ref(qualifiedName:"main"){compare(headRef:"fork:main"){aheadBy}}`),
		"linked issue's body":        inA(`issue(number:1){parent{body}}`),
		"linked issue's comments":    inA(`issue(number:1){parent{comments(first:1){nodes{body}}}}`),
		"issues it would close":      pull(`closingIssuesReferences(first:1){nodes{number}}`),
		"rendered text":              pull(`bodyHTML`),
		"text as rendered":           pull(`bodyText`),
		"rendered title":             inA(`issue(number:1){titleHTML}`),
		"closing issues' body":       pull(`closingIssuesReferences(first:1){nodes{body}}`),
		"title through a fragment":   inA(`issue(number:1){parent{...t}}`) + ` fragment t on Issue{title}`,
		"cross-references":           inA(`issue(number:1){timelineItems(first:9){nodes{...on CrossReferencedEvent{source{...on Issue{body}}}}}}`),
		"projects":                   inA(`projectsV2(first:1){nodes{title}}`),
		"deploy keys":                inA(`deployKeys(first:1){nodes{key}}`),
		"clone token":                inA(`tempCloneToken`),
		"clone token, renamed":       inA(`name:tempCloneToken`),
		"clone token in a fragment":  inA(`...f`) + ` fragment f on Repository{tempCloneToken}`,
		"clone token of a node":      `{node(id:"R_savid/a"){...on Repository{tempCloneToken}}}`,
		"clone token of a parent":    inA(`parent{tempCloneToken}`),
		"signed archive address":     inA(`object(expression:"main"){...on Commit{tarballUrl}}`),
		"search":                     `{search(query:"x",type:ISSUE,first:1){issueCount}}`,
		"by address":                 `{resource(url:"https://github.com/savid/b"){...on Repository{id}}}`,
		"another root":               `{relay{repository(owner:"savid",name:"b"){id}}}`,
		"user":                       `{user(login:"savid"){repositories(first:1){nodes{name}}}}`,
		"organization":               `{organization(login:"x"){login}}`,
		"a person's node":            `{node(id:"U_savid"){id}}`,
		"a project's node":           `{node(id:"P_1"){id}}`,
		"an unknown node":            `{node(id:"R_savid/nothing"){id}}`,
		"one unknown node among two": `{nodes(ids:["R_savid/a","R_savid/nothing"]){id}}`,
		"no such owner":              `{repository(owner:"savid/a",name:"b"){id}}`,
		"dots":                       `{repository(owner:"savid",name:".."){id}}`,
	} {
		if call, err := c.ReadGraphQL(t.Context(), body(t, query, nil), everything); err == nil {
			t.Errorf("%s was read as %v: %s", name, wants(call), call.Body)
		} else if _, ok := errors.AsType[github.RefusedError](err); !ok {
			t.Errorf("%s: %v is a failure, not a refusal", name, err)
		} else if strings.Contains(err.Error(), "schema") {
			t.Errorf("%s does not test anything: %v", name, err)
		}
	}
}

// Requests that two parsers could read differently are refused.
func TestUnclearRequests(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)
	fine := `{"query":"{repository(owner:\"savid\",name:\"a\"){id}}"}`

	for name, raw := range map[string]string{
		"batch":           `[` + fine + `]`,
		"two values":      fine + fine,
		"two operations":  `{"query":"query a{viewer{login}} query b{viewer{login}}","operationName":"a"}`,
		"no operation":    `{"query":"fragment f on Query{viewer{login}}"}`,
		"subscription":    `{"query":"subscription{x}"}`,
		"not in schema":   `{"query":"{repository(owner:\"savid\",name:\"a\"){nope}}"}`,
		"block string":    `{"query":"{repository(owner:\"\"\"savid\"\"\",name:\"a\"){id}}"}`,
		"unicode":         `{"query":"{repository(owner:\"savid\",name:\"a\"){id}} # \u2028"}`,
		"control":         `{"query":"{repository(owner:\"savid\",name:\"a\"){id}} # \u0000"}`,
		"wrong variables": `{"query":"query($n:String!){repository(owner:\"savid\",name:$n){id}}","variables":{"n":{"x":1}}}`,
		"unused variable": `{"query":"query($n:String!){viewer{login}}","variables":{"n":"a"}}`,
		"empty":           ``,
		"not JSON":        `query=x`,
	} {
		if call, err := c.ReadGraphQL(t.Context(), []byte(raw), everything); err == nil {
			t.Errorf("%s was read as %v", name, wants(call))
		}
	}
}

// GitHub gets what was checked, not what was sent: no comments, no repeated
// keys, no variables that were not declared.
func TestForwardsWhatItChecked(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)

	call, err := c.ReadGraphQL(t.Context(), []byte(`{"query":"{viewer{login}}","Query":"{repository(owner:\"savid\",name:\"a\"){id #\r name\n}}",
		"variables":{"extra":1},"extensions":{"x":1}}`), everything)
	if err != nil {
		t.Fatal(err)
	}

	if got := wants(call); !slices.Equal(got, []string{"read a"}) {
		t.Errorf("needs %v", got)
	}

	if s := string(call.Body); strings.Contains(s, "viewer") || strings.Contains(s, "#") || strings.Contains(s, "extra") || strings.Contains(s, "extensions") {
		t.Errorf("forwards %s", s)
	}
}

// gh asks for the titles of linked issues. It gets the rest.
func TestLinkedTitlesAreLeftOut(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)

	call, err := c.ReadGraphQL(t.Context(), body(t, `{repository(owner:"savid",name:"a"){issue(number:1){title parent{number title repository{nameWithOwner}}}}}`, nil), everything)
	if err != nil {
		t.Fatal(err)
	}

	if n := strings.Count(string(call.Body), "title"); n != 1 {
		t.Errorf("forwards %d titles, want the issue's own only: %s", n, call.Body)
	}
}

func TestMutations(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)

	for name, tc := range map[string]struct {
		query string
		input map[string]any
		want  []string // nil: refused
	}{
		"comment":                    {`addComment`, map[string]any{"subjectId": "I_savid/a_1", "body": "hi"}, []string{"pr a", "read a"}},
		"comment elsewhere":          {`addComment`, map[string]any{"subjectId": "I_savid/b_1", "body": "hi"}, []string{"pr b", "read b"}},
		"an ID from elsewhere":       {`updatePullRequest`, map[string]any{"pullRequestId": "PR_savid/a_1", "labelIds": []string{"I_savid/b_1"}}, []string{"pr a", "pr b", "read a", "read b"}},
		"an assignee":                {`addAssigneesToAssignable`, map[string]any{"assignableId": "I_savid/a_1", "assigneeIds": []string{"U_bob"}}, []string{"pr a", "read a"}},
		"only people":                {`addAssigneesToAssignable`, map[string]any{"assignableId": "U_bob", "assigneeIds": []string{"U_bob"}}, nil},
		"a project":                  {`updatePullRequest`, map[string]any{"pullRequestId": "PR_savid/a_1", "projectIds": []string{"P_1"}}, nil},
		"an unknown ID":              {`addComment`, map[string]any{"subjectId": "X", "body": "hi"}, nil},
		"pull request":               {`createPullRequest`, map[string]any{"repositoryId": "R_savid/a", "baseRefName": "main", "headRefName": "agent/x", "title": "t"}, []string{"pr a", "read a"}},
		"pull request from a fork":   {`createPullRequest`, map[string]any{"repositoryId": "R_savid/a", "baseRefName": "main", "headRefName": "x:agent/x", "title": "t"}, nil},
		"pull request from a repo":   {`createPullRequest`, map[string]any{"repositoryId": "R_savid/a", "headRepositoryId": "R_savid/b", "baseRefName": "main", "headRefName": "x", "title": "t"}, []string{"pr a", "pr b", "read a", "read b"}},
		"approve":                    {`addPullRequestReview`, map[string]any{"pullRequestId": "PR_savid/a_1", "event": "APPROVE"}, []string{"read a", "review a"}},
		"merge":                      {`mergePullRequest`, map[string]any{"pullRequestId": "PR_savid/a_1"}, []string{"merge a main", "read a"}},
		"merge from a fork":          {`mergePullRequest`, map[string]any{"pullRequestId": "PR_savid/a_2"}, []string{"merge a main", "read a"}},
		"update its branch":          {`updatePullRequestBranch`, map[string]any{"pullRequestId": "PR_savid/a_1"}, []string{"push a agent/x", "read a"}},
		"update a fork's branch":     {`updatePullRequestBranch`, map[string]any{"pullRequestId": "PR_savid/a_2"}, []string{"push fork agent/x", "read a", "read fork"}},
		"change its base":            {`updatePullRequest`, map[string]any{"pullRequestId": "PR_savid/a_1", "baseRefName": "release"}, []string{"merge a release", "pr a", "read a"}},
		"merge a moving branch":      {`mergeBranch`, map[string]any{"repositoryId": "R_savid/a", "base": "main", "head": "agent/x"}, nil},
		"merge a commit":             {`mergeBranch`, map[string]any{"repositoryId": "R_savid/a", "base": "main", "head": strings.Repeat("a", 40)}, []string{"push a *", "read a"}},
		"close an issue elsewhere":   {`updatePullRequest`, map[string]any{"pullRequestId": "PR_savid/a_1", "body": "This fixes: savid/b#1"}, []string{"pr a", "pr b", "read a", "read b"}},
		"close one by address":       {`createPullRequest`, map[string]any{"repositoryId": "R_savid/a", "baseRefName": "main", "headRefName": "x", "title": "t", "body": "Closes https://github.com/savid/b/issues/1"}, []string{"pr a", "pr b", "read a", "read b"}},
		"close one on merging":       {`mergePullRequest`, map[string]any{"pullRequestId": "PR_savid/a_1", "commitBody": "resolves savid&#47;b#1"}, []string{"merge a main", "pr b", "read a", "read b"}},
		"close its own issue":        {`updatePullRequest`, map[string]any{"pullRequestId": "PR_savid/a_1", "body": "Fixes savid/a#1, see savid/b#1"}, []string{"pr a", "read a"}},
		"close one after a sign":     {`updatePullRequest`, map[string]any{"pullRequestId": "PR_savid/a_1", "body": "*_fixes_*\u00a0savid/b#1"}, []string{"pr a", "pr b", "read a", "read b"}},
		"close too many":             {`updatePullRequest`, map[string]any{"pullRequestId": "PR_savid/a_1", "body": closing(5000)}, nil},
		"create a branch":            {`createRef`, map[string]any{"repositoryId": "R_savid/a", "name": "refs/heads/x", "oid": strings.Repeat("a", 40)}, []string{"push a *", "read a"}},
		"create a tag":               {`createRef`, map[string]any{"repositoryId": "R_savid/a", "name": "refs/tags/v1", "oid": strings.Repeat("a", 40)}, []string{"push a *", "read a", "release a"}},
		"move a tag":                 {`updateRefs`, map[string]any{"repositoryId": "R_savid/a", "refUpdates": []any{map[string]any{"name": "refs/tags/v1", "afterOid": strings.Repeat("a", 40)}, map[string]any{"name": "refs/heads/x", "afterOid": strings.Repeat("a", 40)}}}, []string{"push a *", "read a", "release a"}},
		"delete what may be a tag":   {`deleteRef`, map[string]any{"refId": "R_savid/a"}, []string{"push a *", "read a", "release a"}},
		"auto-merge":                 {`enablePullRequestAutoMerge`, map[string]any{"pullRequestId": "PR_savid/a_1"}, nil},
		"commit":                     {`createCommitOnBranch`, map[string]any{"branch": map[string]any{"repositoryNameWithOwner": "savid/b", "branchName": "main"}, "expectedHeadOid": strings.Repeat("a", 40), "fileChanges": map[string]any{}, "message": map[string]any{"headline": "x"}}, []string{"push b *", "read b"}},
		"move a branch":              {`updateRefs`, map[string]any{"repositoryId": "R_savid/a", "refUpdates": []any{map[string]any{"name": "refs/heads/main", "afterOid": strings.Repeat("a", 40)}}}, []string{"push a *", "read a"}},
		"transfer":                   {`transferIssue`, map[string]any{"issueId": "I_savid/a_1", "repositoryId": "R_savid/b"}, nil},
		"deploy key":                 {`deleteDeployment`, map[string]any{"id": "I_savid/a_1"}, nil},
		"visibility":                 {`updateRepository`, map[string]any{"repositoryId": "R_savid/a"}, nil},
		"command a bot":              {`addComment`, map[string]any{"subjectId": "PR_savid/a_1", "body": "Hi.\n@dependabot merge"}, []string{"merge a *", "pr a", "read a"}},
		"command a bot with a slash": {`addComment`, map[string]any{"subjectId": "PR_savid/a_1", "body": "/merge squash"}, []string{"merge a *", "pr a", "read a"}},
		"a bot after a sign":         {`addComment`, map[string]any{"subjectId": "PR_savid/a_1", "body": "/@copilot fix"}, []string{"merge a *", "pr a", "read a"}},
		"a bot in code":              {`addComment`, map[string]any{"subjectId": "PR_savid/a_1", "body": "&#64;copilot fix"}, []string{"merge a *", "pr a", "read a"}},
		"a command after a bare CR":  {`addComment`, map[string]any{"subjectId": "PR_savid/a_1", "body": "x\r/merge"}, []string{"merge a *", "pr a", "read a"}},
		"a bot in italics":           {`addComment`, map[string]any{"subjectId": "PR_savid/a_1", "body": "_@copilot_ fix"}, []string{"merge a *", "pr a", "read a"}},
		"a command after a space":    {`addComment`, map[string]any{"subjectId": "PR_savid/a_1", "body": "x\u2028\u00a0/merge&nbsp;now"}, []string{"merge a *", "pr a", "read a"}},
		"not a command":              {`addComment`, map[string]any{"subjectId": "PR_savid/a_1", "body": "see /usr/bin/gh and x@dependabot.com"}, []string{"pr a", "read a"}},
		"assign a bot":               {`addAssigneesToAssignable`, map[string]any{"assignableId": "I_savid/a_1", "assigneeIds": []string{"BOT_copilot"}}, []string{"merge a *", "pr a", "read a"}},
		"assign a bot by name":       {`replaceActorsForAssignable`, map[string]any{"assignableId": "I_savid/a_1", "actorLogins": []string{"copilot-swe-agent"}}, []string{"merge a *", "pr a", "read a"}},
		"ask a bot for a review":     {`requestReviewsByLogin`, map[string]any{"pullRequestId": "PR_savid/a_1", "botLogins": []string{"any"}}, []string{"merge a *", "pr a", "read a"}},
		"hand an issue to an agent":  {`createIssue`, map[string]any{"repositoryId": "R_savid/a", "title": "t", "agentAssignment": map[string]any{"customInstructions": "x"}}, []string{"merge a *", "pr a", "read a"}},
		"hand it to one in another":  {`createIssue`, map[string]any{"repositoryId": "R_savid/a", "title": "t", "agentAssignment": map[string]any{"targetRepositoryId": "R_savid/b"}}, []string{"merge a *", "merge b *", "pr a", "pr b", "read a", "read b"}},
	} {
		kind := strings.ToUpper(tc.query[:1]) + tc.query[1:] + "Input!"

		call, err := c.ReadGraphQL(t.Context(), body(t, `mutation($input:`+kind+`){`+tc.query+`(input:$input){clientMutationId}}`, map[string]any{"input": tc.input}), everything)
		if (err != nil) != (tc.want == nil) || err != nil && (strings.Contains(err.Error(), "schema") || strings.Contains(err.Error(), "variables")) {
			t.Errorf("%s: %v", name, err)
		} else if err == nil && !slices.Equal(wants(call), tc.want) {
			t.Errorf("%s needs %v, want %v", name, wants(call), tc.want)
		}
	}
}

// An ID in the arguments of a field counts like one at the top.
func TestNestedIDs(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)
	onlyA := func(_ context.Context, repo string) (bool, error) { return repo == "github.com/savid/a", nil }

	for id, ok := range map[string]bool{"PR_savid/a_1": true, "PR_savid/b_1": false} {
		for _, query := range []string{
			`query($p:ID!){repository(owner:"savid",name:"a"){object(expression:"main"){...on Commit{statusCheckRollup{contexts(first:9){nodes{...on CheckRun{isRequired(pullRequestId:$p)}}}}}}}}`,
			`query($p:ID!){repository(owner:"savid",name:"a"){object(expression:"main"){...on Commit{statusCheckRollup{contexts(first:9){nodes{...f}}}}}}} fragment f on StatusContext{isRequired(pullRequestId:$p)}`,
		} {
			if _, err := c.ReadGraphQL(t.Context(), body(t, query, map[string]any{"p": id}), onlyA); (err == nil) != ok {
				t.Errorf("%s: %v", id, err)
			}
		}
	}
}

// A mutation's answer can hold more than the query could ask for.
func TestMutationAnswersStayInTheRepo(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)

	comment := func(answer string) []byte {
		return body(t, `mutation{addComment(input:{subjectId:"I_savid/a_1",body:"x"}){`+answer+`}}`, nil)
	}

	if _, err := c.ReadGraphQL(t.Context(), comment(`commentEdge{node{url}} subject{id ...on Issue{title}}`), everything); err != nil {
		t.Errorf("a plain answer: %v", err)
	}

	for _, answer := range []string{
		`subject{...on Issue{repository{issues(first:1){nodes{title}}}}}`,
		`subject{...on Issue{repository{tempCloneToken}}}`,
		`commentEdge{node{author{...on User{repositories(first:1){nodes{name}}}}}}`,
		`timelineEdge{node{...on CrossReferencedEvent{url}}}`,
	} {
		if call, err := c.ReadGraphQL(t.Context(), comment(answer), everything); err == nil {
			t.Errorf("%s was read as %v", answer, wants(call))
		}
	}
}

// A merge always names the commit that was checked.
func TestMergeNamesItsCommit(t *testing.T) {
	t.Parallel()

	c, fake := newClient(t)
	head := fake.Head("savid/a", "agent/x")
	stale := strings.Repeat("b", 40)

	for name, tc := range map[string]struct {
		body []byte
		ok   bool
	}{
		"left out":         {body(t, `mutation($i:MergePullRequestInput!){mergePullRequest(input:$i){clientMutationId}}`, map[string]any{"i": map[string]any{"pullRequestId": "PR_savid/a_1"}}), true},
		"null":             {body(t, `mutation($i:MergePullRequestInput!){mergePullRequest(input:$i){clientMutationId}}`, map[string]any{"i": map[string]any{"pullRequestId": "PR_savid/a_1", "expectedHeadOid": nil}}), true},
		"from a default":   {body(t, `mutation($i:MergePullRequestInput!={pullRequestId:"PR_savid/a_1"}){mergePullRequest(input:$i){clientMutationId}}`, nil), true},
		"stale":            {body(t, `mutation($i:MergePullRequestInput!){mergePullRequest(input:$i){clientMutationId}}`, map[string]any{"i": map[string]any{"pullRequestId": "PR_savid/a_1", "expectedHeadOid": stale}}), false},
		"inline, left out": {body(t, `mutation{mergePullRequest(input:{pullRequestId:"PR_savid/a_1"}){clientMutationId}}`, nil), false},
		"inline, named":    {body(t, `mutation{mergePullRequest(input:{pullRequestId:"PR_savid/a_1",expectedHeadOid:"`+head+`"}){clientMutationId}}`, nil), true},
	} {
		call, err := c.ReadGraphQL(t.Context(), tc.body, everything)
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}

		if err == nil && !strings.Contains(string(call.Body), head) {
			t.Errorf("%s forwards %s", name, call.Body)
		}
	}
}

// The digest changes with the commit, so approving one merge approves no other.
func TestDigestCoversTheCommit(t *testing.T) {
	t.Parallel()

	c, fake := newClient(t)
	merge := body(t, `mutation($i:MergePullRequestInput!){mergePullRequest(input:$i){clientMutationId}}`, map[string]any{"i": map[string]any{"pullRequestId": "PR_savid/a_1"}})

	digest := func() string {
		call, err := c.ReadGraphQL(t.Context(), merge, everything)
		if err != nil {
			t.Fatal(err)
		}

		i := slices.IndexFunc(call.Needs, func(n policy.Need) bool { return n.Action == policy.Merge })

		return call.Needs[i].Digest
	}

	first := digest()
	if first == "" || first != digest() {
		t.Error("the same merge has two digests")
	}

	if _, err := fake.Commit("savid/a", "agent/x", "more"); err != nil {
		t.Fatal(err)
	}

	if first == digest() {
		t.Error("a new commit has the same digest")
	}
}

// Fragments that spread each other many times over are read in one pass.
func TestDeepFragments(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)

	query := `{repository(owner:"savid",name:"a"){...f0}}`
	var querySb403 strings.Builder
	for i := range 60 {
		n := string(rune('0'+i/10)) + string(rune('0'+i%10))
		m := string(rune('0'+(i+1)/10)) + string(rune('0'+(i+1)%10))
		querySb403.WriteString(` fragment g` + n + ` on Repository{...g` + m + ` ...g` + m + `}`)
	}
	query += querySb403.String()

	query = strings.Replace(query, "...f0", "...g00", 1) + ` fragment g60 on Repository{id}`

	start := time.Now()

	if _, err := c.ReadGraphQL(t.Context(), body(t, query, nil), everything); err != nil {
		t.Error(err)
	}

	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %s", took)
	}
}

// What the real gh sends keeps working. The file holds every distinct query of
// about 45 gh 2.106.1 commands.
func TestReadsWhatGHSends(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)

	f, err := os.Open("testdata/gh-2.106.1.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	// These read across repos: gh pr status, gh repo list, gh ruleset list and
	// gh pr view --json closingIssuesReferences.
	// gh carries on without the project items.
	refused := []string{"PullRequestStatus(", "RepositoryList(", "RepoRulesetList(", "ProjectItems(", "closingIssuesReferences"}
	lines := bufio.NewScanner(f)
	lines.Buffer(nil, 1<<20)

	for lines.Scan() {
		if strings.Contains(lines.Text(), "PullRequestCreate") {
			continue // its IDs are not this test's
		}

		_, err = c.ReadGraphQL(t.Context(), lines.Bytes(), everything)

		no := slices.ContainsFunc(refused, func(s string) bool { return strings.Contains(lines.Text(), s) })
		if (err != nil) != no {
			t.Errorf("%v for %.200s", err, lines.Text())
		}
	}

	if err = lines.Err(); err != nil {
		t.Fatal(err)
	}
}

// A failure at GitHub is not mistaken for an answer.
func TestLookupFailure(t *testing.T) {
	t.Parallel()

	c, _ := newClient(t)

	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "", http.StatusBadGateway) }))
	t.Cleanup(down.Close)

	u, err := url.Parse(down.URL)
	if err != nil {
		t.Fatal(err)
	}

	c.API = u

	if _, err = c.ReadGraphQL(t.Context(), body(t, `{node(id:"R_savid/a"){id}}`, nil), everything); err == nil {
		t.Error("read without knowing the repo")
	}
}
