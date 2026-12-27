package broker

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/savid/git-broker/internal/changes"
	"github.com/savid/git-broker/pkg/policy"
)

const (
	// askLife is how long a request waits for an answer. A client that gave
	// up picks the answer up when it runs the same command again.
	askLife = time.Hour
	// askAgain is how long a refused request stays refused without asking.
	askAgain = time.Hour
	// maxAsks is how many requests one session can have waiting.
	maxAsks = 3
	// maxAccountAsks is how many all sessions of an account can have waiting,
	// so that one with many machines cannot bury the questions of others.
	maxAccountAsks = 20
	// maxApproval is the longest an approval lasts.
	maxApproval = 24 * time.Hour
)

// Status is where an approval is in its life.
type Status string

// The statuses of an approval.
const (
	Pending Status = "pending"
	Allowed Status = "allowed" // extra access, in force
	Refused Status = "refused"
	Used    Status = "used"    // a single-use approval that was spent
	Expired Status = "expired" // nobody answered, or the extra access ran out
	Revoked Status = "revoked"
)

// Details show whoever answers what they are deciding. git-broker works them
// out from the request, never from what the client says about it.
type Details struct {
	Changes []changes.Change `json:"changes"`
	Request *APIRequest      `json:"request,omitempty"`
	// Note says what could not be worked out.
	Note string `json:"note,omitempty"`
	Diff string `json:"-"`
}

// APIRequest is the API call that waits.
type APIRequest struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	Body   string `json:"body,omitempty"`
}

// Approval is a request for more than the grants allow, and its answer.
type Approval struct {
	ID      string        `json:"id"`
	Status  Status        `json:"status"`
	Account string        `json:"account"`
	Session string        `json:"session"`
	Machine string        `json:"machine"`
	Needs   []policy.Need `json:"needs"`
	// Exact says that it can be allowed once, for this very request.
	Exact bool `json:"exact"`
	// ExtendsBy is how long a yes to extending a session gives it now. It is
	// read from the account each time, as the yes itself does.
	ExtendsBy string `json:"extendsBy,omitempty"`
	Details
	RequestedAt time.Time `json:"requestedAt"`
	// ExpiresAt is when the question goes away unanswered.
	ExpiresAt  time.Time `json:"expiresAt"`
	AnsweredAt time.Time `json:"answeredAt,omitzero"`
	AnsweredBy string    `json:"answeredBy,omitempty"`
	Once       bool      `json:"once"`
	// Until is when the extra access ends.
	Until time.Time `json:"until,omitzero"`
}

func exact(needs []policy.Need) bool {
	return !slices.ContainsFunc(needs, func(n policy.Need) bool { return n.Digest == "" })
}

const approvalColumns = `id, status, account, session, machine, needs, details, diff, requested_at, expires_at, answered_at, answered_by, once, until,
	(SELECT session_ms FROM accounts WHERE name = approvals.account)`

func scanApproval(row scanner) (Approval, error) {
	var (
		a                               Approval
		id, asked, ends, answered, till int64
		needs, details                  string
		session                         sql.NullInt64 // none once the account is deleted
	)

	if err := row.Scan(&id, &a.Status, &a.Account, &a.Session, &a.Machine, &needs, &details, &a.Diff, &asked, &ends, &answered, &a.AnsweredBy, &a.Once, &till, &session); err != nil {
		return a, err
	}

	if err := json.Unmarshal([]byte(details), &a.Details); err != nil {
		return a, err
	}

	if err := json.Unmarshal([]byte(needs), &a.Needs); err != nil {
		return a, err
	}

	a.ID, a.Exact = showID(approvalID, id), exact(a.Needs)
	a.RequestedAt, a.ExpiresAt, a.AnsweredAt, a.Until = fromMillis(asked), fromMillis(ends), fromMillis(answered), fromMillis(till)

	if a.Status == Pending && session.Valid && a.Needs[0].Action == policy.Extend {
		a.ExtendsBy = (time.Duration(session.Int64) * time.Millisecond).String()
	}

	return a, nil
}

