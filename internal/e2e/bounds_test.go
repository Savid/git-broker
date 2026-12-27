package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// withPull returns a container with a pull request from agent/x into agent/base.
func withPull(t *testing.T, opt options, more ...dict) (*lab, *tool, *container) {
	t.Helper()

	l := newLab(t, opt)
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", append(grants(), more...))).withGH()

	c.clone()
	c.ok("cd a && git push -q origin HEAD:agent/base && echo x > f && git add f && git commit -qm f && git push -q origin HEAD:agent/x")
	l.github.AddPull("savid/a", "Add f", "agent/x", "")
	l.github.Retarget("savid/a", 1, "agent/base")

	return l, savid, c
}

// A yes to merge into one branch is not a yes to merge into main.
func TestMergeStaysInItsBranch(t *testing.T) {
	t.Parallel()

	l, savid, c := withPull(t, options{}, dict{"repos": []string{"github.com/savid/a"}, "can": []string{"merge"}, "branches": []string{"agent/*"}, "ask": true})
	old := l.github.Head("savid/a", "main")

	merge := c.start("cd a && gh pr merge 1 --merge")

	if a := savid.waiting(); a.Needs[0].Ref != "agent/base" || a.Changes[0].Ref != "pull request #1 into agent/base" {
		t.Errorf("asks for %+v, changes %+v", a.Needs, a.Changes)
	}

	// Someone points it at main while it waits, and it is allowed.
	l.github.Retarget("savid/a", 1, "main")
	savid.answer("allow", "")

	if r := <-merge; r.err == nil || !strings.Contains(r.out, "it changed while it waited") {
		t.Errorf("merge: %v\n%s", r.err, r.out)
	}

	merge = c.start("cd a && gh pr merge 1 --merge")
	savid.answer("refuse", "")

	if r := <-merge; r.err == nil {
		t.Error("the unspent yes merged into main")
	}

	if l.github.Head("savid/a", "main") != old {
		t.Error("main moved")
	}

	// The agent cannot point it there by itself.
	for _, command := range []string{"gh pr edit 1 --base main", "gh api -X PATCH repos/savid/a/pulls/1 -f base=main"} {
		edit := c.start("cd a && " + command)
		if a := savid.answer("refuse", ""); a.Needs[0].Action != "merge" || a.Needs[0].Ref != "main" {
			t.Errorf("%s asks for %+v", command, a.Needs)
		}

		if r := <-edit; r.err == nil {
			t.Errorf("%s was allowed", command)
		}
	}
}

// Merging takes a grant for the branch it goes into, as pushing does.
func TestMergeNeedsItsBranch(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", []dict{
		{"repos": []string{"github.com/savid/a"}, "can": []string{"read", "pr"}},
		{"can": []string{"sign"}},
		{"repos": []string{"github.com/savid/a"}, "can": []string{"push", "merge"}, "branches": []string{"agent/*"}},
	})).withGH()
	c.clone()
	c.ok("cd a && git push -q origin HEAD:agent/base && echo x > f && git add f && git commit -qm f && git push -q origin HEAD:agent/x")
	c.ok("cd a && gh pr create --title t --body b --head agent/x --base main && gh pr create --title t --body b --head agent/x --base agent/base")
	c.refused("cd a && gh pr merge 1 --merge", "It may merge to agent/*")
	c.ok("cd a && gh pr merge 2 --merge")
}

// Other approvals are for the commit that was shown, too.
func TestApprovalsAreForTheirCommit(t *testing.T) {
	t.Parallel()

	for name, command := range map[string]string{
		"review":   "gh pr review 1 --approve",
		"workflow": "gh api -X POST repos/savid/a/actions/workflows/x.yml/dispatches -f ref=agent/x",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			l, savid, c := withPull(t, options{}, dict{"repos": []string{"github.com/savid/a"}, "can": []string{"review"}, "ask": true})
			before := len(l.github.Writes())
			run := c.start("cd a && " + command)

			if a := savid.waiting(); !strings.Contains(a.Needs[0].Detail, l.github.Head("savid/a", "agent/x")[:7]) {
				t.Errorf("asks for %+v", a.Needs)
			}

			if _, err := l.github.Commit("savid/a", "agent/x", "more"); err != nil {
				t.Fatal(err)
			}

			savid.answer("allow", "")

			if r := <-run; r.err == nil || !strings.Contains(r.out, "it changed while it waited") {
				t.Errorf("%s: %v\n%s", command, r.err, r.out)
			}

			if n := len(l.github.Writes()) - before; n != 0 {
				t.Errorf("GitHub got %d writes", n)
			}

			run = c.start("cd a && " + command)
			savid.answer("allow", "")

			if r := <-run; r.err != nil {
				t.Errorf("%s: %v\n%s", command, r.err, r.out)
			}
		})
	}
}

