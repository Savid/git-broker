package e2e_test

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-faster/yaml"

	"github.com/savid/git-broker/api"
	"github.com/savid/git-broker/internal/broker"
	"github.com/savid/git-broker/internal/testutil/fakegithub"
)

func (l *lab) raw(h http.Handler, ip, method, target, secret string, header http.Header, body string) (int, string) {
	l.t.Helper()

	r := httptest.NewRequestWithContext(l.t.Context(), method, target, strings.NewReader(body))
	r.RemoteAddr = ip + ":40000"

	maps.Copy(r.Header, header)

	if body != "" && header["Content-Type"] == nil {
		r.Header.Set("Content-Type", "application/json")
	}

	if secret != "" {
		r.Header.Set("Authorization", "Bearer "+secret)
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	return w.Code, w.Body.String()
}

// operation is one the spec names.
type operation struct {
	id, method, path string
	rights           []string
}

func operations(t *testing.T) []operation {
	t.Helper()

	var spec struct {
		Paths    map[string]map[string]any `yaml:"paths"`
		Security []map[string][]string     `yaml:"security"`
	}
	if err := yaml.Unmarshal(api.Spec, &spec); err != nil {
		t.Fatal(err)
	}

	var out []operation

	for path, item := range spec.Paths {
		for method, raw := range item {
			op, ok := raw.(map[string]any)
			if !ok {
				continue
			}

			id, _ := op["operationId"].(string)
			o := operation{id: id, method: strings.ToUpper(method), path: strings.NewReplacer("{id}", "a-1", "{name}", "container").Replace(path)}

			o.rights = spec.Security[0]["login"]
			if own, has := op["security"].([]any); has {
				o.rights = rightsOf(own)
			}

			out = append(out, o)
		}
	}

	if len(out) < 15 {
		t.Fatalf("read only %d operations", len(out))
	}

	return out
}

func rightsOf(security []any) []string {
	var out []string

	for _, s := range security {
		scheme, _ := s.(map[string]any)
		list, _ := scheme["login"].([]any)

		for _, r := range list {
			right, _ := r.(string)
			out = append(out, right)
		}
	}

	return out
}

// A service account cannot manage git-broker, whatever it sends and wherever
// it sends it, and so cannot answer its own request.
func TestServiceAccountsCannotManage(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 50 * time.Millisecond})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	c.clone()
	c.refused("cd a && git push origin HEAD:main", "(a-1)")

	secrets := map[string]string{
		"nothing":   "",
		"its login": strings.TrimSpace(c.ok("cat login")),
		"its token": strings.TrimSpace(c.ok("git-broker token")),
	}

	for _, op := range operations(t) {
		if op.id == "getHealth" {
			continue
		}

		for name, secret := range secrets {
			// Even from the tool's own machine, on the management address.
			for _, ip := range []string{agentIP, toolIP} {
				if code, out := l.raw(l.manage, ip, op.method, op.path, secret, nil, `{"decision":"allow"}`); code != http.StatusUnauthorized {
					t.Errorf("%s with %s from %s = %d %s", op.id, name, ip, code, out)
				}
			}

			// On the gateway, which agents can reach, there is no management.
			if code, out := l.raw(l.gateway, agentIP, op.method, op.path, secret, nil, `{"decision":"allow"}`); code != http.StatusUnauthorized && code != http.StatusForbidden {
				t.Errorf("%s at the gateway with %s = %d %s", op.id, name, code, out)
			}
		}
	}

	// A stolen management login does not help at the gateway either, nor from
	// the agent's machine at the management address.
	if code, out := l.raw(l.gateway, agentIP, http.MethodPost, "/api/v1/approvals/a-1/answer", savid.login, nil, `{"decision":"allow"}`); code != http.StatusUnauthorized {
		t.Errorf("answering at the gateway = %d %s", code, out)
	}

	if a := savid.waiting(); a.ID != "a-1" {
		t.Errorf("waiting: %+v", a)
	}

	c.refused("cd a && git push origin HEAD:main", "(a-1)")
}

func TestManagementLoginWorksFromOneMachine(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 50 * time.Millisecond})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	c.clone()
	c.refused("cd a && git push origin HEAD:main", "(a-1)")

	for _, ip := range []string{agentIP, otherIP} {
		thief := &tool{lab: l, ip: ip, login: savid.login}
		if code := thief.call(http.MethodPost, "/approvals/a-1/answer", dict{"decision": "allow"}, nil); code != http.StatusUnauthorized {
			t.Errorf("answering from %s = %d", ip, code)
		}
	}

	refused := savid.events("login.refused")
	if len(refused) != 2 || refused[0].By != "savid" || refused[0].Machine != agentIP {
		t.Errorf("logged %+v", refused)
	}

	savid.answer("allow", "")
	c.ok("cd a && git push origin HEAD:main")
}

// Each login does what its rights say and nothing else.
func TestRights(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	l.admin().account("container", "12h", grants())

	logins := map[string]*tool{}

	for _, right := range broker.Rights {
		logins[string(right)] = &tool{lab: l, ip: toolIP, login: l.login(string(right), right)}
	}

	for _, op := range operations(t) {
		if op.id == "getHealth" {
			continue
		}

		if len(op.rights) != 1 {
			t.Fatalf("%s needs %v", op.id, op.rights)
		}

		for right, tl := range logins {
			if right == op.rights[0] && op.id == "streamEvents" {
				continue // it would not end
			}

			code, out := l.raw(l.manage, toolIP, op.method, op.path, tl.login, nil, "")
			if code >= http.StatusInternalServerError {
				t.Errorf("%s = %d %s", op.id, code, out)
			}

			if allowed := code != http.StatusForbidden && code != http.StatusUnauthorized; allowed != (right == op.rights[0]) {
				t.Errorf("%s with the %s right = %d", op.id, right, code)
			}
		}
	}
}

