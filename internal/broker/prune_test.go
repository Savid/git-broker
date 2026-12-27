package broker_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/savid/git-broker/internal/broker"
	"github.com/savid/git-broker/internal/changes"
	"github.com/savid/git-broker/pkg/policy"
)

func openShort(t *testing.T, path string, c *clock, keep time.Duration, size int64) *broker.Broker {
	t.Helper()

	b, err := broker.Open(t.Context(), slog.New(slog.DiscardHandler), path, broker.Options{Now: func() time.Time { return c.now }, KeepLog: keep, MaxLog: size})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = b.Close() })

	return b
}

func readLog(t *testing.T, b *broker.Broker, after int64) broker.Page {
	t.Helper()

	p, err := b.ReadLog(t.Context(), after, broker.EventFilter{}, 1_000_000)
	if err != nil {
		t.Fatal(err)
	}

	return p
}

// count counts the events of a type, or with a reason.
func count(p broker.Page, what broker.EventType) int {
	n := 0

	for _, e := range p.Events {
		if e.Type == what || e.Reason == string(what) {
			n++
		}
	}

	return n
}

func prune(t *testing.T, b *broker.Broker) {
	t.Helper()

	if err := errors.Join(b.Sweep(t.Context()), b.Prune(t.Context())); err != nil {
		t.Fatal(err)
	}
}

// pass moves the clock as it moves while git-broker runs.
func pass(t *testing.T, b *broker.Broker, c *clock, d time.Duration) {
	t.Helper()

	for ; d > 0; d -= 12 * time.Hour {
		c.now = c.now.Add(min(d, 12*time.Hour))

		prune(t, b)
	}
}

func refuse(t *testing.T, b *broker.Broker, account string, n int, reason string) {
	t.Helper()

	for range n {
		if err := b.NoteRefusal(t.Context(), broker.Client{Account: account}, nil, reason); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPruneByAge(t *testing.T) {
	t.Parallel()

	const keep = 48 * time.Hour

	c := &clock{now: time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)}
	b := openShort(t, filepath.Join(t.TempDir(), "db"), c, keep, 0)

	_, login, err := b.CreateAccount(t.Context(), "savid", account())
	if err != nil {
		t.Fatal(err)
	}

	agent := client(t, b, login, here)

	for _, l := range []broker.Limit{
		{On: policy.Target{Kind: policy.OnEveryone}, Only: policy.Scope{Repos: []string{repo}}, By: "savid"},
		{On: policy.Target{Kind: policy.OnEveryone}, Only: policy.Scope{Repos: []string{repo}}, By: "savid", Until: c.now.Add(time.Hour)},
	} {
		if _, err = b.SetLimit(t.Context(), l); err != nil {
			t.Fatal(err)
		}
	}

	verdict(t, b, agent, read)
	answered := raise(t, b, agent, push("x"))

	// Just inside the time to keep them, everything is there.
	before := readLog(t, b, 0)

	pass(t, b, c, keep)

	if p := readLog(t, b, 0); p.Pruned != 0 || len(p.Events) < len(before.Events) {
		t.Fatalf("removed events that were not old enough: %+v", p)
	}

	last := readLog(t, b, 0).Through

	pass(t, b, c, 2*time.Hour)

	fresh := client(t, b, login, here)
	waiting := raise(t, b, fresh, []policy.Need{{Action: policy.Extend, Digest: "x"}})

	prune(t, b)

	p := readLog(t, b, 0)
	if count(p, broker.RequestAllowed) != 0 || count(p, broker.AccountCreated) != 0 {
		t.Errorf("old events are still there: %+v", p.Events)
	}

	// The limit in force and the session are explained, and what is new stays.
	if count(p, broker.LimitSet) != 1 || count(p, broker.SessionOpened) != 1 || count(p, broker.TokenIssued) != 1 || count(p, broker.ApprovalRequested) != 1 {
		t.Errorf("events that are needed are gone: %+v", p.Events)
	}

	if p.Pruned == 0 || p.Pruned > last {
		t.Errorf("pruned up to %d, and the last old event was %d", p.Pruned, last)
	}

	if _, err = b.Approval(t.Context(), answered); !errors.Is(err, broker.ErrNotFound) {
		t.Errorf("an old approval: %v", err)
	}

	if _, err = b.Approval(t.Context(), waiting); err != nil {
		t.Errorf("a waiting approval: %v", err)
	}
}

// IDs keep rising once the newest events are gone too, so nobody takes the log
// for one that was restored from a backup.
func TestPruneKeepsIDs(t *testing.T) {
	t.Parallel()

	c := &clock{now: time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)}
	path := filepath.Join(t.TempDir(), "db")
	b := openShort(t, path, c, 24*time.Hour, 0)

	refuse(t, b, "agent", 1200, "no") // more than one batch
	pass(t, b, c, 25*time.Hour)

	if p := readLog(t, b, 0); len(p.Events) != 0 || p.Pruned != 1200 || p.Through != 1200 {
		t.Fatalf("%d events left, pruned up to %d, read to %d", len(p.Events), p.Pruned, p.Through)
	}

	if err := b.Close(); err != nil {
		t.Fatal(err)
	}

	b = openShort(t, path, c, 24*time.Hour, 0)

	if err := b.CheckEvent(t.Context(), 1200); err != nil {
		t.Errorf("a reader that saw everything: %v", err)
	}

	if err := b.CheckEvent(t.Context(), 1201); !errors.Is(err, broker.ErrConflict) {
		t.Errorf("a reader from before a restore: %v", err)
	}

	if err := b.NoteRefusal(t.Context(), broker.Client{Account: "agent"}, nil, "no"); err != nil {
		t.Fatal(err)
	}

	if p := readLog(t, b, 1200); len(p.Events) != 1 || p.Events[0].ID != 1201 {
		t.Errorf("the next event is %+v", p.Events)
	}
}