// An approval says what it could not show.
func TestApprovalSaysWhatIsMissing(t *testing.T) {
	t.Parallel()

	files := make([]dict, 300)
	for i := range files {
		files[i] = dict{"filename": fmt.Sprintf("f%d", i), "status": "added", "patch": "+x"}
	}

	delete(files[7], "patch")

	_, savid, c := withPull(t, options{hold: 50 * time.Millisecond, wrap: stub("/compare/", http.StatusOK, dict{"files": files})},
		dict{"repos": []string{"github.com/savid/a"}, "can": []string{"merge"}, "branches": []string{"*"}, "ask": true})
	c.refused("cd a && gh pr merge 1 --merge", "needs approval")

	if a := savid.answer("refuse", ""); !strings.Contains(a.Note, "leaves out 1 changed files") || !strings.Contains(a.Note, "only the first 300") {
		t.Errorf("note %q", a.Note)
	}
}

// An approval without a diff says why, so that an agent's doing looks unlike a
// GitHub that is down.
func TestApprovalSaysWhyNothingIsShown(t *testing.T) {
	t.Parallel()

	const why = "git-broker could not work out the changes"

	for want, tc := range map[string]struct {
		script string
		wrap   func(http.Handler) http.Handler
	}{
		why + ": more than 1000 files change":                      {"cd a && for i in $(seq 1001); do echo > EVIL$i; done; git add . && git commit -qm x && git push origin HEAD:main", nil},
		why + ": more than 20 branches and tags change":            {"cd a && for i in $(seq 21); do git tag EVIL$i; done; git push origin --tags", nil},
		why + "; GitHub did not say what the pull request changes": {"cd a && gh pr merge 1 --merge", stub("/compare/", http.StatusInternalServerError, dict{"message": "EVIL"})},
	} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()

			_, savid, c := withPull(t, options{hold: 50 * time.Millisecond, wrap: tc.wrap},
				dict{"repos": []string{"github.com/savid/a"}, "can": []string{"merge"}, "branches": []string{"*"}, "ask": true})
			c.refused(tc.script, "needs approval")

			if a := savid.waiting(); a.Note != want || a.Diff != "" {
				t.Errorf("note %q, diff %q", a.Note, a.Diff)
			}
		})
	}
}

// stub answers every request whose path holds part.
func stub(part string, status int, body any, header ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.Contains(r.URL.Path, part) {
				next.ServeHTTP(w, r)

				return
			}

			w.Header().Set("Content-Type", "application/vnd.github+json")

			for i := 0; i < len(header); i += 2 {
				w.Header().Set(header[i], header[i+1])
			}

			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(body) //nolint:errchkjson // a test's plain values
		})
	}
}

// client is an account's token, for requests that no tool would send.
func (l *lab) client(savid *tool, grants []dict) func(method, target, body string) (int, string) {
	l.t.Helper()

	login := savid.account("raw", "12h", grants)

	secret, _, err := l.broker.IssueToken(l.t.Context(), login, agentIP, noScope, 0)
	if err != nil {
		l.t.Fatal(err)
	}

	return func(method, target, body string) (int, string) {
		return l.raw(l.gateway, agentIP, method, target, secret, nil, body)
	}
}