func TestDecisionsNameTheirLogin(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 50 * time.Millisecond})
	savid := l.admin()
	reviewer := &tool{lab: l, ip: toolIP, login: l.login("reviewer", broker.Approve)}
	c := l.container(agentIP, savid.account("container", "12h", grants()))
	c.clone()
	c.refused("cd a && git push origin HEAD:main", "(a-1)")
	reviewer.answer("refuse", "")

	if e := savid.events("approval.refused"); len(e) != 1 || e[0].By != "reviewer" || e[0].Approval != "a-1" {
		t.Errorf("logged %+v", e)
	}

	if e := savid.events("account.created"); len(e) != 1 || e[0].By != "savid" {
		t.Errorf("logged %+v", e)
	}

	// The first answer counts.
	if code := savid.call(http.MethodPost, "/approvals/a-1/answer", dict{"decision": "allow"}, nil); code != http.StatusConflict {
		t.Errorf("a second answer = %d", code)
	}
}

func TestBadManagementRequests(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	savid.account("container", "12h", grants())

	read := []dict{{"repos": []string{"github.com/savid/a"}, "can": []string{"read"}}}

	for name, tc := range map[string]struct {
		method, path string
		body         any
		code         int
	}{
		"same account twice":     {"POST", "/accounts", dict{"name": "container", "session": "12h", "grants": read}, 409},
		"a name with a path":     {"POST", "/accounts", dict{"name": "../x", "session": "12h", "grants": read}, 400},
		"a repo with no server":  {"POST", "/accounts", dict{"name": "x", "session": "12h", "grants": []dict{{"repos": []string{"savid/a"}, "can": []string{"read"}}}}, 400},
		"an unknown action":      {"POST", "/accounts", dict{"name": "x", "session": "12h", "grants": []dict{{"repos": []string{"github.com/savid/a"}, "can": []string{"admin"}}}}, 400},
		"a session too long":     {"POST", "/accounts", dict{"name": "x", "session": "721h", "grants": read}, 400},
		"no machines":            {"POST", "/accounts", dict{"name": "x", "session": "12h", "machines": 0, "grants": read}, 400},
		"too many machines":      {"POST", "/accounts", dict{"name": "x", "session": "12h", "machines": 101, "grants": read}, 400},
		"no such account":        {"PUT", "/accounts/nobody", dict{"session": "12h", "grants": read}, 404},
		"a limit on nobody":      {"POST", "/limits", dict{"on": dict{"kind": "account", "id": "contaner"}, "stop": true}, 404},
		"a limit on nothing":     {"POST", "/limits", dict{"on": dict{"kind": "account"}, "stop": true}, 400},
		"a limit without effect": {"POST", "/limits", dict{"on": dict{"kind": "everyone"}}, 400},
		"stop and only":          {"POST", "/limits", dict{"on": dict{"kind": "everyone"}, "stop": true, "only": dict{"can": []string{"read"}}}, 400},
		"no such approval":       {"POST", "/approvals/a-9/answer", dict{"decision": "allow"}, 404},
		"an odd approval":        {"GET", "/approvals/x", nil, 404},
		"a decision left out":    {"POST", "/approvals/a-9/answer", dict{}, 400},
		"no such token":          {"POST", "/tokens/t-9/revoke", nil, 404},
		"no such session":        {"POST", "/sessions/x/revoke", nil, 404},
		"no such limit":          {"DELETE", "/limits/l-9", nil, 404},
	} {
		if code := savid.call(tc.method, tc.path, tc.body, nil); code != tc.code {
			t.Errorf("%s = %d, want %d", name, code, tc.code)
		}
	}
}

// The log and the approvals together tell the story, without a secret or a
// line of code in the events.
func TestLogHoldsNoSecrets(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 50 * time.Millisecond})
	savid := l.admin()
	c := l.container(agentIP, savid.account("container", "12h", grants())).withGH()
	c.clone()
	c.ok("cd a && echo LINEOFCODE > f && git add f && git commit -qm f && git push -q origin HEAD:agent/one && gh pr create --title t --body PRIVATEBODY --head agent/one")
	c.refused("cd a && git push origin HEAD:main", "(a-1)")
	c.refused("cd a && gh api -X PUT repos/savid/a/contents/f -f message=m -f content=TElORU9GQ09ERQ==", "it may not push")
	c.refused(`cd a && gh api graphql -f query='mutation{nope(x:"PRIVATEQUERY")}'`, "schema")
	savid.answer("allow", "1h")
	c.ok("cd a && git push -q origin HEAD:main")
	savid.must(http.MethodPost, "/accounts/container/revoke", nil)

	_, log := l.raw(l.manage, toolIP, http.MethodGet, "/api/v1/events?limit=1000", savid.login, nil, "")

	for _, secret := range []string{
		realToken, fakegithub.TempCloneToken, savid.login, strings.TrimSpace(c.ok("cat login")), "gbt_", "gbl_", "gbm_",
		"LINEOFCODE", "TElORU9G", "PRIVATEBODY", "PRIVATEQUERY", "PRIVATE KEY",
	} {
		if strings.Contains(log, secret) {
			t.Errorf("the log holds %q", secret)
		}
	}

	for _, want := range []string{
		"account.created", "session.opened", "token.issued", "request.allowed", "request.finished", "request.refused",
		"approval.requested", "approval.allowed", "approval.ended", "session.revoked", "limit.set",
	} {
		if !slices.ContainsFunc(savid.events(), func(e event) bool { return e.Type == want }) {
			t.Errorf("the log has no %s", want)
		}
	}
}
