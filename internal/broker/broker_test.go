package broker_test

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/savid/git-broker/internal/broker"
	"github.com/savid/git-broker/pkg/policy"
)

const (
	repo = "github.com/savid/a"
	here = "10.0.0.2"
)

// clock is a time that tests move.
type clock struct{ now time.Time }

func open(t *testing.T, path string, c *clock) *broker.Broker {
	t.Helper()

	b, err := broker.Open(t.Context(), slog.New(slog.DiscardHandler), path, broker.Options{Now: func() time.Time { return c.now }})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = b.Close() })

	return b
}

func account() broker.Account {
	return broker.Account{Name: "agent", Session: 12 * time.Hour, Machines: 1, Grants: []policy.Grant{
		{Repos: []string{repo}, Can: []policy.Action{policy.Read}},
		{Repos: []string{repo}, Can: []policy.Action{policy.Push}, Branches: []string{"main"}, Ask: true},
	}}
}

func push(digest string) []policy.Need {
	return []policy.Need{{Action: policy.Push, Repo: repo, Ref: "main", Digest: digest}}
}

// setup returns a broker with one account and its client.
func setup(t *testing.T) (*broker.Broker, *clock, broker.Client, string) {
	t.Helper()

	c := &clock{now: time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)}
	b := open(t, filepath.Join(t.TempDir(), "db"), c)

	_, login, err := b.CreateAccount(t.Context(), "savid", account())
	if err != nil {
		t.Fatal(err)
	}

	return b, c, client(t, b, login, here), login
}

func client(t *testing.T, b *broker.Broker, login, machine string) broker.Client {
	t.Helper()

	secret, _, err := b.IssueToken(t.Context(), login, machine, policy.Scope{}, 0)
	if err != nil {
		t.Fatal(err)
	}

	c, _, err := b.Authenticate(t.Context(), secret, machine)
	if err != nil {
		t.Fatal(err)
	}

	return c
}

func raise(t *testing.T, b *broker.Broker, c broker.Client, needs []policy.Need) string {
	t.Helper()

	id, err := b.Raise(t.Context(), c, needs, func() broker.Details { return broker.Details{} })
	if err != nil {
		t.Fatal(err)
	}

	return id
}

func verdict(t *testing.T, b *broker.Broker, c broker.Client, needs []policy.Need) policy.Verdict {
	t.Helper()

	_, d, err := b.Check(t.Context(), c, needs)
	if err != nil {
		t.Fatal(err)
	}

	return d.Verdict
}

