package broker

import (
	"context"
	"time"
)

// Run announces what has run out and keeps the log short, until ctx ends. Decisions do not depend on
// it: they compare times themselves.
func (b *Broker) Run(ctx context.Context) {
	go b.keepShort(ctx)

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		if err := b.Sweep(ctx); err != nil && ctx.Err() == nil {
			b.log.ErrorContext(ctx, "could not close what has ended", "error", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// gone selects the sessions of machines that have not been seen for as long as
// the longest session lasts. Accounts for several machines collect them. What a
// limit says about such a session stays.
const gone = "id != account AND state != 'open' AND max(until, held_until) <= ?1 - 2592000000"

// Sweep closes and logs whatever has run out by now.
func (b *Broker) Sweep(ctx context.Context) error {
	now := b.opt.Now().UnixMilli()

	var due bool

	err := b.read.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM sessions WHERE state = 'open' AND until <= ?1) OR
		EXISTS (SELECT 1 FROM limits WHERE until > 0 AND until <= ?1) OR
		EXISTS (SELECT 1 FROM approvals WHERE status = 'pending' AND expires_at <= ?1 OR status = 'allowed' AND until <= ?1) OR
		EXISTS (SELECT 1 FROM tokens WHERE until <= ?1 - 86400000) OR
		EXISTS (SELECT 1 FROM sessions WHERE `+gone+")", now).Scan(&due)
	if err != nil || !due {
		return err
	}

	return b.write(ctx, func(ctx context.Context, t *tx) error {
		if err = t.sweepSessions(ctx); err != nil {
			return err
		}

		if err = t.sweepLimits(ctx); err != nil {
			return err
		}

		if err = t.sweepApprovals(ctx); err != nil {
			return err
		}

		if _, err = t.ExecContext(ctx, "DELETE FROM sessions WHERE "+gone, now); err != nil {
			return err
		}

		_, err = t.ExecContext(ctx, "DELETE FROM tokens WHERE until <= ?", t.now.Add(-24*time.Hour).UnixMilli())

		return err
	})
}

func (t *tx) sweepSessions(ctx context.Context) error {
	rows, err := t.QueryContext(ctx, "UPDATE sessions SET state = 'expired' WHERE state = 'open' AND until <= ? RETURNING id, account", t.now.UnixMilli())
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	var ended []Client

	for rows.Next() {
		var c Client
		if err = rows.Scan(&c.Session, &c.Account); err != nil {
			return err
		}

		ended = append(ended, c)
	}

	if err = rows.Err(); err != nil {
		return err
	}

	for _, c := range ended {
		if _, err = t.event(ctx, Event{Type: SessionExpired}.of(c)); err != nil {
			return err
		}
	}

	return nil
}

func (t *tx) sweepLimits(ctx context.Context) error {
	limits, err := readLimits(ctx, t)
	if err != nil {
		return err
	}

	for _, l := range limits {
		if !l.Until.IsZero() && !t.now.Before(l.Until) {
			if err = t.removeLimit(ctx, l, t.limitEvent(ctx, LimitEnded, l)); err != nil {
				return err
			}
		}
	}

	return nil
}

func (t *tx) sweepApprovals(ctx context.Context) error {
	now := t.now.UnixMilli()

	list, err := queryApprovals(ctx, t, "WHERE status = 'pending' AND expires_at <= ? OR status = 'allowed' AND until <= ?", now, now)
	if err != nil {
		return err
	}

	for _, a := range list {
		e := Event{Type: ApprovalExpired, Reason: "nobody answered"}
		if a.Status == Allowed {
			e = Event{Type: ApprovalEnded, Reason: "ran out"}
		}

		if err = t.endApproval(ctx, a, Expired, e); err != nil {
			return err
		}
	}

	return nil
}