// An account that fills the log erases its own past, and neither what others
// did nor what the owner did to it.
func TestPruneBySize(t *testing.T) {
	t.Parallel()

	const size = 200_000

	c := &clock{now: time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)}
	path := filepath.Join(t.TempDir(), "db")

	// What was in the log before it was opened counts too.
	b := openShort(t, path, c, 0, 0)

	_, login, err := b.CreateAccount(t.Context(), "savid", account())
	if err != nil {
		t.Fatal(err)
	}

	agent := client(t, b, login, here)
	id := raise(t, b, agent, push("x"))

	// A tool that answers must not make events that nothing removes.
	if _, err = b.AnswerApproval(t.Context(), "tool", id, broker.Answer{}); err != nil {
		t.Fatal(err)
	}

	refuse(t, b, "other", 50, "evidence")
	refuse(t, b, "agent", 1000, strings.Repeat("x", 100))
	prune(t, b)

	if p := readLog(t, b, 0); count(p, broker.RequestRefused) != 1050 || p.Pruned != 0 {
		t.Fatalf("without a limit, up to %d was removed", p.Pruned)
	}

	if err = b.Close(); err != nil {
		t.Fatal(err)
	}

	b = openShort(t, path, c, 0, size)

	for range 2 {
		refuse(t, b, "agent", 500, strings.Repeat("x", 100))
		prune(t, b)

		p := readLog(t, b, 0)

		if others := slices.DeleteFunc(slices.Clone(p.Events), func(e broker.Event) bool { return e.Account != "other" }); len(others) != 50 {
			t.Errorf("%d of the other account's 50 events are left", len(others))
		}

		if n := count(p, broker.RequestRefused); n < 400 || n > size/250 {
			t.Errorf("%d requests are left", n)
		}

		if count(p, broker.AccountCreated) != 1 || count(p, broker.SessionOpened) != 1 || count(p, broker.ApprovalRefused) != 0 {
			t.Errorf("what is left starts with %+v", p.Events[:5])
		}

		if newest := p.Events[len(p.Events)-1].ID; newest != p.Through {
			t.Errorf("the newest event %d is gone, %d is left", p.Through, newest)
		}
	}
}

// Approvals count towards the size, but one that decides whether the same may
// be asked again stays.
func TestPruneApprovalsBySize(t *testing.T) {
	t.Parallel()

	c := &clock{now: time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)}
	b := openShort(t, filepath.Join(t.TempDir(), "db"), c, 0, 100_000)

	_, login, err := b.CreateAccount(t.Context(), "savid", account())
	if err != nil {
		t.Fatal(err)
	}

	agent := client(t, b, login, here)

	ask := func(n int) string {
		var id string

		for i := range n {
			needs := push(strconv.Itoa(i))
			needs[0].Detail = strings.Repeat("d", 2000)
			id = raise(t, b, agent, needs)

			if _, err = b.AnswerApproval(t.Context(), "tool", id, broker.Answer{}); err != nil {
				t.Fatal(err)
			}
		}

		return id
	}

	old := ask(100)

	prune(t, b)

	if _, err = b.Approval(t.Context(), old); err != nil {
		t.Errorf("one that was answered just now: %v", err)
	}

	c.now = c.now.Add(3 * time.Hour)
	agent = client(t, b, login, here)
	recent := ask(10)

	prune(t, b)

	if _, err = b.Approval(t.Context(), old); !errors.Is(err, broker.ErrNotFound) {
		t.Errorf("an old one: %v", err)
	}

	if _, err = b.Approval(t.Context(), recent); err != nil {
		t.Errorf("a recent one: %v", err)
	}
}

