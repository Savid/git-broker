package broker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/savid/git-broker/pkg/policy"
)

// Session is one client's time with git-broker. Access belongs to it, so an
// approval reaches a job that is already running.
//
// A login file opens one session, named after its account.
type Session struct {
	ID       string    `json:"id"`
	Account  string    `json:"account"`
	State    string    `json:"state"`
	OpenedAt time.Time `json:"openedAt"`
	Until    time.Time `json:"until"`
	Tokens   []Token   `json:"tokens"`
}

// Token is what a session works with. Its secret is not kept.
type Token struct {
	ID      string    `json:"id"`
	Machine string    `json:"machine"`
	Until   time.Time `json:"until"`
}

// Sessions lists the sessions with their working tokens.
func (b *Broker) Sessions(ctx context.Context) ([]Session, error) {
	rows, err := b.read.QueryContext(ctx, `SELECT s.id, s.account, s.state, s.opened_at, s.until, t.id, t.machine, t.until
		FROM sessions s LEFT JOIN tokens t ON t.session = s.id AND t.revoked = 0 AND t.until > ?
		ORDER BY s.id, t.id`, b.opt.Now().UnixMilli())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	list := []Session{}

	for rows.Next() {
		var (
			s                Session
			opened, until    int64
			token, tokenEnds sql.NullInt64
			machine          sql.NullString
		)

		if err = rows.Scan(&s.ID, &s.Account, &s.State, &opened, &until, &token, &machine, &tokenEnds); err != nil {
			return nil, err
		}

		if len(list) == 0 || list[len(list)-1].ID != s.ID {
			s.OpenedAt, s.Until, s.Tokens = fromMillis(opened), fromMillis(until), []Token{}
			list = append(list, s)
		}

		if token.Valid {
			last := &list[len(list)-1]
			last.Tokens = append(last.Tokens, Token{showID(tokenID, token.Int64), machine.String, fromMillis(tokenEnds.Int64)})
		}
	}

	return list, rows.Err()
}

// maxTokens is how many working tokens one session can have.
const maxTokens = 100

// IssueToken exchanges an account's login for a token that works only from
// machine. only narrows the token, and cannot widen it. life shortens it.
func (b *Broker) IssueToken(ctx context.Context, login, machine string, only policy.Scope, life time.Duration) (string, Token, error) {
	if err := only.Validate(); err != nil {
		return "", Token{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}

	if life <= 0 || life > b.opt.TokenLife {
		life = b.opt.TokenLife
	}

	// Anyone who reaches git-broker can send a wrong login. It must not hold
	// up the writes of others.
	var known bool
	if err := b.read.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM accounts WHERE hash = ?)", hashed(login)).Scan(&known); err != nil {
		return "", Token{}, err
	}

	if !known {
		return "", Token{}, ErrUnauthenticated
	}

	secret, hash := newSecret("gbt_")

	var token Token

	err := b.write(ctx, func(ctx context.Context, t *tx) error {
		var name string

		err := t.QueryRowContext(ctx, "SELECT name FROM accounts WHERE hash = ?", hashed(login)).Scan(&name)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUnauthenticated
		}

		if err != nil {
			return err
		}

		a, err := readAccount(ctx, t, name)
		if err != nil {
			return err
		}

		c := Client{Account: name, Session: name, Machine: machine}
		if err = t.openSession(ctx, a, c); err != nil {
			return err
		}

		if err = t.leaveOtherMachines(ctx, c); err != nil {
			return err
		}

		if token, err = t.addToken(ctx, c, hash, t.now.Add(life)); err != nil {
			return err
		}

		if len(only.Repos)+len(only.Can)+len(only.Branches) == 0 {
			return nil
		}

		_, err = t.setLimit(ctx, Limit{
			On: policy.Target{Kind: policy.OnToken, ID: token.ID}, Only: only, By: "account " + name, Why: "asked for with the token", Until: token.Until,
		})

		return err
	})

	return secret, token, err
}

