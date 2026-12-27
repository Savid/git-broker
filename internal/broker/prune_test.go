package broker_test

import (
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/savid/git-broker/internal/broker"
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

func count(p broker.Page, kind broker.EventType) int {
	n := 0

	for _, e := range p.Events {
		if e.Type == kind {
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
	read := []policy.Need{{Action: policy.Read, Repo: repo}}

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
	c.now = c.now.Add(keep)

	prune(t, b)

	if p := readLog(t, b, 0); p.Pruned != 0 || len(p.Events) < len(before.Events) {
		t.Fatalf("removed events that were not old enough: %+v", p)
	}

	last := readLog(t, b, 0).Through
	c.now = c.now.Add(2 * time.Hour)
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

	for range 1200 { // more than one batch
		if err := b.NoteRefusal(t.Context(), broker.Client{Account: "agent"}, nil, "no"); err != nil {
			t.Fatal(err)
		}
	}

	c.now = c.now.Add(25 * time.Hour)

	prune(t, b)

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

// An account that fills the log pushes out requests, its own first, but never
// what the owner did.
func TestPruneBySize(t *testing.T) {
	t.Parallel()

	const size = 100_000

	c := &clock{now: time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)}
	path := filepath.Join(t.TempDir(), "db")

	// What was in the log before it was opened counts too.
	b := openShort(t, path, c, 0, 0)
	if _, _, err := b.CreateAccount(t.Context(), "savid", account()); err != nil {
		t.Fatal(err)
	}

	fill := func(n int) {
		for range n {
			if err := b.NoteRefusal(t.Context(), broker.Client{Account: "agent"}, nil, strings.Repeat("x", 100)); err != nil {
				t.Fatal(err)
			}
		}
	}

	fill(1000)
	prune(t, b)

	if p := readLog(t, b, 0); len(p.Events) != 1001 || p.Pruned != 0 {
		t.Fatalf("without a limit, %d events are left", len(p.Events))
	}

	if err := b.Close(); err != nil {
		t.Fatal(err)
	}

	b = openShort(t, path, c, 0, size)

	for range 2 {
		fill(500)
		prune(t, b)

		p := readLog(t, b, 0)
		if n := count(p, broker.RequestRefused); n < 200 || n > size/250 {
			t.Errorf("%d requests are left", n)
		}

		if count(p, broker.AccountCreated) != 1 {
			t.Error("what the owner did was pushed out")
		}

		if newest := p.Events[len(p.Events)-1].ID; newest != p.Through {
			t.Errorf("the newest event %d is gone, %d is left", p.Through, newest)
		}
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

	if _, err = db.ExecContext(t.Context(), "DROP TABLE pruned"); err != nil {
		t.Fatal(err)
	}

	if err = db.Close(); err != nil {
		t.Fatal(err)
	}

	b := openShort(t, path, c, 24*time.Hour, 0)
	if err = b.NoteRefusal(t.Context(), broker.Client{Account: "agent"}, nil, "no"); err != nil {
		t.Fatal(err)
	}

	c.now = c.now.Add(25 * time.Hour)

	prune(t, b)

	if p := readLog(t, b, 0); len(p.Events) != 0 || p.Pruned != 1 {
		t.Errorf("got %+v", p)
	}
}