// A request that arrives slowly is judged when it is complete: its token, and
// a limit that was asked for with it, may have ended since.
func TestTokenEndsBeforeTheDecision(t *testing.T) {
	t.Parallel()

	b, c, _, login := setup(t)

	secret, _, err := b.IssueToken(t.Context(), login, here, policy.Scope{Repos: []string{"github.com/savid/other"}}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	narrow, _, err := b.Authenticate(t.Context(), secret, here)
	if err != nil {
		t.Fatal(err)
	}

	read := []policy.Need{{Action: policy.Read, Repo: repo}}
	if got := verdict(t, b, narrow, read); got != policy.Refuse {
		t.Errorf("a narrowed token got verdict %d", got)
	}

	c.now = c.now.Add(time.Minute)

	if ticket, _, checkErr := b.Check(t.Context(), narrow, read); !errors.Is(checkErr, broker.ErrUnauthenticated) || ticket.Admitted() {
		t.Errorf("after its end: %v, admitted %v", checkErr, ticket.Admitted())
	}
}

func TestTokensEnd(t *testing.T) {
	t.Parallel()

	b, c, _, login := setup(t)

	_, token, err := b.IssueToken(t.Context(), login, here, policy.Scope{}, 48*time.Hour)
	if err != nil || token.Until.After(c.now.Add(time.Hour)) {
		t.Errorf("asked for two days, got until %s, %v", token.Until, err)
	}

	for range 200 {
		if _, _, err = b.IssueToken(t.Context(), login, here, policy.Scope{}, 0); err != nil {
			break
		}
	}

	if _, ok := errors.AsType[broker.RefusedError](err); !ok {
		t.Errorf("200 tokens at once: %v", err)
	}

	c.now = c.now.Add(time.Hour)

	if _, _, err = b.IssueToken(t.Context(), login, here, policy.Scope{}, 0); err != nil {
		t.Errorf("once they ended: %v", err)
	}
}

func TestAnswers(t *testing.T) {
	t.Parallel()

	b, c, agent, _ := setup(t)
	id := raise(t, b, agent, push("x"))

	for _, bad := range []broker.Answer{{Allow: true, For: 24*time.Hour + 1}, {Allow: true, For: -1}, {For: time.Hour}} {
		if _, err := b.AnswerApproval(t.Context(), "savid", id, bad); !errors.Is(err, broker.ErrInvalid) {
			t.Errorf("answer %+v: %v", bad, err)
		}
	}

	// The time counts from the answer, not from the question.
	other := raise(t, b, agent, push("y"))
	c.now = c.now.Add(30 * time.Minute)

	if a, err := b.AnswerApproval(t.Context(), "savid", other, broker.Answer{Allow: true, For: 24 * time.Hour}); err != nil || !a.Until.Equal(c.now.Add(24*time.Hour)) {
		t.Errorf("allowed for a day until %s: %v", a.Until, err)
	}

	// Late, although nothing has closed the question yet.
	c.now = c.now.Add(30 * time.Minute)

	if _, err := b.AnswerApproval(t.Context(), "savid", id, broker.Answer{Allow: true}); !errors.Is(err, broker.ErrConflict) {
		t.Errorf("a late answer: %v", err)
	}
}

// An approval lasts however many come after it.
func TestManyApprovals(t *testing.T) {
	t.Parallel()

	b, _, agent, _ := setup(t)

	if _, err := b.AnswerApproval(t.Context(), "savid", raise(t, b, agent, push("")), broker.Answer{Allow: true, For: 8 * time.Hour}); err != nil {
		t.Fatal(err)
	}

	for i := range 250 {
		other := []policy.Need{{Action: policy.Push, Repo: repo, Ref: "main", Digest: strconv.Itoa(i)}}
		if _, err := b.AnswerApproval(t.Context(), "savid", raise(t, b, agent, other), broker.Answer{Allow: true}); err != nil {
			t.Fatal(err)
		}
	}

	if got := verdict(t, b, agent, push("new")); got != policy.Allow {
		t.Errorf("after 250 more: verdict %d", got)
	}
}

// Whoever copies a login does not get what was approved for its owner.
func TestApprovalsStayOnTheirMachine(t *testing.T) {
	t.Parallel()

	b, _, agent, login := setup(t)

	if _, err := b.AnswerApproval(t.Context(), "savid", raise(t, b, agent, push("")), broker.Answer{Allow: true, For: 8 * time.Hour}); err != nil {
		t.Fatal(err)
	}

	thief := client(t, b, login, "10.0.0.3")
	if got := verdict(t, b, thief, push("x")); got != policy.Ask {
		t.Errorf("on another machine: verdict %d", got)
	}

	if got := verdict(t, b, client(t, b, login, here), push("x")); got != policy.Allow {
		t.Errorf("back on its own: verdict %d", got)
	}
}

// Saying yes to an extension does not bring a revoked session back.
func TestRevokedSessionIsNotExtended(t *testing.T) {
	t.Parallel()

	b, c, _, login := setup(t)
	c.now = c.now.Add(13 * time.Hour)
	agent := client(t, b, login, here)
	id := raise(t, b, agent, []policy.Need{{Action: policy.Extend}})

	if _, err := b.RevokeSession(t.Context(), "savid", agent.Session, ""); err != nil {
		t.Fatal(err)
	}

	if _, err := b.AnswerApproval(t.Context(), "savid", id, broker.Answer{Allow: true}); !errors.Is(err, broker.ErrConflict) {
		t.Errorf("extending it: %v", err)
	}

	if _, _, err := b.Check(t.Context(), agent, push("x")); !errors.Is(err, broker.ErrUnauthenticated) {
		t.Errorf("its token: %v", err)
	}
}

// An account made again under an old name starts from nothing.
func TestAccountMadeAgain(t *testing.T) {
	t.Parallel()

	b, c, agent, _ := setup(t)

	if _, err := b.AnswerApproval(t.Context(), "savid", raise(t, b, agent, push("x")), broker.Answer{}); err != nil {
		t.Fatal(err)
	}

	if err := b.DeleteAccount(t.Context(), "savid", "agent"); err != nil {
		t.Fatal(err)
	}

	c.now = c.now.Add(time.Second)

	_, login, err := b.CreateAccount(t.Context(), "savid", account())
	if err != nil {
		t.Fatal(err)
	}

	raise(t, b, client(t, b, login, here), push("x"))
}

// What happened is logged even if the client has left.
func TestLogOutlivesTheClient(t *testing.T) {
	t.Parallel()

	b, _, agent, _ := setup(t)

	ctx, cancel := context.WithCancel(t.Context())

	ticket, _, err := b.Check(ctx, agent, []policy.Need{{Action: policy.Read, Repo: repo}})
	if err != nil {
		t.Fatal(err)
	}

	cancel()

	if err = b.Finish(ctx, ticket, 200, ""); err != nil {
		t.Error(err)
	}

	if err = b.NoteRefusal(ctx, agent, nil, "no"); err != nil {
		t.Error(err)
	}
}

func TestLogNamesWhatDecided(t *testing.T) {
	t.Parallel()

	b, _, agent, _ := setup(t)
	id := raise(t, b, agent, push("x"))

	if _, err := b.AnswerApproval(t.Context(), "savid", id, broker.Answer{Allow: true, For: time.Hour}); err != nil {
		t.Fatal(err)
	}

	verdict(t, b, agent, push("y"))
	verdict(t, b, agent, []policy.Need{{Action: policy.CI, Repo: repo}})

	page, err := b.ReadLog(t.Context(), 0, broker.EventFilter{Types: []broker.EventType{broker.RequestAllowed, broker.RequestRefused}}, 10)
	if err != nil {
		t.Fatal(err)
	}

	events := page.Events
	if len(events) != 2 || events[0].Approval != id || events[1].Type != broker.RequestRefused || events[1].Reason == "" {
		t.Errorf("logged %+v", events)
	}
}

func TestReopening(t *testing.T) {
	t.Parallel()

	c := &clock{now: time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)}
	path := filepath.Join(t.TempDir(), "db")
	b := open(t, path, c)

	if _, err := b.SetLimit(t.Context(), broker.Limit{On: policy.Target{Kind: policy.OnEveryone}, Stop: true}); err != nil {
		t.Fatal(err)
	}

	if err := b.Close(); err != nil {
		t.Fatal(err)
	}

	b = open(t, path, c)
	if limits, err := b.Limits(t.Context()); err != nil || len(limits) != 1 {
		t.Errorf("a limit after a restart: %+v, %v", limits, err)
	}

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()

	// A newer version may have narrowed a grant in a way this one cannot read.
	if _, _, err = b.CreateAccount(t.Context(), "savid", account()); err != nil {
		t.Fatal(err)
	}

	if _, err = raw.ExecContext(t.Context(), `UPDATE accounts SET grants = '[{"repos":["github.com/savid/a"],"can":["read"],"onlyOnMondays":true}]'`); err != nil {
		t.Fatal(err)
	}

	if a, readErr := b.Account(t.Context(), "agent"); readErr == nil {
		t.Errorf("read a grant it does not understand: %+v", a)
	}

	if _, err = raw.ExecContext(t.Context(), "PRAGMA user_version = 4"); err != nil {
		t.Fatal(err)
	}

	if newer, openErr := broker.Open(t.Context(), slog.New(slog.DiscardHandler), path, broker.Options{}); openErr == nil {
		_ = newer.Close()

		t.Error("opened a database of a newer version")
	}
}

