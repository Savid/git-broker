package broker_test

import (
	"database/sql"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/savid/git-broker/internal/broker"
	"github.com/savid/git-broker/pkg/policy"
)

var read = []policy.Need{{Action: policy.Read, Repo: repo}}

// several returns a broker whose account may have so many machines.
func several(t *testing.T, machines int) (*broker.Broker, *clock, string) {
	t.Helper()

	c := &clock{now: time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)}
	b := open(t, filepath.Join(t.TempDir(), "db"), c)

	a := account()
	a.Machines = machines

	_, login, err := b.CreateAccount(t.Context(), "savid", a)
	if err != nil {
		t.Fatal(err)
	}

	return b, c, login
}

// change gives the account another number of machines.
func change(t *testing.T, b *broker.Broker, machines int) error {
	t.Helper()

	a := account()
	a.Machines = machines
	_, err := b.UpdateAccount(t.Context(), "savid", a)

	return err
}

// turnedAway wants the login to be refused on a machine, for a reason.
func turnedAway(t *testing.T, b *broker.Broker, login, machine, reason string) {
	t.Helper()

	secret, _, err := b.IssueToken(t.Context(), login, machine, policy.Scope{}, 0)
	if _, ok := errors.AsType[broker.RefusedError](err); !ok || !strings.Contains(err.Error(), reason) || secret != "" {
		t.Errorf("a token for %s: %v, want %q", machine, err, reason)
	}
}

func dead(t *testing.T, b *broker.Broker, c broker.Client) {
	t.Helper()

	if _, d, err := b.Check(t.Context(), c, read); !errors.Is(err, broker.ErrUnauthenticated) {
		t.Errorf("%s still works: %+v, %v", c.Session, d, err)
	}
}

func logged(t *testing.T, b *broker.Broker, kind broker.EventType) []broker.Event {
	t.Helper()

	page, err := b.ReadLog(t.Context(), 0, broker.EventFilter{Types: []broker.EventType{kind}}, 1000)
	if err != nil {
		t.Fatal(err)
	}

	return page.Events
}

func TestOneMachineByDefault(t *testing.T) {
	t.Parallel()

	b, _, first, login := setup(t)
	second := client(t, b, login, "10.0.0.3")

	dead(t, b, first)

	if first.Session != "agent" || second.Session != "agent" {
		t.Errorf("sessions %s and %s", first.Session, second.Session)
	}

	if e := logged(t, b, broker.TokenMoved); len(e) != 1 || e[0].Machine != "10.0.0.3" {
		t.Errorf("logged %+v", e)
	}
}

func TestSeveralMachines(t *testing.T) {
	t.Parallel()

	b, _, login := several(t, 2)
	one, two := client(t, b, login, "10.0.0.2"), client(t, b, login, "10.0.0.3")

	for _, c := range []broker.Client{one, two} {
		if got := verdict(t, b, c, read); got != policy.Allow {
			t.Errorf("%s: verdict %d", c.Session, got)
		}
	}

	if len(logged(t, b, broker.TokenMoved)) > 0 {
		t.Error("one machine pushed the other out")
	}

	// A token works on its own machine only.
	secret, _, err := b.IssueToken(t.Context(), login, one.Machine, policy.Scope{}, 0)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err = b.Authenticate(t.Context(), secret, two.Machine); !errors.Is(err, broker.ErrUnauthenticated) {
		t.Errorf("a token on another machine of the account: %v", err)
	}

	// What one asked for and got is not the other's.
	id := raise(t, b, one, push("x"))
	if other := raise(t, b, two, push("x")); other == id {
		t.Error("two machines share a question")
	}

	if _, err = b.AnswerApproval(t.Context(), "savid", id, broker.Answer{Allow: true, For: time.Hour}); err != nil {
		t.Fatal(err)
	}

	if got := verdict(t, b, one, push("x")); got != policy.Allow {
		t.Errorf("the machine that asked: verdict %d", got)
	}

	if got := verdict(t, b, two, push("x")); got != policy.Ask {
		t.Errorf("another machine with its approval: verdict %d", got)
	}

	// A limit on one leaves the other alone.
	if _, err = b.SetLimit(t.Context(), broker.Limit{On: policy.Target{Kind: policy.OnSession, ID: one.Session}, Only: policy.Scope{Can: []policy.Action{policy.Sign}}}); err != nil {
		t.Fatal(err)
	}

	if a, z := verdict(t, b, one, read), verdict(t, b, two, read); a != policy.Refuse || z != policy.Allow {
		t.Errorf("with a limit on the first: verdicts %d and %d", a, z)
	}

	if _, err = b.RevokeAccount(t.Context(), "savid", "agent", "enough"); err != nil {
		t.Fatal(err)
	}

	dead(t, b, one)
	dead(t, b, two)
	turnedAway(t, b, login, "10.0.0.4", "enough")
}

