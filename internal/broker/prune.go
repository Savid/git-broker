package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// pruneEvery is how often the log is looked at. It is looked at sooner once
	// it takes more than MaxLog, but no more than once in pruneRest.
	pruneEvery = time.Minute
	pruneRest  = time.Second
	// pruneBatch and pruneBytes are what one transaction looks at, so that a
	// request never waits long for its turn to write.
	pruneBatch = 500
	pruneBytes = 4 << 20
	// rowSize is about what a row takes besides its data, with the indexes.
	rowSize = 128
	// pruneSpan is how much of the log goes by its age in one look: the oldest
	// hour that is there. That is far more than comes in between two looks, and
	// yet a clock that is wrong for a while does not cost much of the log.
	pruneSpan = time.Hour
)

// pruningSchema is what pruning adds to schema.sql. A build that does not know
// it can still use the database, so the schema's version stays as it is.
const pruningSchema = `
CREATE TABLE IF NOT EXISTS pruning (
	one     INTEGER PRIMARY KEY CHECK (one = 1),
	through INTEGER NOT NULL -- the newest event that was removed
) STRICT;
INSERT OR IGNORE INTO pruning (one, through) VALUES (1, 0);
CREATE INDEX IF NOT EXISTS events_by_time ON events (at);`

// logSizes is about how many bytes of the log are each account's. Events that
// belong to no account count as one more.
type logSizes struct {
	mu    sync.Mutex
	of    map[string]int64
	total int64
}

func (s *logSizes) add(more map[string]int64) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.of == nil {
		s.of = map[string]int64{}
	}

	for account, size := range more {
		s.of[account] += size
		s.total += size
	}

	return s.total
}

// largest returns the account that takes the most, with the size of its ended
// approvals added, and what all of them take.
func (s *logSizes) largest(approvals map[string]int64) (account string, total int64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	all := maps.Clone(approvals)
	for name, size := range s.of {
		all[name] += size
	}

	var most int64

	for name, size := range all {
		total += size

		if size > most {
			account, most = name, size
		}
	}

	return account, total
}

func (b *Broker) keepShort(ctx context.Context) {
	if b.opt.KeepLog <= 0 && b.opt.MaxLog <= 0 {
		return
	}

	ticker := time.NewTicker(pruneEvery)
	defer ticker.Stop()

	for old := true; ; {
		var err error
		if old {
			err = b.pruneOld(ctx)
		}

		full, largeErr := b.pruneLarge(ctx)
		if err = errors.Join(err, largeErr); err != nil && ctx.Err() == nil {
			b.log.ErrorContext(ctx, "could not remove old events", "error", err)
		}

		// If it is still too large, trying again at the next write would not
		// help.
		wake := b.tooLarge
		if full || err != nil {
			wake = nil
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			old = true
		case <-wake:
			old = false // its pace is what a wrong clock is allowed to cost
		}
	}
}

// Prune removes events and ended approvals that are older than KeepLog, an hour
// of the log at a time. If the rest takes more than MaxLog, it then removes the
// oldest of whichever account takes the most, until a tenth of MaxLog is free:
// an account that fills the log erases its own past before anyone else's.
//
// What explains something in force stays, and so does what the owner did, until
// KeepLog is over. Only one Prune may run at a time.
func (b *Broker) Prune(ctx context.Context) error {
	if err := b.pruneOld(ctx); err != nil {
		return err
	}

	_, err := b.pruneLarge(ctx)

	return err
}

// measure adds up what was in the log when the database was opened. What came
// since is counted as it is written.
func (b *Broker) measure(ctx context.Context) error {
	if b.measured || b.opt.MaxLog <= 0 {
		return nil
	}

	there := map[string]int64{}

	err := each(ctx, b.read, func(account string, size int64) { there[account] = size },
		"SELECT account, sum(octet_length(data) + ?) FROM events WHERE id <= ? GROUP BY account", rowSize, b.openedAt)
	if err != nil {
		return err
	}

	b.sizes.add(there)
	b.measured = true

	return nil
}

func (b *Broker) pruneOld(ctx context.Context) error {
	if b.opt.KeepLog <= 0 {
		return nil
	}

	cutoff := b.opt.Now().Add(-b.opt.KeepLog).UnixMilli()
	end := int64(math.MaxInt64) // of the oldest hour, once that is known

	oldest := func(e Event, _ int64) bool {
		at := e.At.UnixMilli()
		end = min(end, at+pruneSpan.Milliseconds())

		return at < end
	}

	for from := (place{at: math.MinInt64}); from.at < end; {
		found, err := b.look(ctx, oldest,
			"WHERE at < ? AND (at, id) > (?, ?) ORDER BY at, id LIMIT ?", cutoff, from.at, from.id, pruneBatch)
		if err != nil {
			return err
		}

		if found.seen == 0 {
			break
		}

		if err = b.remove(ctx, found); err != nil {
			return err
		}

		from = found.last
	}

	_, err := b.removeApprovals(ctx, "max(requested_at, expires_at, answered_at, until) < ?", min(cutoff, end))

	return err
}