func queryApprovals(ctx context.Context, q querier, where string, args ...any) ([]Approval, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+approvalColumns+" FROM approvals "+where, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	list := []Approval{}

	for rows.Next() {
		a, scanErr := scanApproval(rows)
		if scanErr != nil {
			return nil, scanErr
		}

		list = append(list, a)
	}

	return list, rows.Err()
}

// Approvals lists the newest approvals, of one status or of all.
func (b *Broker) Approvals(ctx context.Context, status Status, limit int) ([]Approval, error) {
	return queryApprovals(ctx, b.read, "WHERE status = ? OR ? = '' ORDER BY id DESC LIMIT ?", status, status, limit)
}

// Approval returns one approval, with its diff while it waits.
func (b *Broker) Approval(ctx context.Context, id string) (Approval, error) {
	return readApproval(ctx, b.read, id)
}

func readApproval(ctx context.Context, q querier, id string) (Approval, error) {
	n, err := parseID(approvalID, id)
	if err != nil {
		return Approval{}, err
	}

	a, err := scanApproval(q.QueryRowContext(ctx, "SELECT "+approvalColumns+" FROM approvals WHERE id = ?", n))

	return a, notFound(err, "approval "+id)
}

// liveApprovals returns what was approved for a client, in the form the policy
// takes.
//
// They work only on the machine that asked. A session moves with its login, so
// a copied login would otherwise take them along.
func liveApprovals(ctx context.Context, q querier, c Client, now time.Time, running *Ticket) ([]policy.Approval, error) {
	list, err := queryApprovals(ctx, q, "WHERE session = ? AND machine = ? AND until > ? AND status IN ('allowed', 'expired', 'used') ORDER BY id DESC",
		c.Session, c.Machine, now.UnixMilli())
	if err != nil {
		return nil, err
	}

	var out []policy.Approval

	for _, a := range list {
		if a.Status == Allowed || running != nil && (a.Status == Expired || slices.Contains(running.used, a.ID)) {
			out = append(out, policy.Approval{ID: a.ID, Needs: a.Needs, Once: a.Once, Until: a.Until})
		}
	}

	return out, nil
}

// asked finds the same question from the same session: one that still waits,
// or one that was refused a short while ago.
func asked(ctx context.Context, q querier, c Client, needs []policy.Need, now time.Time) (waiting string, err error) {
	// An account that was deleted and made again starts from nothing.
	list, err := queryApprovals(ctx, q, `WHERE session = ? AND requested_at > ?
		AND requested_at >= (SELECT created_at FROM accounts WHERE name = account) ORDER BY id DESC`, c.Session, now.Add(-askLife-askAgain).UnixMilli())
	if err != nil {
		return "", err
	}

	open := 0

	for _, a := range list {
		same := slices.Equal(a.Needs, needs)

		switch {
		case a.Status == Pending && now.Before(a.ExpiresAt):
			if same && a.Machine == c.Machine {
				return a.ID, nil
			}

			open++
		case a.Status == Refused && same && now.Before(a.AnsweredAt.Add(askAgain)):
			return "", RefusedError{fmt.Sprintf("%s said no to %s at %s, and it cannot be asked again for an hour", a.AnsweredBy, needs[0], a.AnsweredAt.Format("15:04 MST"))}
		}
	}

	if open >= maxAsks {
		return "", RefusedError{fmt.Sprintf("this session already has %d requests waiting for approval", open)}
	}

	err = q.QueryRowContext(ctx, `SELECT count(*) FROM approvals WHERE status = 'pending' AND expires_at > ?
		AND session IN (SELECT id FROM sessions WHERE account = ?)`, now.UnixMilli(), c.Account).Scan(&open)
	if err == nil && open >= maxAccountAsks {
		err = RefusedError{fmt.Sprintf("the machines of account %s already have %d requests waiting for approval", c.Account, open)}
	}

	return "", err
}