// One machine too many is refused, however often it tries. It never costs a
// machine at work its place.
func TestNoPlaceLeft(t *testing.T) {
	t.Parallel()

	b, c, login := several(t, 2)
	one, two := client(t, b, login, "10.0.0.2"), client(t, b, login, "10.0.0.3")

	turnedAway(t, b, login, "10.0.0.4", "in use on 2 machines")

	if e := logged(t, b, broker.TokenRefused); len(e) != 1 || e[0].Machine != "10.0.0.4" || e[0].Account != "agent" {
		t.Errorf("logged %+v", e)
	}

	if list, err := b.Sessions(t.Context()); err != nil || len(list) != 2 {
		t.Errorf("a refused machine left a session: %+v, %v", list, err)
	}

	// The first keeps working, with pauses. The second is never seen again.
	for range 3 {
		c.now = c.now.Add(39 * time.Minute)
		one = client(t, b, login, one.Machine)
	}

	turnedAway(t, b, login, "10.0.0.4", "in use on 2 machines")

	c.now = c.now.Add(3 * time.Minute)
	three := client(t, b, login, "10.0.0.4")

	if got := verdict(t, b, one, read); got != policy.Allow {
		t.Errorf("the machine at work: verdict %d", got)
	}

	// Now the second has to wait for a place like any other.
	turnedAway(t, b, login, two.Machine, "in use on 2 machines")

	// Revoking makes room at once.
	if _, err := b.RevokeSession(t.Context(), "savid", three.Session, ""); err != nil {
		t.Fatal(err)
	}

	client(t, b, login, two.Machine)
}

// A revoked machine stays out, also once its session is forgotten.
func TestRevokedMachineStaysOut(t *testing.T) {
	t.Parallel()

	b, c, login := several(t, 3)
	one, two := client(t, b, login, "10.0.0.2"), client(t, b, login, "10.0.0.3")

	limit, err := b.RevokeSession(t.Context(), "savid", one.Session, "odd pushes")
	if err != nil {
		t.Fatal(err)
	}

	dead(t, b, one)
	turnedAway(t, b, login, one.Machine, "odd pushes")

	if got := verdict(t, b, two, read); got != policy.Allow {
		t.Errorf("the other machine: verdict %d", got)
	}

	c.now = c.now.Add(31 * 24 * time.Hour)

	if err = b.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}

	turnedAway(t, b, login, one.Machine, "odd pushes")

	if err = b.LiftLimit(t.Context(), "savid", limit.ID); err != nil {
		t.Fatal(err)
	}

	if e := logged(t, b, broker.LimitLifted); len(e) != 1 || e[0].Account != "agent" {
		t.Errorf("logged %+v", e)
	}

	if got := verdict(t, b, client(t, b, login, one.Machine), read); got != policy.Allow {
		t.Errorf("once the limit was lifted: verdict %d", got)
	}
}