func TestInvalidChange(t *testing.T) {
	t.Parallel()

	b, _, _, _ := setup(t)
	bad := account()
	bad.Grants[1].Branches = nil

	if _, err := b.UpdateAccount(t.Context(), "savid", bad); !errors.Is(err, broker.ErrInvalid) {
		t.Errorf("a push grant without branches: %v", err)
	}

	got, err := b.Account(t.Context(), "agent")
	if err != nil || !slices.Equal(got.Grants[1].Branches, []string{"main"}) {
		t.Errorf("account %+v, %v", got, err)
	}
}

// A name for a token that is almost right limits nothing, so it is refused.
func TestLimitOnAlmostAToken(t *testing.T) {
	t.Parallel()

	b, _, agent, _ := setup(t)

	for _, id := range []string{"t-01", "t-+1", "t-0", "t--1", "T-1", agent.Token + " "} {
		if _, err := b.SetLimit(t.Context(), broker.Limit{On: policy.Target{Kind: policy.OnToken, ID: id}, Stop: true}); !errors.Is(err, broker.ErrNotFound) {
			t.Errorf("a limit on %q: %v", id, err)
		}
	}

	if _, err := b.SetLimit(t.Context(), broker.Limit{On: policy.Target{Kind: policy.OnToken, ID: agent.Token}, Stop: true}); err != nil {
		t.Fatal(err)
	}

	if got := verdict(t, b, agent, push("x")); got != policy.Refuse {
		t.Errorf("a stopped token: verdict %d", got)
	}
}