func (t *tx) addToken(ctx context.Context, c Client, hash string, until time.Time) (Token, error) {
	var working int
	if err := t.QueryRowContext(ctx, "SELECT count(*) FROM tokens WHERE session = ? AND revoked = 0 AND until > ?", c.Session, t.now.UnixMilli()).Scan(&working); err != nil {
		return Token{}, err
	}

	if working >= maxTokens {
		return Token{}, RefusedError{fmt.Sprintf("this session already has %d tokens; wait for some to end", working)}
	}

	res, err := t.ExecContext(ctx, "INSERT INTO tokens (hash, session, machine, until) VALUES (?, ?, ?, ?)", hash, c.Session, c.Machine, until.UnixMilli())
	if err != nil {
		return Token{}, err
	}

	id, err := res.LastInsertId()
	if err != nil {
		return Token{}, err
	}

	c.Token = showID(tokenID, id)
	_, err = t.event(ctx, Event{Type: TokenIssued, Until: ending(until)}.of(c))

	return Token{ID: c.Token, Machine: c.Machine, Until: fromMillis(until.UnixMilli())}, err
}

// openSession opens the client's session if it has none, or if it was revoked
// and whoever stopped it has lifted that since. One that ran out stays shut:
// its next request asks to extend it.
func (t *tx) openSession(ctx context.Context, a Account, c Client) error {
	limits, err := limitsOn(ctx, t, c)
	if err != nil {
		return err
	}

	r := policy.Request{Now: t.now, Account: c.Account, Session: c.Session}
	for _, l := range limits {
		r.Limits = append(r.Limits, l.policy())
	}

	if reason := policy.Stopped(r); reason != "" {
		return RefusedError{reason}
	}

	var state string

	err = t.QueryRowContext(ctx, "SELECT state FROM sessions WHERE id = ?", c.Session).Scan(&state)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	if state == "open" || state == "expired" {
		return nil
	}

	until := t.now.Add(a.Session)

	if _, err = t.ExecContext(ctx, `INSERT INTO sessions (id, account, opened_at, until, state) VALUES (?, ?, ?, ?, 'open')
		ON CONFLICT (id) DO UPDATE SET opened_at = excluded.opened_at, until = excluded.until, state = 'open'`,
		c.Session, c.Account, t.now.UnixMilli(), until.UnixMilli()); err != nil {
		return err
	}

	_, err = t.event(ctx, Event{Type: SessionOpened, Until: ending(until)}.of(c))

	return err
}

// leaveOtherMachines keeps a session on one machine at a time.
func (t *tx) leaveOtherMachines(ctx context.Context, c Client) error {
	var from sql.NullString

	if err := t.QueryRowContext(ctx, "SELECT max(machine) FROM tokens WHERE session = ? AND machine != ? AND revoked = 0 AND until > ?",
		c.Session, c.Machine, t.now.UnixMilli()).Scan(&from); err != nil || !from.Valid {
		return err
	}

	if _, err := t.ExecContext(ctx, "UPDATE tokens SET revoked = 1 WHERE session = ? AND machine != ?", c.Session, c.Machine); err != nil {
		return err
	}

	_, err := t.event(ctx, Event{Type: TokenMoved, Reason: "from " + from.String}.of(c))

	return err
}

// Authenticate finds the client behind a token. A token used from another
// machine than it was made for is refused and logged.
func (b *Broker) Authenticate(ctx context.Context, secret, machine string) (Client, time.Time, error) {
	var (
		c         Client
		id, until int64
		bound     string
	)

	err := b.read.QueryRowContext(ctx, `SELECT t.id, t.machine, t.until, s.id, s.account FROM tokens t JOIN sessions s ON s.id = t.session
		WHERE t.hash = ? AND t.revoked = 0 AND s.state != 'revoked'`, hashed(secret)).Scan(&id, &bound, &until, &c.Session, &c.Account)
	if errors.Is(err, sql.ErrNoRows) {
		return c, time.Time{}, ErrUnauthenticated
	}

	if err != nil {
		return c, time.Time{}, err
	}

	if !b.opt.Now().Before(fromMillis(until)) {
		return c, time.Time{}, ErrUnauthenticated
	}

	c.Token, c.Machine = showID(tokenID, id), machine

	if bound != machine {
		err = b.write(ctx, func(ctx context.Context, t *tx) error {
			_, logErr := t.event(ctx, Event{Type: TokenRefused, Reason: "it was made for " + bound}.of(c))

			return logErr
		})

		return c, time.Time{}, errors.Join(ErrUnauthenticated, err)
	}

	return c, fromMillis(until), nil
}