// A write that passes the limit does not wait for the next look.
func TestPruneSoon(t *testing.T) {
	t.Parallel()

	c := &clock{now: time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)}
	b := openShort(t, filepath.Join(t.TempDir(), "db"), c, 0, 50_000)

	go b.Run(t.Context())

	time.Sleep(1500 * time.Millisecond) // past the first look, and the rest after it
	refuse(t, b, "agent", 1000, "no")

	for range 200 {
		if readLog(t, b, 0).Pruned > 0 {
			return
		}

		time.Sleep(50 * time.Millisecond)
	}

	t.Error("nothing was removed for ten seconds")
}

// A clock that is wrong for a while costs an hour of the log with each look, and
// an event from the future does not stop the others from being removed.
func TestPruneWithWrongClock(t *testing.T) {
	t.Parallel()

	const year = 365 * 24 * time.Hour

	c := &clock{now: time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)}
	b := openShort(t, filepath.Join(t.TempDir(), "db"), c, 200*time.Hour, 0)

	for range 100 {
		refuse(t, b, "agent", 6, "old") // more than one batch in all
		c.now = c.now.Add(time.Hour)
	}

	c.now = c.now.Add(year)
	refuse(t, b, "agent", 600, "in the future")

	for range 3 {
		prune(t, b)
	}

	left := func() (old, future int) {
		p := readLog(t, b, 0)

		return len(p.Events) - count(p, "in the future"), count(p, "in the future")
	}

	if old, future := left(); old != 97*6 || future != 600 {
		t.Errorf("after three looks, %d old events and %d from the future are left", old, future)
	}

	// Put right, what is not old stays, and what is goes as before.
	c.now = c.now.Add(-year)

	prune(t, b)

	if old, _ := left(); old != 97*6 {
		t.Errorf("%d old events are left once the clock is right", old)
	}

	c.now = c.now.Add(150 * time.Hour)

	for range 100 {
		prune(t, b)
	}

	if old, future := left(); old != 50*6 || future != 600 {
		t.Errorf("later, %d old events and %d from the future are left", old, future)
	}
}

// An account whose approvals fill the log, and may not go yet, does not make
// room at the cost of the others.
func TestPruneOnlyTheLargest(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	c := &clock{now: time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)}

	b, err := broker.Open(t.Context(), slog.New(slog.NewTextHandler(&out, nil)), filepath.Join(t.TempDir(), "db"),
		broker.Options{Now: func() time.Time { return c.now }, MaxLog: 100_000})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = b.Close() })

	_, login, err := b.CreateAccount(t.Context(), "savid", account())
	if err != nil {
		t.Fatal(err)
	}

	agent := client(t, b, login, here)

	refuse(t, b, "other", 100, "evidence")

	for i := range 100 {
		needs := push(strconv.Itoa(i))
		needs[0].Detail = strings.Repeat("d", 60_000)

		if _, err = b.AnswerApproval(t.Context(), "tool", raise(t, b, agent, needs), broker.Answer{}); err != nil {
			t.Fatal(err)
		}
	}

	prune(t, b)

	if n := count(readLog(t, b, 0), "evidence"); n != 100 {
		t.Errorf("%d of the other account's 100 events are left", n)
	}

	if text := out.String(); !strings.Contains(text, "account=agent") || !strings.Contains(text, "still_too_large=true") || strings.Contains(text, "account=other") {
		t.Errorf("the daemon's log says:\n%s", text)
	}

	// Three hours later they may go.
	c.now = c.now.Add(3 * time.Hour)
	out.Reset()

	prune(t, b)

	if n := count(readLog(t, b, 0), "evidence"); n != 100 || strings.Contains(out.String(), "still_too_large=true") {
		t.Errorf("later, %d of the other account's events are left, and the log says:\n%s", n, &out)
	}
}

// stored is how large v is as JSON.
func stored(t *testing.T, v any) int {
	t.Helper()

	text, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	return len(text)
}

