package broker

import (
	"context"
	"fmt"
	"time"

	"github.com/savid/git-broker/pkg/policy"
)

const (
	maxSession = 30 * 24 * time.Hour
	// maxMachines is how many machines one account can have.
	maxMachines = 100
)

// Account is one service account.
type Account struct {
	Name string `json:"name"`
	// Session is how long a session lasts before someone has to extend it.
	Session time.Duration `json:"-"`
	// Machines is how many can use the account at once. With one, it moves to
	// whichever used the login last. With more, each has a session of its own.
	Machines  int            `json:"machines"`
	Grants    []policy.Grant `json:"grants"`
	CreatedAt time.Time      `json:"createdAt"`
}

func (a Account) validate() error {
	if err := checkName(a.Name); err != nil {
		return err
	}

	if a.Session <= 0 || a.Session > maxSession {
		return fmt.Errorf("%w: a session lasts up to 30 days (720h)", ErrInvalid)
	}

	if a.Machines < 1 || a.Machines > maxMachines {
		return fmt.Errorf("%w: an account has 1 to %d machines", ErrInvalid, maxMachines)
	}

	for i, g := range a.Grants {
		if err := g.Validate(); err != nil {
			return fmt.Errorf("%w: grant %d: %w", ErrInvalid, i+1, err)
		}
	}

	if err := policy.Overridden(a.Grants); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}

	return nil
}