// Each machine's session runs out by itself, and coming back does not renew it.
func TestSessionsOfMachinesRunOut(t *testing.T) {
	t.Parallel()

	b, c, login := several(t, 3)
	client(t, b, login, "10.0.0.2")

	c.now = c.now.Add(11 * time.Hour)
	client(t, b, login, "10.0.0.3")

	c.now = c.now.Add(time.Hour)

	if err := b.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}

	one, two := client(t, b, login, "10.0.0.2"), client(t, b, login, "10.0.0.3")
	if a, z := verdict(t, b, one, read), verdict(t, b, two, read); a != policy.Ask || z != policy.Allow {
		t.Errorf("after 12 hours and after one: verdicts %d and %d", a, z)
	}

	extend := raise(t, b, one, []policy.Need{{Action: policy.Extend}})
	if _, err := b.AnswerApproval(t.Context(), "savid", extend, broker.Answer{Allow: true}); err != nil {
		t.Fatal(err)
	}

	c.now = c.now.Add(11 * time.Hour)

	one, two = client(t, b, login, "10.0.0.2"), client(t, b, login, "10.0.0.3")
	if a, z := verdict(t, b, one, read), verdict(t, b, two, read); a != policy.Allow || z != policy.Ask {
		t.Errorf("after extending the first: verdicts %d and %d", a, z)
	}

	// Machines that never come back do not fill the list for ever.
	c.now = c.now.Add(29 * 24 * time.Hour)
	sessions := func() int {
		if err := b.Sweep(t.Context()); err != nil {
			t.Fatal(err)
		}

		list, err := b.Sessions(t.Context())
		if err != nil {
			t.Fatal(err)
		}

		return len(list)
	}

	if got := sessions(); got != 2 {
		t.Errorf("%d sessions after 29 days", got)
	}

	c.now = c.now.Add(2 * 24 * time.Hour)

	if got := sessions(); got != 0 {
		t.Errorf("%d sessions after 31 days", got)
	}
}

// After a leak, the machines that used the old login keep nobody out.
func TestNewLoginMakesRoom(t *testing.T) {
	t.Parallel()

	b, _, login := several(t, 2)
	thief := client(t, b, login, "10.0.0.8")
	client(t, b, login, "10.0.0.9")

	fresh, err := b.NewLogin(t.Context(), "savid", "agent")
	if err != nil {
		t.Fatal(err)
	}

	dead(t, b, thief)

	if _, _, err = b.IssueToken(t.Context(), login, thief.Machine, policy.Scope{}, 0); !errors.Is(err, broker.ErrUnauthenticated) {
		t.Errorf("the old login: %v", err)
	}

	client(t, b, fresh, "10.0.0.2")
	client(t, b, fresh, "10.0.0.3")
}

func TestChangingMachines(t *testing.T) {
	t.Parallel()

	b, _, single, login := setup(t)

	if _, err := b.AnswerApproval(t.Context(), "savid", raise(t, b, single, push("")), broker.Answer{Allow: true, For: time.Hour}); err != nil {
		t.Fatal(err)
	}

	if err := change(t, b, 2); err != nil {
		t.Fatal(err)
	}

	dead(t, b, single)

	one, two := client(t, b, login, here), client(t, b, login, "10.0.0.3")
	if got := verdict(t, b, one, push("x")); got != policy.Ask {
		t.Errorf("an approval from before: verdict %d", got)
	}

	// More room changes nothing for those that are in.
	if err := change(t, b, 3); err != nil {
		t.Fatal(err)
	}

	if got := verdict(t, b, two, read); got != policy.Allow {
		t.Errorf("with more room: verdict %d", got)
	}

	// Less holds at once.
	if err := change(t, b, 2); err != nil {
		t.Fatal(err)
	}

	dead(t, b, one)
	dead(t, b, two)

	one = client(t, b, login, here)
	if _, err := b.RevokeSession(t.Context(), "savid", one.Session, ""); err != nil {
		t.Fatal(err)
	}

	// A revoked machine does not get in because the account changes.
	if err := change(t, b, 1); !errors.Is(err, broker.ErrConflict) {
		t.Errorf("one machine, with a limit on a session: %v", err)
	}

	turnedAway(t, b, login, here, "revoked")

	for _, bad := range []int{-1, 0, 101} {
		if err := change(t, b, bad); !errors.Is(err, broker.ErrInvalid) {
			t.Errorf("%d machines: %v", bad, err)
		}
	}
}

func TestRevokedSessionBlocksSeveral(t *testing.T) {
	t.Parallel()

	b, _, single, _ := setup(t)

	if _, err := b.RevokeSession(t.Context(), "savid", single.Session, ""); err != nil {
		t.Fatal(err)
	}

	if err := change(t, b, 5); !errors.Is(err, broker.ErrConflict) {
		t.Errorf("several machines, with a limit on the session: %v", err)
	}
}

