package e2e_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/savid/git-broker/internal/broker"
	"github.com/savid/git-broker/pkg/policy"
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

// A yes that comes after git gave up counts when the same commit is made
// again, and for nothing else.
func TestLateYesToSigning(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 50 * time.Millisecond})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", []dict{
		{"repos": []string{"github.com/savid/a"}, "can": []string{"read"}},
		{"can": []string{"sign"}, "ask": true},
	}))
	c.ok("git clone -q https://github.com/savid/a")

	commit := func(at, message string) string {
		return fmt.Sprintf(`cd a && GIT_AUTHOR_DATE="%s +0000" GIT_COMMITTER_DATE="%s +0000" git commit --allow-empty -m '%s'`, at, at, message)
	}

	// The second line looks like a time, and is not one.
	message := "x\n\ncommitter a <a@example.com> 1 +0000"
	c.refused(commit("1800000000", message), "needs approval")

	if a := savid.answer("allow", ""); a.Request == nil || !strings.Contains(a.Request.Body, message) {
		t.Errorf("shows %+v", a.Request)
	}

	c.refused(commit("1800000060", strings.Replace(message, "1 +", "2 +", 1)), "needs approval")
	savid.answer("refuse", "")
	c.ok(commit("1800000060", message))
	c.refused(commit("1800000090", message), "needs approval")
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

	// A write may have arrived all the same.
	if code, out := do("POST", "/repos/savid/a/issues/1/labels", `["bug"]`); code != http.StatusBadGateway || !strings.Contains(out, "may or may not have happened") {
		t.Errorf("%d %s", code, out)
	}
}

// A push whose answer is lost is not reported as refused: GitHub has it.
func TestAnswerToAPushIsLost(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
				next.ServeHTTP(w, r)

				return
			}

			next.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		})
	}})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	c.clone()

	push := c.start("cd a && git push origin HEAD:main")
	savid.answer("allow", "")

	if r := <-push; r.err == nil || !strings.Contains(r.out, "may or may not have happened") || strings.Contains(r.out, "refused by git-broker") {
		t.Errorf("push: %v\n%s", r.err, r.out)
	}

	if l.github.Head("savid/a", "main") != strings.TrimSpace(c.ok("cd a && git rev-parse HEAD")) {
		t.Error("the push did not arrive, so this tests nothing")
	}
}

// A no to a mutation comes with a 200. The log says that it was one.
func TestLogSaysThatAMutationFailed(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))

			if !bytes.Contains(body, []byte("REJECT")) {
				next.ServeHTTP(w, r)

				return
			}

			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = io.WriteString(w, `{"data":{"addComment":null},"errors":[{"message":"Repository rule violations found"}]}`)
		})
	}})
	savid := l.admin()
	do := l.client(savid, grants())

	for text, reason := range map[string]string{"REJECT": "GitHub answered with errors", "fine": ""} {
		body := `{"query":"mutation{addComment(input:{subjectId:\"I_savid/a_1\",body:\"` + text + `\"}){errors:clientMutationId}}"}`

		if code, out := do("POST", "/graphql", body); code != http.StatusOK || strings.Contains(out, "violations") != (reason != "") {
			t.Errorf("%s = %d %s", text, code, out)
		}

		if e := savid.events("request.finished"); e[len(e)-1].Reason != reason {
			t.Errorf("%s: logged %+v", text, e[len(e)-1])
		}
	}
}

// A file asked for as it is comes back as it is.
func TestRawFiles(t *testing.T) {
	t.Parallel()

	files := map[string]string{"x.json": "{\n  \"b\": 1, \"a\": 2\n}\n", "README.md": "# Hello\n"}

	l := newLab(t, options{wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			file, ok := files[filepath.Base(r.URL.Path)]
			if !ok {
				next.ServeHTTP(w, r)

				return
			}

			w.Header().Set("Content-Type", "application/vnd.github.raw+json; charset=utf-8")
			_, _ = io.WriteString(w, file)
		})
	}})
	do := l.client(l.admin(), grants())

	for name, want := range files {
		if code, out := do("GET", "/repos/savid/a/contents/"+name, ""); code != http.StatusOK || out != want {
			t.Errorf("%s = %d %q", name, code, out)
		}
	}
}

// An answer in JavaScript would hold what git-broker takes out of JSON.
func TestScriptsAreNotPassedOn(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{wrap: func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			_, _ = io.WriteString(w, `/**/x({"temp_clone_token":"SECRET"})`)
		})
	}})

	if code, out := l.client(l.admin(), grants())("GET", "/repos/savid/a", ""); code != http.StatusBadGateway || strings.Contains(out, "SECRET") {
		t.Errorf("%d %s", code, out)
	}
}

// Taking an approval back stops what still runs on it, even once it was spent
// or ran out.
func TestRevokingWhatIsInUse(t *testing.T) {
	t.Parallel()

	for _, answer := range []broker.Answer{{Allow: true}, {Allow: true, For: time.Minute}} {
		l := newLab(t, options{})
		login := l.admin().account("raw", "12h", grants())

		_, token, err := l.broker.IssueToken(t.Context(), login, agentIP, noScope, 0)
		if err != nil {
			t.Fatal(err)
		}

		c := broker.Client{Account: "raw", Session: "raw", Token: token.ID, Machine: agentIP}
		needs := []policy.Need{{Action: policy.Push, Repo: "github.com/savid/a", Ref: "main", Digest: "d"}}
		id := l.approve(c, needs, answer)

		ticket, _, err := l.broker.Check(t.Context(), c, needs)
		if err != nil || !ticket.Admitted() {
			t.Fatal(ticket, err)
		}

		l.later(2 * time.Minute)

		soon, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		if why := l.broker.Watch(soon, ticket); why != "" {
			t.Errorf("for %s: ended before it was revoked: %s", answer.For, why)
		}

		cancel()

		if err = l.broker.RevokeApproval(t.Context(), "savid", id); err != nil {
			t.Error(err)
		}

		if why := l.broker.Watch(t.Context(), ticket); why != "its approval was revoked" {
			t.Errorf("for %s: ended: %s", answer.For, why)
		}

		if err = l.broker.RevokeApproval(t.Context(), "savid", id); !errors.Is(err, broker.ErrConflict) {
			t.Errorf("revoking it twice: %v", err)
		}
	}
}

func (l *lab) approve(c broker.Client, needs []policy.Need, answer broker.Answer) string {
	l.t.Helper()

	id, err := l.broker.Raise(l.t.Context(), c, needs, func() broker.Details { return broker.Details{} })
	if err != nil {
		l.t.Fatal(err)
	}

	if _, err = l.broker.AnswerApproval(l.t.Context(), "savid", id, answer); err != nil {
		l.t.Fatal(err)
	}

	return id
}