// RevokeToken ends one token. Its machine can fetch another, so this is for a
// token that leaked.
func (b *Broker) RevokeToken(ctx context.Context, by, id string) error {
	n, err := parseID(tokenID, id)
	if err != nil {
		return err
	}

	return b.write(ctx, func(ctx context.Context, t *tx) error {
		var session, account string

		if scanErr := t.QueryRowContext(ctx, "SELECT s.id, s.account FROM tokens t JOIN sessions s ON s.id = t.session WHERE t.id = ? AND t.revoked = 0", n).Scan(&session, &account); scanErr != nil {
			return notFound(scanErr, "token "+id)
		}

		if _, execErr := t.ExecContext(ctx, "UPDATE tokens SET revoked = 1 WHERE id = ?", n); execErr != nil {
			return execErr
		}

		_, logErr := t.event(ctx, Event{Type: TokenRevoked, Account: account, Session: session, Token: id, By: by})

		return logErr
	})
}

// RevokeSession ends a session with its tokens and approvals, and stops it
// until the limit this sets is lifted.
func (b *Broker) RevokeSession(ctx context.Context, by, id, why string) (Limit, error) {
	return b.revoke(ctx, by, why, policy.Target{Kind: policy.OnSession, ID: id}, "SELECT 1 FROM sessions WHERE id = ?", "id = ?")
}

// RevokeAccount does the same for every session of an account.
func (b *Broker) RevokeAccount(ctx context.Context, by, name, why string) (Limit, error) {
	return b.revoke(ctx, by, why, policy.Target{Kind: policy.OnAccount, ID: name}, "SELECT 1 FROM accounts WHERE name = ?", "account = ?")
}

func (b *Broker) revoke(ctx context.Context, by, why string, on policy.Target, exists, which string) (Limit, error) {
	var limit Limit

	if why == "" {
		why = "revoked"
	}

	err := b.write(ctx, func(ctx context.Context, t *tx) error {
		var one int
		if err := t.QueryRowContext(ctx, exists, on.ID).Scan(&one); err != nil {
			return notFound(err, on.String())
		}

		if err := t.endSessions(ctx, by, which, on.ID, why); err != nil {
			return err
		}

		var err error

		limit, err = t.setLimit(ctx, Limit{On: on, Stop: true, By: by, Why: why})

		return err
	})

	return limit, err
}

// endSessions ends the sessions that match a fixed condition.
func (t *tx) endSessions(ctx context.Context, by, which, arg, why string) error {
	rows, err := t.QueryContext(ctx, "SELECT id, account FROM sessions WHERE state != 'revoked' AND "+which, arg)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	var ending []Client

	for rows.Next() {
		var c Client
		if err = rows.Scan(&c.Session, &c.Account); err != nil {
			return err
		}

		ending = append(ending, c)
	}

	if err = rows.Err(); err != nil {
		return err
	}

	for _, c := range ending {
		for _, change := range []string{
			"UPDATE sessions SET state = 'revoked' WHERE id = ?",
			"UPDATE tokens SET revoked = 1 WHERE session = ?",
		} {
			if _, err = t.ExecContext(ctx, change, c.Session); err != nil {
				return err
			}
		}

		if _, err = t.event(ctx, Event{Type: SessionRevoked, By: by, Reason: why}.of(c)); err != nil {
			return err
		}

		approvals, listErr := queryApprovals(ctx, t, "WHERE status IN ('pending', 'allowed') AND session = ?", c.Session)
		if listErr != nil {
			return listErr
		}

		for _, a := range approvals {
			if err = t.endApproval(ctx, a, Revoked, Event{Type: ApprovalEnded, By: by, Reason: "session revoked"}); err != nil {
				return err
			}
		}
	}

	return nil
}