// Accounts lists the accounts by name.
func (b *Broker) Accounts(ctx context.Context) ([]Account, error) {
	rows, err := b.read.QueryContext(ctx, "SELECT name, session_ms, machines, grants, created_at FROM accounts ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	list := []Account{}

	for rows.Next() {
		a, scanErr := scanAccount(rows)
		if scanErr != nil {
			return nil, scanErr
		}

		list = append(list, a)
	}

	return list, rows.Err()
}

// Account returns one account.
func (b *Broker) Account(ctx context.Context, name string) (Account, error) {
	return readAccount(ctx, b.read, name)
}

func readAccount(ctx context.Context, q querier, name string) (Account, error) {
	a, err := scanAccount(q.QueryRowContext(ctx, "SELECT name, session_ms, machines, grants, created_at FROM accounts WHERE name = ?", name))

	return a, notFound(err, "account "+name)
}

type scanner interface{ Scan(into ...any) error }

func scanAccount(row scanner) (Account, error) {
	var (
		a            Account
		session, at  int64
		grants       string
		scanErr, err error
	)

	if scanErr = row.Scan(&a.Name, &session, &a.Machines, &grants, &at); scanErr != nil {
		return a, scanErr
	}

	a.Session, a.CreatedAt = time.Duration(session)*time.Millisecond, fromMillis(at)
	err = strictJSON(grants, &a.Grants)

	return a, err
}

// CreateAccount adds an account and returns its login, which is not kept.
func (b *Broker) CreateAccount(ctx context.Context, by string, a Account) (Account, string, error) {
	if err := a.validate(); err != nil {
		return a, "", err
	}

	secret, hash := newSecret("gbl_")

	err := b.write(ctx, func(ctx context.Context, t *tx) error {
		if _, err := readAccount(ctx, t, a.Name); err == nil {
			return fmt.Errorf("%w: account %s exists", ErrConflict, a.Name)
		}

		a.CreatedAt = fromMillis(t.now.UnixMilli())

		if _, err := t.ExecContext(ctx, "INSERT INTO accounts (name, hash, session_ms, machines, grants, created_at) VALUES (?, ?, ?, ?, ?, ?)",
			a.Name, hash, a.Session.Milliseconds(), a.Machines, grantsJSON(a.Grants), t.now.UnixMilli()); err != nil {
			return err
		}

		_, err := t.event(ctx, Event{Type: AccountCreated, Account: a.Name, By: by, Grants: a.Grants, Reason: a.settings()})

		return err
	})

	return a, secret, err
}

// settings says in the log what an account has besides its grants.
func (a Account) settings() string {
	text := "sessions last " + a.Session.String()
	if a.Machines > 1 {
		text += fmt.Sprintf(", on up to %d machines", a.Machines)
	}

	return text
}

// UpdateAccount replaces an account's settings. It applies to the next
// request, and to requests that are running.
func (b *Broker) UpdateAccount(ctx context.Context, by string, a Account) (Account, error) {
	if err := a.validate(); err != nil {
		return a, err
	}

	err := b.write(ctx, func(ctx context.Context, t *tx) error {
		old, err := readAccount(ctx, t, a.Name)
		if err != nil {
			return err
		}

		a.CreatedAt = old.CreatedAt

		if err = t.changeMachines(ctx, by, old, a); err != nil {
			return err
		}

		if _, err = t.ExecContext(ctx, "UPDATE accounts SET session_ms = ?, machines = ?, grants = ? WHERE name = ?",
			a.Session.Milliseconds(), a.Machines, grantsJSON(a.Grants), a.Name); err != nil {
			return err
		}

		// A shorter length also holds for the session that is open.
		if _, err = t.ExecContext(ctx, "UPDATE sessions SET until = min(until, ?) WHERE account = ? AND state = 'open'",
			t.now.Add(a.Session).UnixMilli(), a.Name); err != nil {
			return err
		}

		_, err = t.event(ctx, Event{Type: AccountChanged, Account: a.Name, By: by, Grants: a.Grants, Reason: a.settings()})

		return err
	})

	return a, err
}

// changeMachines ends the account's sessions if there may be fewer of them, or
// if they get other names. Its machines then start again.
func (t *tx) changeMachines(ctx context.Context, by string, old, a Account) error {
	renamed := (old.Machines == 1) != (a.Machines == 1)
	if !renamed && a.Machines >= old.Machines {
		return nil
	}

	// Under another name, a machine would leave its session's limit behind.
	if renamed {
		var limited bool
		if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM limits WHERE on_kind = 'session'
			AND (on_id = ?1 OR substr(on_id, 1, length(?1) + 1) = ?1 || '@') AND (until = 0 OR until > ?2))`, a.Name, t.now.UnixMilli()).Scan(&limited); err != nil {
			return err
		}

		if limited {
			return fmt.Errorf("%w: a session of %s has a limit, which would not carry over: lift it first, or put it on the account", ErrConflict, a.Name)
		}
	}

	if err := t.endSessions(ctx, by, "account = ?", a.Name, "the account's machines were changed"); err != nil {
		return err
	}

	_, err := t.ExecContext(ctx, "DELETE FROM sessions WHERE account = ?", a.Name)

	return err
}

func grantsJSON(grants []policy.Grant) string {
	if grants == nil {
		grants = []policy.Grant{}
	}

	return toJSON(grants)
}

// NewLogin replaces an account's login. The old one and the tokens it fetched
// stop working.
func (b *Broker) NewLogin(ctx context.Context, by, name string) (string, error) {
	secret, hash := newSecret("gbl_")

	return secret, b.write(ctx, func(ctx context.Context, t *tx) error {
		if _, err := readAccount(ctx, t, name); err != nil {
			return err
		}

		if _, err := t.ExecContext(ctx, "UPDATE accounts SET hash = ? WHERE name = ?", hash, name); err != nil {
			return err
		}

		if _, err := t.ExecContext(ctx, "UPDATE tokens SET revoked = 1 WHERE session IN (SELECT id FROM sessions WHERE account = ?)", name); err != nil {
			return err
		}

		// Whoever had the old login must not keep others out.
		if _, err := t.ExecContext(ctx, "UPDATE sessions SET held_until = 0 WHERE account = ?", name); err != nil {
			return err
		}

		_, err := t.event(ctx, Event{Type: AccountChanged, Account: name, By: by, Reason: "new login"})

		return err
	})
}

// DeleteAccount removes an account, with its sessions, tokens and approvals.
func (b *Broker) DeleteAccount(ctx context.Context, by, name string) error {
	return b.write(ctx, func(ctx context.Context, t *tx) error {
		if _, err := readAccount(ctx, t, name); err != nil {
			return err
		}

		if err := t.endSessions(ctx, by, "account = ?", name, "account deleted"); err != nil {
			return err
		}

		if _, err := t.ExecContext(ctx, "DELETE FROM accounts WHERE name = ?", name); err != nil {
			return err
		}

		_, err := t.event(ctx, Event{Type: AccountDeleted, Account: name, By: by})

		return err
	})
}