// What GitHub answers must not work, or lead anywhere, without git-broker.
func TestAnswersAreCleaned(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{wrap: stub("/contents/", http.StatusOK, dict{
		"temp_clone_token": "SECRET", "download_url": "https://raw.githubusercontent.com/savid/a/main/f?token=SECRET",
	})})
	do := l.client(l.admin(), grants())

	if code, out := do("GET", "/repos/savid/a/contents/f", ""); code != http.StatusOK || strings.Contains(out, "SECRET") || !strings.Contains(out, "/main/f") {
		t.Errorf("%d %s", code, out)
	}

	// An issue that moved to another repo is not the same number in this one.
	l = newLab(t, options{wrap: stub("/issues/9", http.StatusMovedPermanently, dict{}, "Location", "https://api.github.com/repositories/222/issues/9")})
	do = l.client(l.admin(), grants())

	if code, out := do("GET", "/repos/savid/a/issues/9", ""); code != http.StatusBadGateway || !strings.Contains(out, "has moved") {
		t.Errorf("%d %s", code, out)
	}
}

// Neither asking nor an ID tells an account what else there is.
func TestNothingToProbe(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 10 * time.Millisecond})
	l.github.AddPull("savid/b", "SECRETTITLE", "main", "")

	savid := l.admin()
	do := l.client(savid, append(grants(), dict{"repos": []string{"github.com/savid/b"}, "can": []string{"read"}, "ask": true}))

	ask := func(repo string) string {
		_, out := do("POST", "/broker/v1/ask", `{"needs":[{"action":"pr","repo":"github.com/`+repo+`"}]}`)

		return strings.ReplaceAll(out, repo, "REPO")
	}

	if there, not := ask("savid/b"), ask("savid/c"); there != not {
		t.Errorf("a private repo: %s, none: %s", there, not)
	}

	before := len(l.github.Requests())

	if code, out := do("POST", "/broker/v1/ask", `{"needs":[{"action":"read","repo":"github.com/savid/b/issues"}]}`); code != http.StatusBadRequest {
		t.Errorf("asking below a repo = %d %s", code, out)
	}

	if len(l.github.Requests()) != before {
		t.Error("it reached GitHub")
	}

	// b may be asked for by name. An ID is the same as one that is made up.
	answers := map[string]bool{}

	for _, id := range []string{"PR_savid/b_1", "PR_savid/open_1", "R_savid/nothing", "P_1", "U_savid"} {
		for _, query := range []string{
			`{node(id:\"` + id + `\"){id}}`,
			`mutation{mergePullRequest(input:{pullRequestId:\"` + id + `\",expectedHeadOid:\"x\"}){clientMutationId}}`,
		} {
			if strings.HasPrefix(id, "U_") && strings.HasPrefix(query, "mutation") {
				continue
			}

			_, out := do("POST", "/graphql", `{"query":"`+query+`"}`)
			answers[out] = true
		}
	}

	if len(answers) != 1 {
		t.Errorf("answers differ: %v", answers)
	}

	if len(savid.events("approval.requested")) != 0 {
		t.Error("an ID raised a question")
	}
}

// A stopped account costs nothing at GitHub.
func TestStoppedAccountMakesNoCalls(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	do := l.client(savid, grants())
	savid.must(http.MethodPost, "/limits", dict{"on": dict{"kind": "account", "id": "raw"}, "stop": true})

	before := len(l.github.Requests())

	for _, target := range []string{"/graphql", "/repos/savid/a/actions/workflows/x/dispatches"} {
		if _, out := do("POST", target, `{"query":"{node(id:\"R_savid/a\"){id}}","ref":"main"}`); !strings.Contains(out, "blocked by a limit") {
			t.Errorf("%s = %s", target, out)
		}
	}

	if n := len(l.github.Requests()) - before; n != 0 {
		t.Errorf("made %d calls", n)
	}
}

// lateBody is a request whose body arrives after something else happened.
type lateBody struct {
	io.Reader
	once   sync.Once
	before func()
}

func (b *lateBody) Read(p []byte) (int, error) {
	b.once.Do(b.before)

	return b.Reader.Read(p)
}