// A database of version 1 opens with its accounts as they were.
func TestVersion1(t *testing.T) {
	t.Parallel()

	c := &clock{now: time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)}
	path := filepath.Join(t.TempDir(), "db")
	b := open(t, path, c)

	_, login, err := b.CreateAccount(t.Context(), "savid", account())
	if err != nil {
		t.Fatal(err)
	}

	old := client(t, b, login, here)

	if err = b.Close(); err != nil {
		t.Fatal(err)
	}

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = raw.ExecContext(t.Context(), `DROP TABLE pruning; DROP INDEX events_by_time; ALTER TABLE accounts DROP COLUMN machines;
		ALTER TABLE sessions DROP COLUMN held_until; PRAGMA user_version = 1`); err != nil {
		t.Fatal(err)
	}

	_ = raw.Close()

	b = open(t, path, c)

	if a, readErr := b.Account(t.Context(), "agent"); readErr != nil || a.Machines != 1 {
		t.Errorf("account %+v, %v", a, readErr)
	}

	if got := verdict(t, b, old, read); got != policy.Allow {
		t.Errorf("its token: verdict %d", got)
	}

	if client(t, b, login, "10.0.0.3"); !slices.ContainsFunc(logged(t, b, broker.TokenMoved), func(e broker.Event) bool { return e.Machine == "10.0.0.3" }) {
		t.Error("the session did not move")
	}

	if err = change(t, b, 2); err != nil {
		t.Error(err)
	}

	client(t, b, login, here)
	client(t, b, login, "10.0.0.3")
}

// The machines of one account cannot bury what others ask.
func TestQuestionsOfAnAccount(t *testing.T) {
	t.Parallel()

	b, c, login := several(t, 100)
	first := client(t, b, login, "10.0.0.2")
	id := raise(t, b, first, push("first"))
	refused := 0

	for m := range 20 {
		flood := client(t, b, login, "10.0.1."+strconv.Itoa(m))

		for q := range 3 {
			_, err := b.Raise(t.Context(), flood, push(strconv.Itoa(q)), func() broker.Details { return broker.Details{} })
			if _, ok := errors.AsType[broker.RefusedError](err); ok {
				refused++
			} else if err != nil {
				t.Fatal(err)
			}
		}
	}

	if list, err := b.Approvals(t.Context(), broker.Pending, 1000); err != nil || len(list) != 20 || refused != 41 {
		t.Errorf("%d wait and %d were refused, %v", len(list), refused, err)
	}

	// One that waits is still found, and other accounts can ask.
	if again := raise(t, b, first, push("first")); again != id {
		t.Errorf("asked again as %s, not %s", again, id)
	}

	other := account()
	other.Name = "other"

	_, otherLogin, err := b.CreateAccount(t.Context(), "savid", other)
	if err != nil {
		t.Fatal(err)
	}

	raise(t, b, client(t, b, otherLogin, "10.0.0.9"), push("x"))

	// Questions that nobody answered no longer count.
	c.now = c.now.Add(time.Hour)

	raise(t, b, client(t, b, login, "10.0.1.19"), push("later"))
}

// A no is for the machine that asked.
func TestNoIsForOneMachine(t *testing.T) {
	t.Parallel()

	b, _, login := several(t, 2)
	one, two := client(t, b, login, "10.0.0.2"), client(t, b, login, "10.0.0.3")

	if _, err := b.AnswerApproval(t.Context(), "savid", raise(t, b, one, push("x")), broker.Answer{}); err != nil {
		t.Fatal(err)
	}

	if _, err := b.Raise(t.Context(), one, push("x"), func() broker.Details { return broker.Details{} }); err == nil {
		t.Error("asked again after a no")
	}

	raise(t, b, two, push("x"))
}

