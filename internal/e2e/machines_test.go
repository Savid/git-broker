package e2e_test

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

const thirdIP = "10.0.0.4"

// Two containers share a login and work side by side, a third finds no room,
// and what one is allowed or loses is its own.
func TestSharedLogin(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 50 * time.Millisecond})
	savid := l.admin()
	login := savid.accountWith("sandbox", dict{"name": "sandbox", "session": "12h", "machines": 2, "grants": grants()})

	one, two := l.container(agentIP, login), l.container(otherIP, login)
	one.clone()
	two.clone()

	if code, out := l.raw(l.gateway, thirdIP, http.MethodPost, "/broker/v1/token", login, nil, "{}"); code != http.StatusForbidden || !strings.Contains(out, "in use on 2 machines") {
		t.Errorf("a third machine = %d %s", code, out)
	}

	// The log names the one that was turned away, and the list who has a place.
	if e := savid.events("token.refused"); len(e) != 1 || e[0].Machine != thirdIP {
		t.Errorf("logged %+v", e)
	}

	var list struct {
		Sessions []struct {
			ID        string    `json:"id"`
			HeldUntil time.Time `json:"heldUntil"`
		} `json:"sessions"`
	}
	if savid.call(http.MethodGet, "/sessions", nil, &list); len(list.Sessions) != 2 || list.Sessions[0].HeldUntil.Before(l.now()) {
		t.Errorf("sessions %+v", list.Sessions)
	}

	one.ok("cd a && git push origin HEAD:agent/one")
	two.ok("cd a && git push origin HEAD:agent/two")

	// Allowed for the first, which says nothing about the second.
	one.refused("cd a && git push origin HEAD:main", "(a-1)")

	if a := savid.waiting(); a.Session != "sandbox@"+agentIP || a.Machine != agentIP || a.Account != "sandbox" {
		t.Errorf("waiting: %+v", a)
	}

	savid.answer("allow", "1h")
	two.refused("cd a && git push origin HEAD:main", "(a-2)")
	one.ok("cd a && git push origin HEAD:main")

	savid.must(http.MethodPost, "/sessions/sandbox@"+agentIP+"/revoke", nil)
	one.refused("cd a && git fetch", "blocked by a limit on session sandbox@"+agentIP)
	two.ok("cd a && git fetch")
	l.container(thirdIP, login).clone() // the revoked one made room
	one.refused("cd a && git fetch", "blocked by a limit")

	var got struct {
		Machines int `json:"machines"`
	}

	// Leaving the number out means one.
	if savid.call(http.MethodGet, "/accounts/sandbox", nil, &got); got.Machines != 2 {
		t.Errorf("the account has %d machines", got.Machines)
	}

	if code := savid.call(http.MethodPut, "/accounts/sandbox", dict{"session": "12h", "grants": grants()}, nil); code != http.StatusConflict {
		t.Errorf("one machine, with a limit on a session = %d", code)
	}
}
