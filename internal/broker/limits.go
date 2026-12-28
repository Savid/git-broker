package broker

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/savid/git-broker/pkg/policy"
)

// Limit takes access away until it ends or is lifted.
type Limit struct {
	ID        string        `json:"id"`
	On        policy.Target `json:"on"`
	Stop      bool          `json:"stop"`
	Only      policy.Scope  `json:"only"`
	By        string        `json:"by"`
	Why       string        `json:"why"`
	CreatedAt time.Time     `json:"createdAt"`
	Until     time.Time     `json:"until,omitzero"`
}

func (l Limit) policy() policy.Limit {
	return policy.Limit{On: l.On, Stop: l.Stop, Only: l.Only, By: l.By, Why: l.Why, Until: l.Until}
}

func (l Limit) validate() error {
	left := len(l.Only.Repos) + len(l.Only.Can) + len(l.Only.Branches)
	if l.Stop == (left > 0) {
		return fmt.Errorf("%w: a limit has either stop, or something in only", ErrInvalid)
	}

	if err := l.Only.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}

	if (l.On.Kind == policy.OnEveryone) != (l.On.ID == "") {
		return fmt.Errorf("%w: a limit on a token, a session or an account needs its ID", ErrInvalid)
	}

	return nil
}

// Limits lists the limits in force.
func (b *Broker) Limits(ctx context.Context) ([]Limit, error) {
	all, err := readLimits(ctx, b.read)
	if err != nil {
		return nil, err
	}

	now, out := b.opt.Now(), []Limit{}

	for _, l := range all {
		if l.Until.IsZero() || now.Before(l.Until) {
			out = append(out, l)
		}
	}

	return out, nil
}

func readLimits(ctx context.Context, q querier) ([]Limit, error) {
	return queryLimits(ctx, q, "")
}

// limitsOn returns the limits that apply to a client, and none of the others,
// of which a client can make many.
func limitsOn(ctx context.Context, q querier, c Client) ([]Limit, error) {
	return queryLimits(ctx, q, "WHERE on_kind = 'everyone' OR on_kind = 'account' AND on_id = ? OR on_kind = 'session' AND on_id = ? OR on_kind = 'token' AND on_id = ?",
		c.Account, c.Session, c.Token)
}