// What a client sends cannot make an event large, or an approval, and the log
// says what is missing.
func TestLargeNames(t *testing.T) {
	t.Parallel()

	b, _, agent, _ := setup(t)

	long := make([]policy.Need, 100)
	for i := range long {
		long[i] = policy.Need{Action: policy.Push, Repo: repo, Ref: "main", Detail: strings.Repeat("<", 60_000), Digest: strconv.Itoa(i)}
	}

	if err := b.NoteRefusal(t.Context(), agent, long, strings.Repeat("\x01", 60_000)); err != nil {
		t.Fatal(err)
	}

	page := readLog(t, b, 0)
	e := page.Events[len(page.Events)-1]

	if size := stored(t, e); size > 10_000 || len(e.Needs) == 0 || len(e.Needs)+e.NeedsOmitted != 100 || !strings.HasSuffix(e.Needs[0].Detail, "<[cut]") {
		t.Errorf("an event of %d bytes, %d needs and %d omitted", size, len(e.Needs), e.NeedsOmitted)
	}

	files := make([]changes.File, 1000)
	for i := range files {
		files[i].Path = strconv.Itoa(i) + strings.Repeat("\x01", 1000)
	}

	id, err := b.Raise(t.Context(), agent, long[:20], func() broker.Details {
		d := broker.Details{Note: "careful", Request: &broker.APIRequest{Method: "POST", Path: "/x", Body: "body"}}
		for range 20 {
			d.Changes = append(d.Changes, changes.Change{Ref: "x", NewCommit: "c", Files: files})
		}

		d.Changes = append(d.Changes, changes.Change{Ref: "main", Files: []changes.File{{Path: "important"}}})

		return d
	})
	if err != nil {
		t.Fatal(err)
	}

	a, err := b.Approval(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}

	last := a.Changes[len(a.Changes)-1]
	if size := stored(t, a.Details); size > 200_000 || len(last.Files) != 1 || len(a.Changes[0].Files) == 0 || !strings.Contains(a.Note, "careful; the lists of files leave out 19") {
		t.Errorf("an approval of %d bytes says %q and shows %d files of the last branch", size, a.Note, len(last.Files))
	}

	if size := stored(t, a.Needs); size > 50_000 || len(a.Needs) != 20 {
		t.Errorf("whoever answers sees %d of 20 needs, in %d bytes", len(a.Needs), size)
	}

	if err = b.RevokeApproval(t.Context(), "savid", id); err != nil {
		t.Fatal(err)
	}

	if a, err = b.Approval(t.Context(), id); err != nil || a.Changes[0].NewCommit != "c" || len(a.Changes[0].Files) != 0 || a.Request.Path != "/x" || a.Request.Body != "" {
		t.Errorf("after it ended: %+v, %v", a.Request, err)
	}
}

// Whoever writes meanwhile waits for one batch at most.
func TestPruneWhileWriting(t *testing.T) {
	t.Parallel()

	c := &clock{now: time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)}
	b := openShort(t, filepath.Join(t.TempDir(), "db"), c, 0, 20_000)

	note := func() {
		if err := b.NoteRefusal(t.Context(), broker.Client{Account: "agent"}, nil, "no"); err != nil {
			t.Error(err)
		}
	}

	for range 3000 {
		note()
	}

	done := make(chan error, 1)
	go func() { done <- b.Prune(t.Context()) }()

	for range 200 {
		note()
	}

	if err := <-done; err != nil {
		t.Fatal(err)
	}

	p := readLog(t, b, readLog(t, b, 0).Pruned)
	if !slices.IsSortedFunc(p.Events, func(a, b broker.Event) int { return int(a.ID - b.ID) }) || p.Through != 3200 {
		t.Errorf("read to %d", p.Through)
	}

	for i := 1; i < len(p.Events); i++ {
		if p.Events[i].ID != p.Events[i-1].ID+1 {
			t.Fatalf("a gap after %d, past what was pruned", p.Events[i-1].ID)
		}
	}
}

// A database from before events were removed gets what it lacks.
func TestPruneOldDatabase(t *testing.T) {
	t.Parallel()

	c := &clock{now: time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)}
	path := filepath.Join(t.TempDir(), "db")

	if err := openShort(t, path, c, 0, 0).Close(); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = db.ExecContext(t.Context(), "DROP TABLE pruning; DROP INDEX events_by_time; PRAGMA user_version = 2"); err != nil {
		t.Fatal(err)
	}

	if err = db.Close(); err != nil {
		t.Fatal(err)
	}

	b := openShort(t, path, c, 24*time.Hour, 0)
	if err = b.NoteRefusal(t.Context(), broker.Client{Account: "agent"}, nil, "no"); err != nil {
		t.Fatal(err)
	}

	pass(t, b, c, 25*time.Hour)

	if p := readLog(t, b, 0); len(p.Events) != 0 || p.Pruned != 1 {
		t.Errorf("got %+v", p)
	}
}