// What has run out stays that way if the clock is set back.
func TestClockSetBack(t *testing.T) {
	t.Parallel()

	b, c, agent, login := setup(t)

	if _, err := b.AnswerApproval(t.Context(), "savid", raise(t, b, agent, push("")), broker.Answer{Allow: true, For: time.Hour}); err != nil {
		t.Fatal(err)
	}

	start := c.now

	c.now = start.Add(2 * time.Hour)
	if err := b.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}

	c.now = start.Add(time.Minute)
	if got := verdict(t, b, client(t, b, login, here), push("x")); got != policy.Ask {
		t.Errorf("an approval that ran out: verdict %d", got)
	}

	c.now = start.Add(13 * time.Hour)
	if err := b.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}

	c.now = start.Add(time.Minute)

	_, d, err := b.Check(t.Context(), client(t, b, login, here), []policy.Need{{Action: policy.Read, Repo: repo}})
	if err != nil || d.Verdict != policy.Ask || d.Ask[0].Action != policy.Extend {
		t.Errorf("a session that ran out: %+v, %v", d, err)
	}
}

// A question goes with the grant that let it be asked, and with its session.
func TestQuestionNeedsItsGrant(t *testing.T) {
	t.Parallel()

	b, _, agent, _ := setup(t)
	given := raise(t, b, agent, push(""))

	if _, err := b.AnswerApproval(t.Context(), "savid", given, broker.Answer{Allow: true, For: time.Hour}); err != nil {
		t.Fatal(err)
	}

	id := raise(t, b, agent, push("x"))
	less := account()
	less.Grants = less.Grants[:1]

	if _, err := b.UpdateAccount(t.Context(), "savid", less); err != nil {
		t.Fatal(err)
	}

	if _, err := b.AnswerApproval(t.Context(), "savid", id, broker.Answer{Allow: true}); !errors.Is(err, broker.ErrConflict) {
		t.Errorf("a yes to what may not be asked any more: %v", err)
	}

	if got := verdict(t, b, agent, push("x")); got != policy.Allow {
		t.Errorf("an approval given before: verdict %d", got)
	}

	if _, err := b.AnswerApproval(t.Context(), "savid", id, broker.Answer{}); err != nil {
		t.Errorf("a no: %v", err)
	}

	// The session ends while git-broker works out what to show.
	if _, err := b.Raise(t.Context(), agent, push("y"), func() broker.Details {
		if _, revokeErr := b.RevokeSession(t.Context(), "savid", agent.Session, ""); revokeErr != nil {
			t.Error(revokeErr)
		}

		return broker.Details{}
	}); !errors.Is(err, broker.ErrUnauthenticated) {
		t.Errorf("asking after the session was revoked: %v", err)
	}
}

