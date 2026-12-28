package broker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/savid/git-broker/pkg/policy"
)

// EventType says what happened.
type EventType string

// The event types. api/openapi.yaml describes each.
const (
	RequestAllowed    EventType = "request.allowed"
	RequestRefused    EventType = "request.refused"
	RequestFinished   EventType = "request.finished"
	ApprovalRequested EventType = "approval.requested"
	ApprovalAllowed   EventType = "approval.allowed"
	ApprovalRefused   EventType = "approval.refused"
	ApprovalExpired   EventType = "approval.expired"
	ApprovalEnded     EventType = "approval.ended"
	LimitSet          EventType = "limit.set"
	LimitLifted       EventType = "limit.lifted"
	LimitEnded        EventType = "limit.ended"
	SessionOpened     EventType = "session.opened"
	SessionExtended   EventType = "session.extended"
	SessionExpired    EventType = "session.expired"
	SessionRevoked    EventType = "session.revoked"
	TokenIssued       EventType = "token.issued"
	TokenMoved        EventType = "token.moved"
	TokenRevoked      EventType = "token.revoked"
	TokenRefused      EventType = "token.refused"
	AccountCreated    EventType = "account.created"
	AccountChanged    EventType = "account.changed"
	AccountDeleted    EventType = "account.deleted"
	LoginCreated      EventType = "login.created"
	LoginDeleted      EventType = "login.deleted"
	LoginRefused      EventType = "login.refused"
)

// Event is one line of the log. It never holds a secret or a file's contents.
type Event struct {
	ID      int64     `json:"id"`
	At      time.Time `json:"at"`
	Type    EventType `json:"type"`
	Account string    `json:"account,omitempty"`
	Session string    `json:"session,omitempty"`
	Token   string    `json:"token,omitempty"` // its ID, never the token
	Machine string    `json:"machine,omitempty"`
	// By is the management login that did it.
	By string `json:"by,omitempty"`
	// Approval is the one this is about, or that an allowed request needed. A
	// request can need several, with a space between them.
	Approval string `json:"approval,omitempty"`
	Limit    string `json:"limit,omitempty"`
	// Request is the event that allowed the request this one finishes.
	Request int64         `json:"request,omitempty"`
	Needs   []policy.Need `json:"needs,omitempty"`
	// NeedsOmitted is how many more there were than fit in an event.
	NeedsOmitted int `json:"needsOmitted,omitempty"`
	// Grants are an account's, after it was created or changed.
	Grants []policy.Grant `json:"grants,omitempty"`
	Reason string         `json:"reason,omitempty"`
	Status int            `json:"status,omitempty"`
	Until  *time.Time     `json:"until,omitempty"`
}

func (e Event) of(c Client) Event {
	e.Account, e.Session, e.Token, e.Machine = c.Account, c.Session, c.Token, c.Machine

	return e
}

// ending returns t for an event, or nil when there is no end.
func ending(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}

	t = t.UTC().Truncate(time.Millisecond)

	return &t
}

// event adds to the log, inside the change it describes.
func (t *tx) event(ctx context.Context, e Event) (int64, error) {
	e = e.shorten()
	e.ID, e.At = 0, time.Time{}

	data := toJSON(e)

	res, err := t.ExecContext(ctx, "INSERT INTO events (at, type, account, data) VALUES (?, ?, ?, ?)",
		t.now.UnixMilli(), e.Type, e.Account, data)
	if err != nil {
		return 0, fmt.Errorf("event log: %w", err)
	}

	t.logged[e.Account] += int64(len(data)) + rowSize

	return res.LastInsertId()
}

// EventFilter selects events. Empty lists select all.
type EventFilter struct {
	Types    []EventType
	Accounts []string
}

// events returns up to limit events after the one with ID after, oldest first.
func events(ctx context.Context, q querier, after int64, f EventFilter, limit int) ([]Event, error) {
	query := "SELECT id, at, type, data FROM events WHERE id > ?"
	args := []any{after}

	if len(f.Types) > 0 {
		query += " AND type IN (?" + strings.Repeat(", ?", len(f.Types)-1) + ")"
		for _, t := range f.Types {
			args = append(args, t)
		}
	}

	if len(f.Accounts) > 0 {
		query += " AND account IN (?" + strings.Repeat(", ?", len(f.Accounts)-1) + ")"
		for _, a := range f.Accounts {
			args = append(args, a)
		}
	}

	rows, err := q.QueryContext(ctx, query+" ORDER BY id LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	list := []Event{}

	for rows.Next() {
		var (
			e        Event
			id, at   int64
			kind     EventType
			dataJSON string
		)

		if err = rows.Scan(&id, &at, &kind, &dataJSON); err != nil {
			return nil, err
		}

		if err = json.Unmarshal([]byte(dataJSON), &e); err != nil {
			return nil, err
		}

		e.ID, e.At, e.Type = id, fromMillis(at), kind
		list = append(list, e)
	}

	return list, rows.Err()
}

// CheckEvent refuses the ID of an event that has not happened. A reader has
// one if the database was restored from a backup, and would wait in vain. Once
// the log has passed that ID again, nothing tells.
func (b *Broker) CheckEvent(ctx context.Context, after int64) error {
	last, err := b.LastEvent(ctx)
	if err == nil && after > last {
		return fmt.Errorf("%w: the newest event is %d, so the log was restored from a backup: read it again from 0", ErrConflict, last)
	}

	return err
}

// LastEvent returns the ID of the newest event, or 0.
func (b *Broker) LastEvent(ctx context.Context) (int64, error) {
	return lastEvent(ctx, b.read)
}

// lastEvent asks for the last ID that was given out: that event may have been
// removed since.
func lastEvent(ctx context.Context, q querier) (int64, error) {
	var id int64

	err := q.QueryRowContext(ctx, "SELECT coalesce((SELECT seq FROM sqlite_sequence WHERE name = 'events'), 0)").Scan(&id)

	return id, err
}