// The machines of an account count as one. What explains the session or the limit
// of each stays, also of one that was stopped before it had a session.
func TestPruneSeveralMachines(t *testing.T) {
	t.Parallel()

	const size = 200_000

	c := &clock{now: time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)}
	b := openShort(t, filepath.Join(t.TempDir(), "db"), c, 0, size)

	a := account()
	a.Machines = 3

	_, login, err := b.CreateAccount(t.Context(), "savid", a)
	if err != nil {
		t.Fatal(err)
	}

	machines := []broker.Client{client(t, b, login, here), client(t, b, login, "10.0.0.3")}

	for _, id := range []string{machines[1].Session, "agent@10.0.0.4"} {
		if _, err = b.SetLimit(t.Context(), broker.Limit{On: policy.Target{Kind: policy.OnSession, ID: id}, Only: policy.Scope{Can: []policy.Action{policy.Read}}, By: "savid"}); err != nil {
			t.Fatal(err)
		}
	}

	refuse(t, b, "other", 300, "evidence") // more than either machine alone

	for range 250 {
		for _, m := range machines {
			if err = b.NoteRefusal(t.Context(), m, nil, strings.Repeat("x", 100)); err != nil {
				t.Fatal(err)
			}
		}
	}

	prune(t, b)

	p := readLog(t, b, 0)
	if n := count(p, "evidence"); n != 300 {
		t.Errorf("%d of the other account's 300 events are left", n)
	}

	if n := count(p, broker.RequestRefused) - 300; n < 50 || n > 450 {
		t.Errorf("%d of the account's 500 requests are left", n)
	}

	if count(p, broker.SessionOpened) != 2 || count(p, broker.LimitSet) != 2 || count(p, broker.TokenIssued) != 0 {
		t.Errorf("what is left starts with %+v", p.Events[:5])
	}
}

// Whoever picks the names cannot use a long one, or their order, to keep a short
// one from being seen.
func TestLongNamesHideNothing(t *testing.T) {
	t.Parallel()

	b, _, agent, _ := setup(t)
	needs, files := []policy.Need{}, []changes.File{{Path: "!" + strings.Repeat("<", 22_000)}}

	for i := range 19 {
		needs = append(needs, policy.Need{Action: policy.Push, Repo: repo, Ref: "main", Detail: strings.Repeat("x", 500), Digest: strconv.Itoa(i)})
	}

	for i := range 500 {
		files = append(files, changes.File{Path: strconv.Itoa(i) + strings.Repeat("y", 900)})
	}

	needs = append(needs, policy.Need{Action: policy.Push, Repo: repo, Ref: "main", Detail: "to main", Digest: "x"})
	files = append(files, changes.File{Path: ".github/workflows/evil.yml"})

	id, err := b.Raise(t.Context(), agent, needs, func() broker.Details {
		return broker.Details{
			Changes: []changes.Change{{Ref: "main", Files: files}, {Ref: "x", Files: files[:1]}},
			Request: &broker.APIRequest{Method: "PUT", Path: strings.Repeat("p", 900_000)},
		}
	})
	if err != nil {
		t.Fatal(err)
	}

	a, err := b.Approval(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}

	shown := a.Changes[0].Files
	if shown[len(shown)-1].Path != ".github/workflows/evil.yml" || !strings.Contains(a.Note, fmt.Sprintf("leave out %d changed files", 502-len(shown))) {
		t.Errorf("%d files are shown, the last is %.40s, and the note says %q", len(shown), shown[len(shown)-1].Path, a.Note)
	}

	if one := a.Changes[1].Files; len(one) != 1 || !strings.HasSuffix(one[0].Path, "<[cut]") || len(a.Request.Path) > 5000 {
		t.Errorf("a long name alone: %d files are shown, and a path of %d bytes", len(one), len(a.Request.Path))
	}

	page := readLog(t, b, 0)

	e := page.Events[len(page.Events)-1]
	if e.Type != broker.ApprovalRequested || e.NeedsOmitted == 0 || e.Needs[len(e.Needs)-1].Detail != "to main" {
		t.Errorf("the event leaves out %d needs and ends with %+v", e.NeedsOmitted, e.Needs[len(e.Needs)-1])
	}

	needs[0].Ref = strings.Repeat("r", 60_000)
	if _, err = b.Raise(t.Context(), agent, needs, func() broker.Details { return broker.Details{} }); !errors.As(err, &broker.RefusedError{}) {
		t.Errorf("a branch with a name of 60 KB: %v", err)
	}
}