func queryLimits(ctx context.Context, q querier, where string, args ...any) ([]Limit, error) {
	rows, err := q.QueryContext(ctx, "SELECT id, on_kind, on_id, stop, scope, set_by, why, created_at, until FROM limits "+where+" ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var list []Limit

	for rows.Next() {
		var (
			l             Limit
			id, at, until int64
			scope         string
		)

		if err = rows.Scan(&id, &l.On.Kind, &l.On.ID, &l.Stop, &scope, &l.By, &l.Why, &at, &until); err != nil {
			return nil, err
		}

		if err = strictJSON(scope, &l.Only); err != nil {
			return nil, err
		}

		l.ID, l.CreatedAt, l.Until = showID(limitID, id), fromMillis(at), fromMillis(until)
		list = append(list, l)
	}

	return list, rows.Err()
}

// SetLimit adds a limit. It applies to the next request and to requests that
// are running.
func (b *Broker) SetLimit(ctx context.Context, l Limit) (Limit, error) {
	if err := l.validate(); err != nil {
		return l, err
	}

	err := b.write(ctx, func(ctx context.Context, t *tx) error {
		if !l.Until.IsZero() && !t.now.Before(l.Until) {
			return fmt.Errorf("%w: the limit has already ended", ErrInvalid)
		}

		if err := t.exists(ctx, l.On); err != nil {
			return err
		}

		var err error

		l, err = t.setLimit(ctx, l)

		return err
	})

	return l, err
}

// exists catches a limit on a mistyped name, which would do nothing.
func (t *tx) exists(ctx context.Context, on policy.Target) error {
	var query string

	id := any(on.ID)

	switch on.Kind {
	case policy.OnEveryone:
		return nil
	case policy.OnAccount:
		query = "SELECT 1 FROM accounts WHERE name = ?"
	case policy.OnSession:
		// A machine that was turned away has no session yet, and the log names
		// it. It can be kept out before it gets a place.
		if account, machine, ok := strings.Cut(on.ID, "@"); ok {
			if ip, err := netip.ParseAddr(machine); machine == "" || err == nil && ip.Unmap().String() != machine {
				return fmt.Errorf("%w: write the machine as the log does", ErrInvalid)
			}

			query, id = "SELECT 1 FROM accounts WHERE name = ? AND machines > 1", account
		} else {
			query = "SELECT 1 FROM sessions WHERE id = ?"
		}
	case policy.OnToken:
		n, err := parseID(tokenID, on.ID)
		if err != nil {
			return err
		}

		query, id = "SELECT 1 FROM tokens WHERE id = ?", n
	default:
		return fmt.Errorf("%w: unknown kind of target", ErrInvalid)
	}

	var one int

	return notFound(t.QueryRowContext(ctx, query, id).Scan(&one), on.String())
}

func (t *tx) setLimit(ctx context.Context, l Limit) (Limit, error) {
	res, err := t.ExecContext(ctx, "INSERT INTO limits (on_kind, on_id, stop, scope, set_by, why, created_at, until) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		l.On.Kind, l.On.ID, l.Stop, toJSON(l.Only), l.By, l.Why, t.now.UnixMilli(), millis(l.Until))
	if err != nil {
		return l, err
	}

	id, err := res.LastInsertId()
	if err != nil {
		return l, err
	}

	l.ID, l.CreatedAt, l.Until = showID(limitID, id), fromMillis(t.now.UnixMilli()), fromMillis(millis(l.Until))
	e := t.limitEvent(ctx, LimitSet, l)
	e.By, e.Until = l.By, ending(l.Until)
	_, err = t.event(ctx, e)

	return l, err
}

// LiftLimit removes a limit, which gives access back.
func (b *Broker) LiftLimit(ctx context.Context, by, id string) error {
	return b.write(ctx, func(ctx context.Context, t *tx) error {
		list, err := readLimits(ctx, t)
		if err != nil {
			return err
		}

		for _, l := range list {
			if l.ID == id {
				e := t.limitEvent(ctx, LimitLifted, l)
				e.By = by

				return t.removeLimit(ctx, l, e)
			}
		}

		return fmt.Errorf("limit %s: %w", id, ErrNotFound)
	})
}

func (t *tx) removeLimit(ctx context.Context, l Limit, e Event) error {
	id, err := parseID(limitID, l.ID)
	if err != nil {
		return err
	}

	if _, err = t.ExecContext(ctx, "DELETE FROM limits WHERE id = ?", id); err != nil {
		return err
	}

	_, err = t.event(ctx, e)

	return err
}

// limitEvent names the account a limit touches, so that a subscriber to that
// account sees it.
func (t *tx) limitEvent(ctx context.Context, kind EventType, l Limit) Event {
	e := Event{Type: kind, Limit: l.ID, Reason: "on " + l.On.String()}
	if l.Why != "" {
		e.Reason += ": " + l.Why
	}

	switch l.On.Kind {
	case policy.OnAccount:
		e.Account = l.On.ID
	case policy.OnSession:
		e.Session = l.On.ID
		e.Account, _, _ = strings.Cut(l.On.ID, "@") // the limit can outlive the session
	case policy.OnToken:
		e.Token = l.On.ID
		if id, err := parseID(tokenID, l.On.ID); err == nil {
			_ = t.QueryRowContext(ctx, "SELECT s.id, s.account FROM tokens t JOIN sessions s ON s.id = t.session WHERE t.id = ?", id).Scan(&e.Session, &e.Account)
		}
	case policy.OnEveryone:
	}

	return e
}