// A token that ends while its request arrives is no use, and above all does
// not lose the limit it was made with.
func TestTokenEndsWhileARequestArrives(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	login := l.admin().account("container", "12h", grants())

	for target, body := range map[string]string{
		"/repos/savid/a/issues": `{"title":"t"}`,
		"/graphql":              `{"query":"mutation{addComment(input:{subjectId:\"I_savid/a_1\",body:\"x\"}){clientMutationId}}"}`,
		"http://github.com/savid/a/git-receive-pack": "006b" + strings.Repeat("0", 40) + " " + strings.Repeat("1", 40) + " refs/heads/agent/late0000",
	} {
		only := noScope
		only.Can = append(only.Can, "read")

		secret, _, err := l.broker.IssueToken(t.Context(), login, agentIP, only, time.Minute)
		if err != nil {
			t.Fatal(err)
		}

		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, target, &lateBody{Reader: strings.NewReader(body), before: func() { l.later(2 * time.Minute) }})
		r.RemoteAddr = agentIP + ":1"
		r.Header.Set("Authorization", "Bearer "+secret)

		w := httptest.NewRecorder()
		l.gateway.ServeHTTP(w, r)

		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s = %d %s", target, w.Code, w.Body)
		}
	}

	if writes := l.github.Writes(); len(writes) != 0 {
		t.Errorf("GitHub got %v", writes)
	}
}

// A misspelt field must not quietly mean something else.
func TestMisspeltFields(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	main := func(more string, v any) dict {
		return dict{"repos": []string{"github.com/savid/a"}, "can": []string{"push"}, "branches": []string{"main"}, more: v}
	}

	for name, tc := range map[string]struct {
		method, path string
		body         dict
	}{
		"asks":           {"PUT", "/accounts/container", dict{"session": "12h", "grants": []dict{main("asks", true)}}},
		"Ask":            {"PUT", "/accounts/container", dict{"session": "12h", "grants": []dict{main("Ask", true)}}},
		"public_only":    {"POST", "/accounts", dict{"name": "x", "session": "12h", "grants": []dict{main("public_only", true)}}},
		"in the account": {"POST", "/accounts", dict{"name": "x", "session": "12h", "grants": []dict{}, "stopped": true}},
		"branch":         {"POST", "/limits", dict{"on": dict{"kind": "everyone"}, "only": dict{"can": []string{"push"}, "branch": []string{"agent/*"}}}},
		"until":          {"POST", "/limits", dict{"on": dict{"kind": "everyone"}, "stop": true, "until": "tomorrow"}},
		"in the target":  {"POST", "/limits", dict{"on": dict{"kind": "everyone", "name": "x"}, "stop": true}},
		"once":           {"POST", "/approvals/a-1/answer", dict{"decision": "allow", "duration": "1h"}},
		"reason":         {"POST", "/accounts/container/revoke", dict{"reason": "x"}},
	} {
		if code := savid.call(tc.method, tc.path, tc.body, nil); code != http.StatusBadRequest {
			t.Errorf("%s = %d", name, code)
		}
	}

	c.refused(`git-broker token -only '{"repo":["github.com/savid/a"]}'`, "holds no other field")
	// An unset variable is not the full token.
	c.refused(`git-broker token -only "$UNSET"`, "-only is empty")
	c.refused(`git-broker token -only "$UNSET" -for 5m`, "-only is empty")
	c.refused(`git-broker token -for "$UNSET"`, "-for is empty")
}

// The log says how a request ended even if its client left first.
func TestLogSaysHowItEnded(t *testing.T) {
	t.Parallel()

	arrived, leave := make(chan struct{}), make(chan struct{})

	l := newLab(t, options{wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/labels") {
				close(arrived)
				<-leave
			}

			next.ServeHTTP(w, r)
		})
	}})
	savid := l.admin()
	login := savid.account("container", "12h", grants())

	secret, _, err := l.broker.IssueToken(t.Context(), login, agentIP, noScope, 0)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/repos/savid/a/labels", http.NoBody)
	r.RemoteAddr = agentIP + ":1"
	r.Header.Set("Authorization", "Bearer "+secret)

	go func() {
		<-arrived
		cancel()
	}()

	func() {
		defer func() { _ = recover() }()

		l.gateway.ServeHTTP(httptest.NewRecorder(), r)
	}()
	close(leave)

	if e := savid.events("request.finished"); len(e) != 1 {
		t.Errorf("a client that left: logged %+v", e)
	}
}