// A session can last for 30 days and not a moment longer. Tokens and approvals
// do not get longer with it.
func TestLongestSession(t *testing.T) {
	t.Parallel()

	const longest = 30 * 24 * time.Hour

	b, c, _, _ := setup(t)
	a := account()
	a.Name = "unwatched"

	a.Session = longest + time.Millisecond
	if _, _, err := b.CreateAccount(t.Context(), "savid", a); !errors.Is(err, broker.ErrInvalid) {
		t.Errorf("a longer session than 30 days: %v", err)
	}

	a.Session = longest

	_, login, err := b.CreateAccount(t.Context(), "savid", a)
	if err != nil {
		t.Fatal(err)
	}

	a.Session++
	if _, err = b.UpdateAccount(t.Context(), "savid", a); !errors.Is(err, broker.ErrInvalid) {
		t.Errorf("changed to more than 30 days: %v", err)
	}

	agent := client(t, b, login, here)
	read := []policy.Need{{Action: policy.Read, Repo: repo}}

	if _, err = b.AnswerApproval(t.Context(), "savid", raise(t, b, agent, push("")), broker.Answer{Allow: true, For: 25 * time.Hour}); !errors.Is(err, broker.ErrInvalid) {
		t.Errorf("an approval for longer than a day: %v", err)
	}

	c.now = c.now.Add(time.Hour)

	if _, _, err = b.Check(t.Context(), agent, read); !errors.Is(err, broker.ErrUnauthenticated) {
		t.Errorf("a token after an hour: %v", err)
	}

	c.now = c.now.Add(longest - time.Hour - time.Millisecond)

	agent = client(t, b, login, here)
	if got := verdict(t, b, agent, read); got != policy.Allow {
		t.Errorf("just before its end: verdict %d", got)
	}

	c.now = c.now.Add(time.Millisecond)

	if got := verdict(t, b, agent, read); got != policy.Ask {
		t.Errorf("at its end: verdict %d", got)
	}

	if got := verdict(t, b, client(t, b, login, here), read); got != policy.Ask {
		t.Errorf("with a new token after its end: verdict %d", got)
	}
}