// A machine that was turned away can be kept out before it gets in.
func TestStoppedAhead(t *testing.T) {
	t.Parallel()

	b, c, login := several(t, 2)
	client(t, b, login, "10.0.0.2")
	client(t, b, login, "10.0.0.3")
	turnedAway(t, b, login, "10.0.0.66", "in use on 2 machines")

	stranger := logged(t, b, broker.TokenRefused)[0].Session
	if _, err := b.RevokeSession(t.Context(), "savid", stranger, "who is this"); err != nil {
		t.Fatal(err)
	}

	narrow := broker.Limit{On: policy.Target{Kind: policy.OnSession, ID: "agent@fd7a::9"}, Only: policy.Scope{Can: []policy.Action{policy.Sign}}}
	if _, err := b.SetLimit(t.Context(), narrow); err != nil {
		t.Fatal(err)
	}

	c.now = c.now.Add(3 * time.Hour)

	turnedAway(t, b, login, "10.0.0.66", "who is this")

	if got := verdict(t, b, client(t, b, login, "fd7a::9"), read); got != policy.Refuse {
		t.Errorf("with a limit set ahead: verdict %d", got)
	}

	// Names that no machine can have are still caught.
	single := account()
	single.Name = "single"

	if _, _, err := b.CreateAccount(t.Context(), "savid", single); err != nil {
		t.Fatal(err)
	}

	for id, want := range map[string]error{
		"agen@10.0.0.66": broker.ErrNotFound, "single@10.0.0.66": broker.ErrNotFound, "agent": broker.ErrNotFound,
		"agent@": broker.ErrInvalid, "agent@FD7A::9": broker.ErrInvalid, "agent@fd7a:0::9": broker.ErrInvalid, "agent@::ffff:10.0.0.66": broker.ErrInvalid,
	} {
		if _, err := b.RevokeSession(t.Context(), "savid", id, ""); !errors.Is(err, want) {
			t.Errorf("revoking %s: %v, want %v", id, err, want)
		}
	}
}

// The owner sees who has a place, and until when, whatever became of the
// session or its token.
func TestWhoHasAPlace(t *testing.T) {
	t.Parallel()

	b, c, login := several(t, 2)
	places := func() map[string]time.Time {
		list, err := b.Sessions(t.Context())
		if err != nil {
			t.Fatal(err)
		}

		out := map[string]time.Time{}

		for _, s := range list {
			if !s.HeldUntil.IsZero() {
				out[s.ID] = s.HeldUntil
			}
		}

		return out
	}

	one := client(t, b, login, "10.0.0.2")
	client(t, b, login, "10.0.0.3")

	want := map[string]time.Time{"agent@10.0.0.2": c.now.Add(2 * time.Hour), "agent@10.0.0.3": c.now.Add(2 * time.Hour)}
	if got := places(); !maps.Equal(got, want) {
		t.Errorf("places %v, want %v", got, want)
	}

	// Without its token it still has the place.
	if err := b.RevokeToken(t.Context(), "savid", one.Token); err != nil {
		t.Fatal(err)
	}

	c.now = c.now.Add(119 * time.Minute)

	if got := places(); !maps.Equal(got, want) {
		t.Errorf("later: places %v, want %v", got, want)
	}

	turnedAway(t, b, login, "10.0.0.4", "in use on 2 machines")

	c.now = c.now.Add(time.Minute)

	if got := places(); len(got) > 0 {
		t.Errorf("after two hours: places %v", got)
	}

	// A session that ran out keeps its place as long as it is used.
	c.now = c.now.Add(11 * time.Hour)
	client(t, b, login, "10.0.0.2")

	if got := places(); len(got) != 1 || !got["agent@10.0.0.2"].Equal(c.now.Add(2*time.Hour)) {
		t.Errorf("after the session ran out: places %v", got)
	}

	if _, err := b.RevokeSession(t.Context(), "savid", "agent@10.0.0.2", ""); err != nil {
		t.Fatal(err)
	}

	if got := places(); len(got) > 0 {
		t.Errorf("after revoking: places %v", got)
	}
}

// A revoked session ends then, not when it would have run out.
func TestRevokedSessionLeavesTheList(t *testing.T) {
	t.Parallel()

	b, c, login := several(t, 2)
	a := account()
	a.Machines, a.Session = 2, 720*time.Hour

	if _, err := b.UpdateAccount(t.Context(), "savid", a); err != nil {
		t.Fatal(err)
	}

	one := client(t, b, login, "10.0.0.2")
	if _, err := b.RevokeSession(t.Context(), "savid", one.Session, "enough"); err != nil {
		t.Fatal(err)
	}

	for _, want := range []int{1, 0} { // after 29 days, and after 30
		c.now = c.now.Add(24 * time.Hour)
		if want == 1 {
			c.now = c.now.Add(28 * 24 * time.Hour)
		}

		if err := b.Sweep(t.Context()); err != nil {
			t.Fatal(err)
		}

		if list, err := b.Sessions(t.Context()); err != nil || len(list) != want {
			t.Errorf("%s after it was revoked: %+v, %v", c.now, list, err)
		}
	}

	turnedAway(t, b, login, "10.0.0.2", "enough")
}