// One account cannot fill the disk with pushes that wait.
func TestWaitingPushesAreFew(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 3 * time.Second})
	c := l.container(agentIP, l.admin().account("container", "12h", grants()))
	c.clone()

	var pushes []<-chan result
	for range 5 {
		pushes = append(pushes, c.start("cd a && git push origin HEAD:main"))
	}

	many := 0

	for _, p := range pushes {
		if r := <-p; strings.Contains(r.out, "too many pushes waiting") {
			many++
		}
	}

	if many != 2 {
		t.Errorf("%d of 5 pushes were turned away, want 2", many)
	}
}

// One missing key hides neither the other accounts nor a new account's login.
func TestMissingSigningKey(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	savid.account("one", "12h", grants())
	savid.account("two", "12h", grants())
	l.breakKeys("one")

	var out struct {
		Accounts []struct{ Name, SigningKey string }
	}

	if code := savid.call(http.MethodGet, "/accounts", nil, &out); code != http.StatusOK || len(out.Accounts) != 2 || out.Accounts[0].SigningKey != "" || out.Accounts[1].SigningKey == "" {
		t.Errorf("listing accounts = %d %+v", code, out)
	}

	l.breakKeys("")

	if code := savid.call(http.MethodPost, "/accounts", dict{"name": "three", "session": "12h", "grants": grants()}, nil); code != http.StatusInternalServerError {
		t.Errorf("an account without a key = %d", code)
	}

	if code := savid.call(http.MethodGet, "/accounts/three", nil, nil); code != http.StatusNotFound {
		t.Errorf("half an account = %d", code)
	}
}

// A reader that is ahead of the log hears that it was restored from a backup.
func TestReaderAheadOfTheLog(t *testing.T) {
	t.Parallel()

	savid := newLab(t, options{}).admin()

	for _, path := range []string{"/events?after=5000", "/events/stream?after=5000"} {
		if code := savid.call(http.MethodGet, path, nil, nil); code != http.StatusConflict {
			t.Errorf("%s = %d", path, code)
		}
	}
}

// One request costs GitHub a few calls at most, whatever it names.
func TestOneRequestIsCheap(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	do := l.client(l.admin(), grants())

	var text, query strings.Builder
	for i := range 1000 {
		fmt.Fprintf(&text, "fix savid/r%d#1 ", i)
		fmt.Fprintf(&query, `a%d:repository(owner:"savid",name:"r%d"){id}`, i, i)
	}

	ids := make([]string, 100)
	for i := range ids {
		ids[i] = fmt.Sprintf("I_savid/open_%d", i+1)
	}

	for _, tc := range []struct {
		method, target string
		body           dict
		most           int
	}{
		{"POST", "/repos/savid/a/pulls", dict{"title": "t", "head": "agent/x", "base": "main", "body": text.String()}, 0},
		{"POST", "/graphql", dict{"query": "{" + query.String() + "}"}, 0},
		{"POST", "/graphql", dict{"query": "query($i:[ID!]!){nodes(ids:$i){id}}", "variables": dict{"i": ids}}, 4},
		{"GET", "/repos/savid/a/labels", nil, 1}, // granted by name, so nobody asks whether it is public
	} {
		body := ""

		if tc.body != nil {
			b, err := json.Marshal(tc.body)
			if err != nil {
				t.Fatal(err)
			}

			body = string(b)
		}

		before := len(l.github.Requests())
		do(tc.method, tc.target, body)

		if n := len(l.github.Requests()) - before; n > tc.most {
			t.Errorf("%s %s %.60s made %d calls, want at most %d", tc.method, tc.target, body, n, tc.most)
		}
	}
}

// The log says which repo a refused call was about.
func TestRefusalNamesItsRepo(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	l.client(savid, grants())("GET", "/repos/savid/a/hooks", "")

	var out struct {
		Events []struct{ Needs []struct{ Repo string } }
	}

	savid.call(http.MethodGet, "/events?type=request.refused", nil, &out)

	if len(out.Events) != 1 || len(out.Events[0].Needs) != 1 || out.Events[0].Needs[0].Repo != "github.com/savid/a" {
		t.Errorf("logged %+v", out.Events)
	}
}