// pruneLarge reports whether the log is still too large. Then the account that
// takes the most has nothing left that may go, and the others keep what they
// have: they are not what fills the log.
func (b *Broker) pruneLarge(ctx context.Context) (full bool, err error) {
	if b.opt.MaxLog <= 0 {
		return false, nil
	}

	if err = b.measure(ctx); err != nil {
		return false, err
	}

	limit, removed, from := b.opt.MaxLog, map[string]int{}, map[string]int64{}

	for {
		approvals, sizeErr := approvalSizes(ctx, b.read)
		if sizeErr != nil {
			return false, sizeErr
		}

		account, total := b.sizes.largest(approvals)
		if total <= limit {
			break
		}

		limit = b.opt.MaxLog / 10 * 9

		seen, gone, last, accountErr := b.pruneAccount(ctx, account, from[account], total-limit)
		if accountErr != nil {
			return false, accountErr
		}

		removed[account] += gone
		from[account] = last

		if seen == 0 && gone == 0 {
			full = total > b.opt.MaxLog

			break
		}
	}

	for account, n := range removed {
		b.log.WarnContext(ctx, "the log reached its largest size, and this account takes the most: see what it is doing",
			"account", account, "removed", n, "max_bytes", b.opt.MaxLog, "still_too_large", full)
	}

	return full, nil
}

// pruneAccount removes some of the account's oldest events, from the one with
// ID after on, and the ended approvals from before them.
func (b *Broker) pruneAccount(ctx context.Context, account string, after, excess int64) (seen, gone int, last int64, err error) {
	events, err := b.look(ctx, func(e Event, before int64) bool {
		return before < excess && !byOwner(e)
	}, "WHERE account = ? AND id > ? ORDER BY id LIMIT ?", account, after, pruneBatch)
	if err != nil {
		return 0, 0, after, err
	}

	if err = b.remove(ctx, events); err != nil {
		return 0, 0, after, err
	}

	// Those of the last two hours still decide whether it may ask again.
	before := b.opt.Now().Add(-askLife - askAgain).UnixMilli()
	if events.seen > 0 {
		before, after = min(before, events.last.at), events.last.id
	}

	gone, err = b.removeApprovals(ctx, "account = ? AND max(requested_at, answered_at, until) < ?", account, before)

	return events.seen, len(events.ids) + gone, after, err
}

// place is where an event is in the log.
type place struct{ at, id int64 }

// batch is what one transaction removes.
type batch struct {
	ids     []int64
	size    map[string]int64
	through int64 // the newest of them
	seen    int
	last    place // the last event that was looked at
}

// look reads the events that a fixed condition selects, and picks those that
// may go: choose is asked about each that explains nothing in force, with the
// size of what was picked before it.
func (b *Broker) look(ctx context.Context, choose func(e Event, before int64) bool, where string, args ...any) (batch, error) {
	// One transaction, so that all of it is from the same moment.
	snapshot, err := b.read.BeginTx(ctx, nil)
	if err != nil {
		return batch{}, err
	}
	defer func() { _ = snapshot.Rollback() }()

	return pick(ctx, snapshot, choose, where, args)
}

func pick(ctx context.Context, q querier, choose func(e Event, before int64) bool, where string, args []any) (batch, error) {
	out := batch{size: map[string]int64{}}

	n, err := readNeeded(ctx, q)
	if err != nil {
		return out, err
	}

	rows, err := q.QueryContext(ctx, "SELECT id, at, type, account, data FROM events "+where, args...)
	if err != nil {
		return out, err
	}
	defer func() { _ = rows.Close() }()

	var picked, read int64

	for read < pruneBytes && rows.Next() {
		var (
			e             Event
			kind          EventType
			account, data string
		)

		if err = rows.Scan(&out.last.id, &out.last.at, &kind, &account, &data); err != nil {
			return out, err
		}

		if err = json.Unmarshal([]byte(data), &e); err != nil {
			return out, fmt.Errorf("event %d: %w", out.last.id, err)
		}

		e.Type, e.At = kind, fromMillis(out.last.at)
		size := int64(len(data)) + rowSize
		out.seen, read = out.seen+1, read+size

		if n.keeps(e) || !choose(e, picked) {
			continue
		}

		out.ids, out.through = append(out.ids, out.last.id), max(out.through, out.last.id)
		out.size[account] -= size
		picked += size
	}

	return out, rows.Err()
}

func (b *Broker) remove(ctx context.Context, gone batch) error {
	if len(gone.ids) == 0 {
		return nil
	}

	return b.write(ctx, func(ctx context.Context, t *tx) error {
		if _, err := t.ExecContext(ctx, "DELETE FROM events WHERE id IN (SELECT value FROM json_each(?))", toJSON(gone.ids)); err != nil {
			return err
		}

		t.logged = gone.size
		_, err := t.ExecContext(ctx, "UPDATE pruning SET through = max(through, ?)", gone.through)

		return err
	})
}

