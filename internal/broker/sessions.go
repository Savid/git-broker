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
// An account has one session, with its name, which moves with the login. An
// account for several machines has one for each, named ACCOUNT@MACHINE, so that
// a machine that comes back finds what was decided about it.
type Session struct {
	ID       string    `json:"id"`
	Account  string    `json:"account"`
	State    string    `json:"state"`
	OpenedAt time.Time `json:"openedAt"`
	Until    time.Time `json:"until"`
	// HeldUntil is how long the machine keeps one of its account's places if it
	// fetches no other token. Zero if it has none, or the account has only one.
	HeldUntil time.Time `json:"heldUntil,omitzero"`
	Tokens    []Token   `json:"tokens"`
}

// Token is what a session works with. Its secret is not kept.
type Token struct {
	ID      string    `json:"id"`
	Machine string    `json:"machine"`
	Until   time.Time `json:"until"`
}

// Sessions lists the sessions with their working tokens.
func (b *Broker) Sessions(ctx context.Context) ([]Session, error) {
	rows, err := b.read.QueryContext(ctx, `SELECT s.id, s.account, s.state, s.opened_at, s.until,
			iif(s.id != s.account AND s.held_until > ?1, s.held_until, 0), t.id, t.machine, t.until
		FROM sessions s LEFT JOIN tokens t ON t.session = s.id AND t.revoked = 0 AND t.until > ?1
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
			held             int64
			token, tokenEnds sql.NullInt64
			machine          sql.NullString
		)

		if err = rows.Scan(&s.ID, &s.Account, &s.State, &opened, &until, &held, &token, &machine, &tokenEnds); err != nil {
			return nil, err
		}

		if len(list) == 0 || list[len(list)-1].ID != s.ID {
			s.OpenedAt, s.Until, s.HeldUntil, s.Tokens = fromMillis(opened), fromMillis(until), fromMillis(held), []Token{}
			list = append(list, s)
		}

		if token.Valid {
			last := &list[len(list)-1]
			last.Tokens = append(last.Tokens, Token{showID(tokenID, token.Int64), machine.String, fromMillis(tokenEnds.Int64)})
		}
	}

	return list, rows.Err()
}

// sessionName returns the session a machine gets. No account has an @ in its
// name.
func sessionName(a Account, machine string) string {
	if a.Machines == 1 {
		return a.Name
	}

	return a.Name + "@" + machine
}

const (
	// maxTokens is how many tokens that have not run out one machine can have
	// in a session. Those that were replaced count, or two machines that push
	// each other out could make any number. They count for each machine, so that
	// one with a copied login cannot use up what another needs.
	maxTokens = 100
	// maxOnly is how many bytes a token's own limit can have.
	maxOnly = 4 << 10
)

// IssueToken exchanges an account's login for a token that works only from
// machine. only narrows the token, and cannot widen it. life shortens it.
func (b *Broker) IssueToken(ctx context.Context, login, machine string, only policy.Scope, life time.Duration) (string, Token, error) {
	if err := only.Validate(); err != nil {
		return "", Token{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}

	if len(toJSON(only)) > maxOnly {
		return "", Token{}, fmt.Errorf("%w: only is longer than %d bytes", ErrInvalid, maxOnly)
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

	var (
		token Token
		full  error
	)

	err := b.write(ctx, func(ctx context.Context, t *tx) error {
		a, err := t.accountOf(ctx, login)
		if err != nil {
			return err
		}

		c := Client{Account: a.Name, Session: sessionName(a, machine), Machine: machine}
		if full, err = t.arrive(ctx, a, c); full != nil || err != nil {
			return err
		}

		if token, err = t.addToken(ctx, c, hash, t.now.Add(life)); err != nil {
			return err
		}

		// For as long again as a token can last, so that a machine at work does
		// not lose its place between two tokens.
		if _, err = t.ExecContext(ctx, "UPDATE sessions SET held_until = max(held_until, ?) WHERE id = ?",
			token.Until.Add(b.opt.TokenLife).UnixMilli(), c.Session); err != nil {
			return err
		}

		if len(only.Repos)+len(only.Can)+len(only.Branches) == 0 {
			return nil
		}

		_, err = t.setLimit(ctx, Limit{
			On: policy.Target{Kind: policy.OnToken, ID: token.ID}, Only: only, By: "account " + a.Name, Why: "asked for with the token", Until: token.Until,
		})

		return err
	})

	if err = errors.Join(err, full); err != nil {
		return "", Token{}, err
	}

	return secret, token, nil
}

func (t *tx) accountOf(ctx context.Context, login string) (Account, error) {
	var name string

	err := t.QueryRowContext(ctx, "SELECT name FROM accounts WHERE hash = ?", hashed(login)).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, ErrUnauthenticated
	}

	if err != nil {
		return Account{}, err
	}

	return readAccount(ctx, t, name)
}

// arrive lets a machine into its session. If the account is full it says so,
// and has logged it, so the transaction has to go through.
func (t *tx) arrive(ctx context.Context, a Account, c Client) (full, err error) {
	if err = t.mayOpen(ctx, c); err != nil {
		return nil, err
	}

	if a.Machines > 1 {
		if full, err = t.findPlace(ctx, a, c); full != nil || err != nil {
			return full, err
		}
	}

	if err = t.openSession(ctx, a, c); err != nil || a.Machines > 1 {
		return nil, err
	}

	return nil, t.leaveOtherMachines(ctx, c)
}

// findPlace refuses a machine if the account has as many as it may. The others
// keep their places: pushing one out would let a copied login do so too.
func (t *tx) findPlace(ctx context.Context, a Account, c Client) (full, err error) {
	var (
		held   bool
		others int
	)

	if err = t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sessions WHERE id = ?1 AND held_until > ?3),
		(SELECT count(*) FROM sessions WHERE account = ?2 AND id != ?1 AND held_until > ?3)`,
		c.Session, c.Account, t.now.UnixMilli()).Scan(&held, &others); err != nil || held || others < a.Machines {
		return nil, err
	}

	reason := fmt.Sprintf("account %s is in use on %d machines, which is all it may have; a machine that stops using it makes room within two hours", a.Name, others)
	_, err = t.event(ctx, Event{Type: TokenRefused, Reason: reason}.of(c))

	return RefusedError{reason}, err
}