// Two machines that push each other out cannot make tokens and limits without
// end. That does not keep the owner's machine out, and neither does it once the
// login is replaced.
func TestTokensOfTwoMachines(t *testing.T) {
	t.Parallel()

	b, c, _, login := setup(t)
	narrow := policy.Scope{Repos: []string{repo}}
	made := map[string]int{}

	for i := range 400 {
		machine := []string{"10.0.0.8", "10.0.0.9"}[i%2]

		_, _, err := b.IssueToken(t.Context(), login, machine, narrow, 0)
		if _, ok := errors.AsType[broker.RefusedError](err); ok {
			continue
		} else if err != nil {
			t.Fatal(err)
		}

		made[machine]++
	}

	if made["10.0.0.8"] != 100 || made["10.0.0.9"] != 100 {
		t.Errorf("made %v", made)
	}

	// Only the last token still needs its limit.
	if limits, err := b.Limits(t.Context()); err != nil || len(limits) != 1 {
		t.Errorf("%d limits in force, %v", len(limits), err)
	}

	owner := client(t, b, login, here)
	if got := verdict(t, b, owner, read); got != policy.Allow {
		t.Errorf("the owner's machine: verdict %d", got)
	}

	// A machine that has used up its own is refused, and pushes nobody out.
	turnedAway(t, b, login, "10.0.0.8", "already fetched 100 tokens")

	if got := verdict(t, b, owner, read); got != policy.Allow {
		t.Errorf("after the other tried again: verdict %d", got)
	}

	// The copy may have worked from the owner's own address.
	fresh, err := b.NewLogin(t.Context(), "savid", "agent")
	if err != nil {
		t.Fatal(err)
	}

	client(t, b, fresh, "10.0.0.8")

	c.now = c.now.Add(time.Second)

	if err = b.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}

	if ended := len(logged(t, b, broker.LimitEnded)); ended != 200 {
		t.Errorf("%d limits ended", ended)
	}
}

func TestTokensOfSeveralMachines(t *testing.T) {
	t.Parallel()

	b, c, login := several(t, 2)

	for range 100 {
		client(t, b, login, "10.0.0.8")
	}

	turnedAway(t, b, login, "10.0.0.8", "already fetched 100 tokens")
	client(t, b, login, "10.0.0.2")

	c.now = c.now.Add(time.Hour)
	client(t, b, login, "10.0.0.8")
}

func TestLimitOfATokenIsShort(t *testing.T) {
	t.Parallel()

	b, _, _, login := setup(t)

	var long policy.Scope
	for i := range 200 {
		long.Repos = append(long.Repos, "github.com/savid/repo-"+strconv.Itoa(i))
	}

	if _, _, err := b.IssueToken(t.Context(), login, here, long, 0); !errors.Is(err, broker.ErrInvalid) {
		t.Errorf("a token for 200 repos: %v", err)
	}

	long.Repos = long.Repos[:100]

	if _, _, err := b.IssueToken(t.Context(), login, here, long, 0); err != nil {
		t.Errorf("a token for 100 repos: %v", err)
	}
}

// A person's limit on a token ends with it, and only that one.
func TestLimitEndsWithItsToken(t *testing.T) {
	t.Parallel()

	b, _, login := several(t, 2)
	one, two := client(t, b, login, "10.0.0.2"), client(t, b, login, "10.0.0.3")

	for _, id := range []string{one.Token, two.Token} {
		if _, err := b.SetLimit(t.Context(), broker.Limit{On: policy.Target{Kind: policy.OnToken, ID: id}, Stop: true}); err != nil {
			t.Fatal(err)
		}
	}

	if err := b.RevokeToken(t.Context(), "savid", one.Token); err != nil {
		t.Fatal(err)
	}

	dead(t, b, one)

	if limits, err := b.Limits(t.Context()); err != nil || len(limits) != 1 || limits[0].On.ID != two.Token {
		t.Errorf("limits %+v, %v", limits, err)
	}

	if got := verdict(t, b, two, read); got != policy.Refuse {
		t.Errorf("the other token: verdict %d", got)
	}
}