const approvalEnded = "status NOT IN ('pending', 'allowed')"

// removeApprovals removes the ended approvals that match a fixed condition.
func (b *Broker) removeApprovals(ctx context.Context, where string, args ...any) (int, error) {
	which := "SELECT id FROM approvals WHERE " + approvalEnded + " AND " + where + " LIMIT ?"
	args = append(args, pruneBatch)

	for total := 0; ; {
		var due int
		if err := b.read.QueryRowContext(ctx, "SELECT count(*) FROM ("+which+")", args...).Scan(&due); err != nil || due == 0 {
			return total, err
		}

		if err := b.write(ctx, func(ctx context.Context, t *tx) error {
			_, err := t.ExecContext(ctx, "DELETE FROM approvals WHERE id IN ("+which+")", args...)

			return err
		}); err != nil {
			return total, err
		}

		total += due
	}
}

// approvalSizes is about what the ended approvals of each account take. SQLite
// knows the lengths without reading the text.
func approvalSizes(ctx context.Context, q querier) (map[string]int64, error) {
	sizes := map[string]int64{}

	return sizes, each(ctx, q, func(account string, size int64) { sizes[account] = size },
		"SELECT account, sum(octet_length(needs) + octet_length(details) + ?) FROM approvals WHERE "+approvalEnded+" GROUP BY account", rowSize)
}

// needed is what is in force now.
type needed struct {
	limits    map[string]bool
	approvals map[string]bool
	sessions  map[string]time.Time // when each was opened last
}

func readNeeded(ctx context.Context, q querier) (needed, error) {
	n := needed{limits: map[string]bool{}, approvals: map[string]bool{}, sessions: map[string]time.Time{}}

	err := errors.Join(
		each(ctx, q, func(id string, _ int64) { n.limits[limitID+id] = true }, "SELECT id, 0 FROM limits"),
		each(ctx, q, func(id string, _ int64) { n.approvals[approvalID+id] = true }, "SELECT id, 0 FROM approvals WHERE NOT "+approvalEnded),
		each(ctx, q, func(id string, at int64) { n.sessions[id] = fromMillis(at) }, "SELECT id, opened_at FROM sessions WHERE state != 'revoked'"),
	)

	return n, err
}

func each(ctx context.Context, q querier, use func(name string, n int64), query string, args ...any) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			name string
			n    int64
		)

		if err = rows.Scan(&name, &n); err != nil {
			return err
		}

		use(name, n)
	}

	return rows.Err()
}

// keeps says whether e explains a limit, an approval or a session that is in
// force. A session's requests do not: a busy account has one for years. Nor
// does a limit that an account put on its own token: it can make many.
func (n needed) keeps(e Event) bool {
	kind, _, _ := strings.Cut(string(e.Type), ".")

	switch kind {
	case "limit":
		return n.limits[e.Limit] && byOwner(e)
	case "approval":
		return n.approvals[e.Approval]
	case "session":
		opened, ok := n.sessions[e.Session]

		return ok && !e.At.Before(opened)
	}

	return false
}

// byOwner says whether a management login did it of its own accord. Answers do
// not count: an account decides how many there are, if a tool gives them.
func byOwner(e Event) bool {
	if e.Type == LimitSet {
		return !strings.HasPrefix(e.By, "account ")
	}

	return slices.Contains([]EventType{
		AccountCreated, AccountChanged, AccountDeleted, LoginCreated, LoginDeleted, LimitLifted, SessionRevoked, TokenRevoked,
	}, e.Type)
}

// Page is a part of the log.
type Page struct {
	Events []Event
	// Pruned is the newest event that was removed, or 0. Older ones can still
	// be there, if they were kept for longer.
	Pruned int64
	// Through is how far the page has looked: the next one starts there.
	Through int64
}

// ReadLog returns up to limit events after the one with ID after, and how far
// the log has been pruned at that same moment. It holds nothing open, so a slow
// reader cannot hold up a writer.
func (b *Broker) ReadLog(ctx context.Context, after int64, f EventFilter, limit int) (Page, error) {
	p := Page{Through: after}

	snapshot, err := b.read.BeginTx(ctx, nil)
	if err != nil {
		return p, err
	}
	defer func() { _ = snapshot.Rollback() }()

	if err = snapshot.QueryRowContext(ctx, "SELECT through FROM pruning").Scan(&p.Pruned); err != nil {
		return p, err
	}

	if p.Events, err = events(ctx, snapshot, after, f, limit); err != nil {
		return p, err
	}

	if len(p.Events) == limit {
		p.Through = p.Events[limit-1].ID

		return p, nil
	}

	last, err := lastEvent(ctx, snapshot)
	p.Through = max(after, last)

	return p, err
}