// Raise asks for approval and returns the question's ID. The same question is
// asked once: details is called only for a new one, and should not change
// anything.
func (b *Broker) Raise(ctx context.Context, c Client, needs []policy.Need, details func() Details) (string, error) {
	needs = slices.Clone(needs)
	for i := range needs {
		needs[i].Public = false // not saved, so it must not tell questions apart
		needs[i].Detail = cut(needs[i].Detail, maxField)

		// The branch says what the answer covers, so it is never cut. No real
		// one is as long.
		if len(needs[i].Ref) > maxField {
			return "", RefusedError{"the name of the branch is too long"}
		}
	}

	id, err := asked(ctx, b.read, c, needs, b.opt.Now())
	if id != "" || err != nil {
		return id, err
	}

	d := details()
	if d.Changes == nil {
		d.Changes = []changes.Change{}
	}

	d = d.shorten()

	err = b.write(ctx, func(ctx context.Context, t *tx) error {
		// Its session may have ended while the details were read.
		if _, err = load(ctx, t, c, t.now, nil); err != nil {
			return err
		}

		// Another request may have asked meanwhile.
		if id, err = asked(ctx, t, c, needs, t.now); id != "" || err != nil {
			return err
		}

		expires := t.now.Add(askLife)

		res, execErr := t.ExecContext(ctx, `INSERT INTO approvals (account, session, machine, needs, details, diff, status, requested_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?, 'pending', ?, ?)`, c.Account, c.Session, c.Machine, toJSON(needs), toJSON(d), d.Diff, t.now.UnixMilli(), expires.UnixMilli())
		if execErr != nil {
			return execErr
		}

		n, execErr := res.LastInsertId()
		if execErr != nil {
			return execErr
		}

		id = showID(approvalID, n)

		a, execErr := readApproval(ctx, t, id)
		if execErr != nil {
			return execErr
		}

		e := Event{Type: ApprovalRequested, Approval: id, Needs: needs, Until: ending(expires)}
		if a.ExtendsBy != "" {
			e.Reason = "for " + a.ExtendsBy
		}

		_, execErr = t.event(ctx, e.of(c))

		return execErr
	})

	return id, err
}

// Wait returns once the question is answered, the client gives up, or most
// has passed.
func (b *Broker) Wait(ctx context.Context, id string, most time.Duration) (Status, error) {
	timer := time.NewTimer(most)
	defer timer.Stop()

	for {
		changed := b.Changed() // before reading, so that no answer is missed

		a, err := readApproval(ctx, b.read, id)
		if err != nil || a.Status != Pending {
			return a.Status, err
		}

		select {
		case <-changed:
		case <-timer.C:
			return Pending, nil
		case <-ctx.Done():
			return Pending, nil
		}
	}
}

// Answer is a decision about a waiting request.
type Answer struct {
	Allow bool
	// For allows the same action, repo and branch for a while. Zero allows
	// only this exact request, once.
	For time.Duration
}

// fits refuses a yes that would mean something else than it says.
func (answer Answer) fits(a Approval, extend bool) error {
	switch {
	case extend && answer.For != 0:
		return fmt.Errorf("%w: an extension lasts as long as the account's sessions do, so leave out how long", ErrInvalid)
	case answer.Allow && !extend && answer.For == 0 && !a.Exact:
		return fmt.Errorf("%w: this request cannot be allowed once, so say how long to allow it for", ErrInvalid)
	}

	return nil
}

// AnswerApproval records a decision by a management login.
func (b *Broker) AnswerApproval(ctx context.Context, by, id string, answer Answer) (Approval, error) {
	if answer.For < 0 || answer.For > maxApproval || !answer.Allow && answer.For != 0 {
		return Approval{}, fmt.Errorf("%w: an approval lasts up to %s", ErrInvalid, maxApproval)
	}

	var a Approval

	err := b.write(ctx, func(ctx context.Context, t *tx) error {
		var err error
		if a, err = readApproval(ctx, t, id); err != nil {
			return err
		}

		if a.Status != Pending || !t.now.Before(a.ExpiresAt) {
			return fmt.Errorf("%w: %s is not waiting any more", ErrConflict, id)
		}

		extend := a.Needs[0].Action == policy.Extend
		if err = answer.fits(a, extend); err != nil {
			return err
		}

		if err = t.mayStillAsk(ctx, a); answer.Allow && err != nil {
			return err
		}

		a.Status, a.AnsweredAt, a.AnsweredBy = Refused, fromMillis(t.now.UnixMilli()), by

		switch {
		case !answer.Allow:
		case extend:
			a.Status = Used

			if err = t.extend(ctx, by, a); err != nil {
				return err
			}
		case answer.For == 0:
			// Unspent, a single use lasts as long as the question would have.
			a.Status, a.Once, a.Until = Allowed, true, fromMillis(t.now.Add(askLife).UnixMilli())
		default:
			a.Status, a.Until = Allowed, fromMillis(t.now.Add(answer.For).UnixMilli())
		}

		return t.saveAnswer(ctx, a)
	})

	return a, err
}