// Whoever extends a session sees for how long, as the account has it at that
// moment. The question stays the same one meanwhile.
func TestExtensionSaysHowLong(t *testing.T) {
	t.Parallel()

	b, c, agent, login := setup(t)
	extend := []policy.Need{{Action: policy.Extend}}

	if a, err := b.Approval(t.Context(), raise(t, b, agent, push("x"))); err != nil || a.ExtendsBy != "" {
		t.Errorf("a push extends by %q, %v", a.ExtendsBy, err)
	}

	c.now = c.now.Add(12 * time.Hour)
	agent = client(t, b, login, here)
	id := raise(t, b, agent, extend)

	want := func(length string) {
		t.Helper()

		if a, err := b.Approval(t.Context(), id); err != nil || a.ExtendsBy != length {
			t.Errorf("extends by %q, %v, want %s", a.ExtendsBy, err, length)
		}
	}

	want("12h0m0s")

	longer := account()
	longer.Session = 720 * time.Hour

	if _, err := b.UpdateAccount(t.Context(), "savid", longer); err != nil {
		t.Fatal(err)
	}

	want("720h0m0s")

	if again := raise(t, b, agent, extend); again != id {
		t.Errorf("asked again as %s, not %s", again, id)
	}

	if _, err := b.AnswerApproval(t.Context(), "savid", id, broker.Answer{Allow: true}); err != nil {
		t.Fatal(err)
	}

	want("") // nothing waits any more

	page, err := b.ReadLog(t.Context(), 0, broker.EventFilter{Types: []broker.EventType{
		broker.ApprovalRequested, broker.SessionExtended, broker.AccountCreated, broker.AccountChanged,
	}}, 10)
	if err != nil {
		t.Fatal(err)
	}

	var got []string
	for _, e := range page.Events {
		got = append(got, string(e.Type)+" "+e.Reason)
	}

	if log := []string{
		"account.created sessions last 12h0m0s", "approval.requested ", "approval.requested for 12h0m0s",
		"account.changed sessions last 720h0m0s", "session.extended ",
	}; !slices.Equal(got, log) {
		t.Errorf("logged %q", got)
	}

	if end := page.Events[len(page.Events)-1].Until; end == nil || !end.Equal(c.now.Add(720*time.Hour)) {
		t.Errorf("extended until %v", end)
	}
}

// A longer length starts with the next session. Revoking the open one and
// lifting that limit starts it at once, but does not keep a copied login out;
// replacing the login does.
func TestLongerSessionAndCopiedLogin(t *testing.T) {
	t.Parallel()

	b, c, agent, login := setup(t)
	read := []policy.Need{{Action: policy.Read, Repo: repo}}
	until := func() time.Time {
		list, err := b.Sessions(t.Context())
		if err != nil || len(list) != 1 {
			t.Fatalf("sessions %+v, %v", list, err)
		}

		return list[0].Until
	}
	end := until()

	longer := account()
	longer.Session = 720 * time.Hour

	if _, err := b.UpdateAccount(t.Context(), "savid", longer); err != nil {
		t.Fatal(err)
	}

	if got := until(); !got.Equal(end) {
		t.Errorf("the open session now ends %s, not %s", got, end)
	}

	limit, err := b.RevokeSession(t.Context(), "savid", agent.Session, "")
	if err != nil {
		t.Fatal(err)
	}

	if err = b.LiftLimit(t.Context(), "savid", limit.ID); err != nil {
		t.Fatal(err)
	}

	thief := client(t, b, login, "10.0.0.8")
	if got := until(); !got.Equal(c.now.Add(720 * time.Hour)) {
		t.Errorf("the new session ends %s", got)
	}

	if _, err = b.NewLogin(t.Context(), "savid", "agent"); err != nil {
		t.Fatal(err)
	}

	if _, _, err = b.Check(t.Context(), thief, read); !errors.Is(err, broker.ErrUnauthenticated) {
		t.Errorf("a token of the old login: %v", err)
	}

	if _, _, err = b.IssueToken(t.Context(), login, "10.0.0.8", policy.Scope{}, 0); !errors.Is(err, broker.ErrUnauthenticated) {
		t.Errorf("the old login: %v", err)
	}
}

func TestShorterSession(t *testing.T) {
	t.Parallel()

	b, c, agent, _ := setup(t)
	read := []policy.Need{{Action: policy.Read, Repo: repo}}

	change := func(session time.Duration) {
		a := account()
		a.Session = session

		if _, err := b.UpdateAccount(t.Context(), "savid", a); err != nil {
			t.Fatal(err)
		}
	}

	change(10 * time.Minute)
	c.now = c.now.Add(9 * time.Minute)

	if got := verdict(t, b, agent, read); got != policy.Allow {
		t.Errorf("before its new end: verdict %d", got)
	}

	c.now = c.now.Add(time.Minute)
	change(12 * time.Hour) // a longer one does not bring it back

	if got := verdict(t, b, agent, read); got != policy.Ask {
		t.Errorf("after its new end: verdict %d", got)
	}
}