func (t *tx) addToken(ctx context.Context, c Client, hash string, until time.Time) (Token, error) {
	var made int
	if err := t.QueryRowContext(ctx, "SELECT count(*) FROM tokens WHERE session = ? AND machine = ? AND until > ?", c.Session, c.Machine, t.now.UnixMilli()).Scan(&made); err != nil {
		return Token{}, err
	}

	if made >= maxTokens {
		return Token{}, RefusedError{fmt.Sprintf("this machine already fetched %d tokens; wait for some to run out, within an hour", made)}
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

// mayOpen refuses a client that a limit stops.
func (t *tx) mayOpen(ctx context.Context, c Client) error {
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

	return nil
}

// openSession opens the client's session if it has none, or if it was revoked
// and whoever stopped it has lifted that since. One that ran out stays shut:
// its next request asks to extend it.
func (t *tx) openSession(ctx context.Context, a Account, c Client) error {
	var state string

	err := t.QueryRowContext(ctx, "SELECT state FROM sessions WHERE id = ?", c.Session).Scan(&state)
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

	if err := t.endTokens(ctx, "session = ? AND machine != ?", c.Session, c.Machine); err != nil {
		return err
	}

	_, err := t.event(ctx, Event{Type: TokenMoved, Reason: "from " + from.String}.of(c))

	return err
}

// endTokens revokes the tokens that match a fixed condition. The limits on them
// end too, since nothing is left to limit: the next sweep removes them.
func (t *tx) endTokens(ctx context.Context, which string, args ...any) error {
	if _, err := t.ExecContext(ctx, `UPDATE limits SET until = ? WHERE on_kind = 'token'
		AND on_id IN (SELECT 't-' || id FROM tokens WHERE revoked = 0 AND `+which+")", append([]any{t.now.UnixMilli()}, args...)...); err != nil {
		return err
	}

	_, err := t.ExecContext(ctx, "UPDATE tokens SET revoked = 1 WHERE "+which, args...)

	return err
}

// endAllTokens does so when a person ends them. They then no longer count, so
// that whoever used up the tokens of a machine does not keep it out.
func (t *tx) endAllTokens(ctx context.Context, which string, args ...any) error {
	if err := t.endTokens(ctx, which, args...); err != nil {
		return err
	}

	_, err := t.ExecContext(ctx, "UPDATE tokens SET until = min(until, ?) WHERE "+which, append([]any{t.now.UnixMilli()}, args...)...)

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

		if endErr := t.endTokens(ctx, "id = ?", n); endErr != nil {
			return endErr
		}

		_, logErr := t.event(ctx, Event{Type: TokenRevoked, Account: account, Session: session, Token: id, By: by})

		return logErr
	})
}

// RevokeSession ends a session with its tokens and approvals, and stops it
// until the limit this sets is lifted.
func (b *Broker) RevokeSession(ctx context.Context, by, id, why string) (Limit, error) {
	return b.revoke(ctx, by, why, policy.Target{Kind: policy.OnSession, ID: id}, "id = ?")
}

// RevokeAccount does the same for every session of an account.
func (b *Broker) RevokeAccount(ctx context.Context, by, name, why string) (Limit, error) {
	return b.revoke(ctx, by, why, policy.Target{Kind: policy.OnAccount, ID: name}, "account = ?")
}

func (b *Broker) revoke(ctx context.Context, by, why string, on policy.Target, which string) (Limit, error) {
	var limit Limit

	if why == "" {
		why = "revoked"
	}

	err := b.write(ctx, func(ctx context.Context, t *tx) error {
		if err := t.exists(ctx, on); err != nil {
			return err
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
		if _, err = t.ExecContext(ctx, "UPDATE sessions SET state = 'revoked', until = min(until, ?), held_until = 0 WHERE id = ?", t.now.UnixMilli(), c.Session); err != nil {
			return err
		}

		if err = t.endAllTokens(ctx, "session = ?", c.Session); err != nil {
			return err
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