// mayStillAsk refuses a yes to something that the account's grants no longer
// let it ask for.
func (t *tx) mayStillAsk(ctx context.Context, a Approval) error {
	if a.Needs[0].Action == policy.Extend {
		return nil
	}

	account, err := readAccount(ctx, t, a.Account)
	if err != nil {
		return err
	}

	if !policy.MayAsk(account.Grants, a.Needs) {
		return fmt.Errorf("%w: account %s may not ask for this any more", ErrConflict, a.Account)
	}

	return nil
}

func (t *tx) saveAnswer(ctx context.Context, a Approval) error {
	id, err := parseID(approvalID, a.ID)
	if err != nil {
		return err
	}

	details := a.Details
	if a.Status != Allowed {
		details = details.ended()
	}

	if _, err = t.ExecContext(ctx, "UPDATE approvals SET status = ?, details = ?, diff = '', answered_at = ?, answered_by = ?, once = ?, until = ? WHERE id = ?",
		a.Status, toJSON(details), millis(a.AnsweredAt), a.AnsweredBy, a.Once, millis(a.Until), id); err != nil {
		return err
	}

	e := Event{Type: ApprovalAllowed, By: a.AnsweredBy, Approval: a.ID, Needs: a.Needs, Until: ending(a.Until)}
	if a.Status == Refused {
		e.Type = ApprovalRefused
	}

	if a.Once {
		e.Reason = "once"
	}

	_, err = t.event(ctx, e.of(Client{Account: a.Account, Session: a.Session, Machine: a.Machine}))

	return err
}

// extend gives a session that ran out the account's full time again. Its
// tokens and approvals carry on.
func (t *tx) extend(ctx context.Context, by string, a Approval) error {
	account, err := readAccount(ctx, t, a.Account)
	if err != nil {
		return err
	}

	until := t.now.Add(account.Session)

	if _, err = t.ExecContext(ctx, "UPDATE sessions SET until = ?, state = 'open' WHERE id = ? AND state != 'revoked'", until.UnixMilli(), a.Session); err != nil {
		return err
	}

	_, err = t.event(ctx, Event{Type: SessionExtended, Account: a.Account, Session: a.Session, By: by, Approval: a.ID, Until: ending(until)})

	return err
}

// RevokeApproval ends extra access, or takes a waiting question away. Access
// that was spent or ran out can be revoked too, which stops a request that
// still runs on it.
func (b *Broker) RevokeApproval(ctx context.Context, by, id string) error {
	return b.write(ctx, func(ctx context.Context, t *tx) error {
		a, err := readApproval(ctx, t, id)
		if err != nil {
			return err
		}

		if a.Status == Revoked || a.Status != Pending && a.Until.IsZero() {
			return fmt.Errorf("%w: %s has already ended", ErrConflict, id)
		}

		return t.endApproval(ctx, a, Revoked, Event{Type: ApprovalEnded, By: by, Reason: "revoked"})
	})
}

func (t *tx) endApproval(ctx context.Context, a Approval, status Status, e Event) error {
	n, err := parseID(approvalID, a.ID)
	if err != nil {
		return err
	}

	if _, err = t.ExecContext(ctx, "UPDATE approvals SET status = ?, details = ?, diff = '' WHERE id = ?", status, toJSON(a.ended()), n); err != nil {
		return err
	}

	e.Approval, e.Needs = a.ID, a.Needs
	_, err = t.event(ctx, e.of(Client{Account: a.Account, Session: a.Session, Machine: a.Machine}))

	return err
}
