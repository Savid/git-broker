package broker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Right is what a management login may do.
type Right string

// The rights of a management login. No right includes another.
const (
	// ReadEvents reads the log and its live stream, and nothing else.
	ReadEvents Right = "events"
	// SetLimits adds limits. It cannot lift one, so a watchdog that breaks
	// can only take access away.
	SetLimits Right = "limits"
	// Approve reads waiting requests, with their changes, and answers them.
	Approve Right = "approve"
	// Manage changes accounts, lifts limits and revokes access.
	Manage Right = "manage"
)

// Rights lists every right.
var Rights = []Right{ReadEvents, SetLimits, Approve, Manage}

// Login is a management login: a tool, not a service account.
type Login struct {
	Name   string
	Rights []Right
	// Machine is the only one it works from.
	Machine   string
	CreatedAt time.Time
}

// AddLogin creates a management login and returns its secret, which is not
// kept. Only git-brokerd's command line calls this, on git-broker's own host.
func (b *Broker) AddLogin(ctx context.Context, l Login) (string, error) {
	if err := checkName(l.Name); err != nil {
		return "", err
	}

	if len(l.Rights) == 0 || slices.ContainsFunc(l.Rights, func(r Right) bool { return !slices.Contains(Rights, r) }) {
		return "", fmt.Errorf("%w: rights are %s", ErrInvalid, joined(Rights))
	}

	if l.Machine == "" {
		return "", fmt.Errorf("%w: a login works from one machine", ErrInvalid)
	}

	secret, hash := newSecret("gbm_")

	return secret, b.write(ctx, func(ctx context.Context, t *tx) error {
		var one int
		if err := t.QueryRowContext(ctx, "SELECT 1 FROM logins WHERE name = ?", l.Name).Scan(&one); !errors.Is(err, sql.ErrNoRows) {
			return errors.Join(fmt.Errorf("%w: login %s exists", ErrConflict, l.Name), err)
		}

		if _, err := t.ExecContext(ctx, "INSERT INTO logins (name, hash, rights, machine, created_at) VALUES (?, ?, ?, ?, ?)",
			l.Name, hash, toJSON(l.Rights), l.Machine, t.now.UnixMilli()); err != nil {
			return err
		}

		_, err := t.event(ctx, Event{Type: LoginCreated, By: l.Name, Machine: l.Machine, Reason: "may use " + joined(l.Rights)})

		return err
	})
}

func joined(rights []Right) string {
	out := make([]string, len(rights))
	for i, r := range rights {
		out[i] = string(r)
	}

	return strings.Join(out, ", ")
}

// RemoveLogin deletes a management login. Its open streams end.
func (b *Broker) RemoveLogin(ctx context.Context, name string) error {
	return b.write(ctx, func(ctx context.Context, t *tx) error {
		res, err := t.ExecContext(ctx, "DELETE FROM logins WHERE name = ?", name)
		if err != nil {
			return err
		}

		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("login %s: %w", name, ErrNotFound)
		}

		_, err = t.event(ctx, Event{Type: LoginDeleted, By: name})

		return err
	})
}

// Logins lists the management logins.
func (b *Broker) Logins(ctx context.Context) ([]Login, error) {
	rows, err := b.read.QueryContext(ctx, "SELECT name, rights, machine, created_at FROM logins ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var list []Login

	for rows.Next() {
		l, scanErr := scanLogin(rows)
		if scanErr != nil {
			return nil, scanErr
		}

		list = append(list, l)
	}

	return list, rows.Err()
}

func scanLogin(row scanner) (Login, error) {
	var (
		l      Login
		rights string
		at     int64
	)

	if err := row.Scan(&l.Name, &rights, &l.Machine, &at); err != nil {
		return l, err
	}

	l.CreatedAt = fromMillis(at)

	return l, json.Unmarshal([]byte(rights), &l.Rights)
}

// AuthenticateLogin finds the management login behind a secret. One used from
// another machine is refused and logged.
func (b *Broker) AuthenticateLogin(ctx context.Context, secret, machine string) (Login, error) {
	l, err := scanLogin(b.read.QueryRowContext(ctx, "SELECT name, rights, machine, created_at FROM logins WHERE hash = ?", hashed(secret)))
	if errors.Is(err, sql.ErrNoRows) {
		return Login{}, ErrUnauthenticated
	}

	if err != nil {
		return Login{}, err
	}

	if l.Machine != machine {
		err = b.write(ctx, func(ctx context.Context, t *tx) error {
			_, logErr := t.event(ctx, Event{Type: LoginRefused, By: l.Name, Machine: machine, Reason: "it works only from " + l.Machine})

			return logErr
		})

		return Login{}, errors.Join(ErrUnauthenticated, err)
	}

	return l, nil
}
