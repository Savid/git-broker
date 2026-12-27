package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// pruneEvery is how often the log is looked at. Between two looks it grows
	// past MaxLog by what a minute adds.
	pruneEvery = time.Minute
	// pruneBatch is how many events one transaction looks at, so that a
	// request never waits long for its turn to write.
	pruneBatch = 500
	// rowSize is about what an event takes besides its data, with the indexes.
	rowSize = 128
)

// prunedTable remembers up to where events have been removed, for readers who
// were away. A build that does not know it can still use the database, so the
// schema's version stays as it is.
const prunedTable = `CREATE TABLE IF NOT EXISTS pruned (
	one     INTEGER PRIMARY KEY CHECK (one = 1),
	through INTEGER NOT NULL -- the newest event that was removed
) STRICT;`

func (b *Broker) keepShort(ctx context.Context) {
	if b.opt.KeepLog <= 0 && b.opt.MaxLog <= 0 {
		return
	}

	ticker := time.NewTicker(pruneEvery)
	defer ticker.Stop()

	for {
		if err := b.Prune(ctx); err != nil && ctx.Err() == nil {
			b.log.ErrorContext(ctx, "could not remove old events", "error", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Prune removes events that are older than KeepLog, and then the oldest others
// until the log is no larger than MaxLog. What still explains something in
// force stays, and so does what the owner did until KeepLog is over: an account
// can fill the log, and must not push that out.
//
// Only one may run at a time.
func (b *Broker) Prune(ctx context.Context) error {
	if err := b.measure(ctx); err != nil {
		return err
	}

	var (
		after       int64
		old, excess int
	)

	for more := true; more; {
		if err := ctx.Err(); err != nil {
			return err
		}

		batch, err := b.prunable(ctx, after)
		if err != nil {
			return err
		}

		if err = b.remove(ctx, batch); err != nil {
			return err
		}

		old, excess, after, more = old+batch.old, excess+len(batch.ids)-batch.old, batch.last, batch.more
	}

	if old > 0 {
		b.log.InfoContext(ctx, "removed old events", "events", old)
	}

	if excess > 0 {
		b.log.WarnContext(ctx, "the log reached its largest size, so newer events were removed than its age asks for; look for an account that makes far too many requests",
			"events", excess, "max_bytes", b.opt.MaxLog)
	}

	return b.pruneApprovals(ctx)
}

// measure adds up what was in the log when the database was opened. What came
// since is counted as it is written.
func (b *Broker) measure(ctx context.Context) error {
	if b.measured || b.opt.MaxLog <= 0 {
		return nil
	}

	var size int64

	if err := b.read.QueryRowContext(ctx, "SELECT coalesce(sum(octet_length(data) + ?), 0) FROM events WHERE id <= ?", rowSize, b.openedAt).Scan(&size); err != nil {
		return err
	}

	b.logSize.Add(size)
	b.measured = true

	return nil
}

// batch is what one transaction removes.
type batch struct {
	ids  []int64
	size int64
	old  int   // how many of them are older than KeepLog
	last int64 // the last event that was looked at
	more bool  // whether events after it may have to go too
}

// prunable looks at the events after the one with ID after.
func (b *Broker) prunable(ctx context.Context, after int64) (batch, error) {
	var out batch

	// One transaction, so that all of it is from the same moment.
	snapshot, err := b.read.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer func() { _ = snapshot.Rollback() }()

	needed, err := readNeeded(ctx, snapshot)
	if err != nil {
		return out, err
	}

	rows, err := snapshot.QueryContext(ctx, "SELECT id, at, type, octet_length(data) + ?, data FROM events WHERE id > ? ORDER BY id LIMIT ?", rowSize, after, pruneBatch)
	if err != nil {
		return out, err
	}
	defer func() { _ = rows.Close() }()

	var cutoff int64
	if b.opt.KeepLog > 0 {
		cutoff = b.opt.Now().Add(-b.opt.KeepLog).UnixMilli()
	}

	seen, tooLarge := 0, func() bool { return b.opt.MaxLog > 0 && b.logSize.Load()-out.size > b.opt.MaxLog }

	for rows.Next() {
		var (
			e        Event
			at, size int64
			kind     EventType
			data     string
		)

		if err = rows.Scan(&out.last, &at, &kind, &size, &data); err != nil {
			return out, err
		}

		if err = json.Unmarshal([]byte(data), &e); err != nil {
			return out, fmt.Errorf("event %d: %w", out.last, err)
		}

		e.Type, e.At = kind, fromMillis(at)
		old := at < cutoff
		seen, out.more = seen+1, old || tooLarge()

		if needed.keeps(e) || !old && (!tooLarge() || byOwner(e)) {
			continue
		}

		out.ids, out.size = append(out.ids, out.last), out.size+size
		if old {
			out.old++
		}
	}

	out.more = out.more && seen == pruneBatch

	return out, rows.Err()
}

func (b *Broker) remove(ctx context.Context, gone batch) error {
	if len(gone.ids) == 0 {
		return nil
	}

	err := b.write(ctx, func(ctx context.Context, t *tx) error {
		if _, err := t.ExecContext(ctx, "DELETE FROM events WHERE id IN (SELECT value FROM json_each(?))", toJSON(gone.ids)); err != nil {
			return err
		}

		_, err := t.ExecContext(ctx, `INSERT INTO pruned (one, through) VALUES (1, ?)
			ON CONFLICT (one) DO UPDATE SET through = max(through, excluded.through)`, gone.ids[len(gone.ids)-1])

		return err
	})
	if err == nil {
		b.logSize.Add(-gone.size)
	}

	return err
}

// pruneApprovals removes approvals that ended longer than KeepLog ago. Nothing
// that runs can still rely on them.
func (b *Broker) pruneApprovals(ctx context.Context) error {
	if b.opt.KeepLog <= 0 {
		return nil
	}

	const ended = "status NOT IN ('pending', 'allowed') AND max(requested_at, expires_at, answered_at, until) < ?"

	cutoff := b.opt.Now().Add(-b.opt.KeepLog).UnixMilli()

	for {
		var due bool
		if err := b.read.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM approvals WHERE "+ended+")", cutoff).Scan(&due); err != nil || !due {
			return err
		}

		if err := b.write(ctx, func(ctx context.Context, t *tx) error {
			_, err := t.ExecContext(ctx, "DELETE FROM approvals WHERE id IN (SELECT id FROM approvals WHERE "+ended+" LIMIT ?)", cutoff, pruneBatch)

			return err
		}); err != nil {
			return err
		}
	}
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
		each(ctx, q, "SELECT id, 0 FROM limits", func(id string, _ int64) { n.limits[limitID+id] = true }),
		each(ctx, q, "SELECT id, 0 FROM approvals WHERE status IN ('pending', 'allowed')", func(id string, _ int64) { n.approvals[approvalID+id] = true }),
		each(ctx, q, "SELECT id, opened_at FROM sessions WHERE state != 'revoked'", func(id string, at int64) { n.sessions[id] = fromMillis(at) }),
	)

	return n, err
}

func each(ctx context.Context, q querier, query string, use func(id string, at int64)) error {
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			id string
			at int64
		)

		if err = rows.Scan(&id, &at); err != nil {
			return err
		}

		use(id, at)
	}

	return rows.Err()
}

// keeps says whether e explains a limit, an approval or a session that is in
// force. A session's requests do not: a busy account has one for years.
func (n needed) keeps(e Event) bool {
	kind, _, _ := strings.Cut(string(e.Type), ".")

	switch kind {
	case "limit":
		return n.limits[e.Limit]
	case "approval":
		return n.approvals[e.Approval]
	case "session":
		opened, ok := n.sessions[e.Session]

		return ok && !e.At.Before(opened)
	}

	return false
}

// byOwner says whether a management login did it, and not an account that
// narrowed its own token or someone who tried a login elsewhere.
func byOwner(e Event) bool {
	return e.By != "" && e.Type != LoginRefused && !strings.HasPrefix(e.By, "account ")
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

	if err = snapshot.QueryRowContext(ctx, "SELECT coalesce((SELECT through FROM pruned), 0)").Scan(&p.Pruned); err != nil {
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
