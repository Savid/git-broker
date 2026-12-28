// Package broker keeps git-broker's state: accounts, sessions, tokens, limits,
// approvals, management logins and the event log. It applies pkg/policy to
// that state and records every outcome.
//
// All of it lives in one SQLite file, so that a change and its log entry are
// saved together or not at all.
package broker

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // the "sqlite" driver, in pure Go

	"github.com/savid/git-broker/pkg/policy"
)

//go:embed schema.sql
var schema string

const schemaVersion = 3

// several brings a database of version 1 up to date: an account can be used
// from several machines.
const several = `
ALTER TABLE accounts ADD COLUMN machines INTEGER NOT NULL DEFAULT 1;
ALTER TABLE sessions ADD COLUMN held_until INTEGER NOT NULL DEFAULT 0;
`

// pruning does so for version 2: old events are removed.
const pruning = `
CREATE TABLE pruning (
	one     INTEGER PRIMARY KEY CHECK (one = 1),
	through INTEGER NOT NULL
) STRICT;
INSERT INTO pruning (one, through) VALUES (1, 0);
CREATE INDEX events_by_time ON events (at);
`

// The errors callers turn into HTTP answers.
var (
	ErrUnauthenticated = errors.New("not a valid login or token")
	ErrNotFound        = errors.New("not found")
	ErrConflict        = errors.New("conflict")
	ErrInvalid         = errors.New("invalid")
)

// RefusedError is a no with a reason for the client.
type RefusedError struct{ Reason string }

func (r RefusedError) Error() string { return r.Reason }

// Options tune a Broker.
type Options struct {
	// TokenLife is how long a token works. Zero takes an hour.
	TokenLife time.Duration
	// Now returns the current time; nil takes time.Now. Tests set it.
	Now func() time.Time
	// KeepLog is how long an event stays in the log, and MaxLog about how many
	// bytes the log can take. Zero keeps everything.
	KeepLog time.Duration
	MaxLog  int64
}

// Broker is git-broker's state.
type Broker struct {
	log  *slog.Logger
	opt  Options
	db   *sql.DB // one connection, so that writes follow one another
	read *sql.DB

	openedAt int64 // the newest event when the database was opened
	measured bool  // whether sizes include what was there by then
	sizes    logSizes
	tooLarge chan struct{} // wakes whoever prunes

	mu      sync.Mutex
	changed chan struct{} // closed and replaced after every write
}

// Open opens or creates the database at path.
func Open(ctx context.Context, log *slog.Logger, path string, opt Options) (*Broker, error) {
	if opt.TokenLife <= 0 {
		opt.TokenLife = time.Hour
	}

	if opt.Now == nil {
		opt.Now = time.Now
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("database: %w", err)
	}

	// SQLite gives its other files the permissions of this one.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("database: %w", err)
	}

	_ = f.Close()

	// synchronous(full): what the log says happened survives a power cut.
	dsn := "file:" + path + "?_pragma=journal_mode(wal)&_pragma=synchronous(full)&_pragma=foreign_keys(on)&_pragma=busy_timeout(5000)"

	db, err := sql.Open("sqlite", dsn+"&_txlock=immediate")
	if err != nil {
		return nil, fmt.Errorf("database: %w", err)
	}

	db.SetMaxOpenConns(1)

	b := &Broker{log: log, opt: opt, db: db, changed: make(chan struct{}), tooLarge: make(chan struct{}, 1)}
	if err = b.migrate(ctx); err != nil {
		_ = db.Close()

		return nil, err
	}

	if b.read, err = sql.Open("sqlite", dsn+"&_pragma=query_only(on)"); err != nil {
		_ = db.Close()

		return nil, fmt.Errorf("database: %w", err)
	}

	if b.openedAt, err = b.LastEvent(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("database: %w", err), b.Close())
	}

	return b, nil
}

func (b *Broker) migrate(ctx context.Context) error {
	return b.write(ctx, func(ctx context.Context, t *tx) error {
		var version int
		if err := t.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return err
		}

		var change string

		switch version {
		case schemaVersion:
			return nil
		case 0:
			change = schema
		case 1:
			change = several + pruning
		case 2:
			change = pruning
		default:
			return fmt.Errorf("database has version %d, this build knows %d", version, schemaVersion)
		}

		_, err := t.ExecContext(ctx, change+"\nPRAGMA user_version = "+strconv.Itoa(schemaVersion)+";")

		return err
	})
}

// Close closes the database.
func (b *Broker) Close() error {
	return errors.Join(b.read.Close(), b.db.Close())
}

// querier is what a transaction and the read pool share.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type tx struct {
	*sql.Tx
	now    time.Time
	logged map[string]int64 // bytes that this adds to the log, by account
}

// write runs fn in a transaction and then wakes everyone who waits on a
// change. It finishes even if the client hangs up, so fn uses the context it
// is given.
func (b *Broker) write(ctx context.Context, fn func(ctx context.Context, t *tx) error) error {
	ctx = context.WithoutCancel(ctx)

	dbtx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}

	t := &tx{Tx: dbtx, now: b.opt.Now(), logged: map[string]int64{}}
	if err = fn(ctx, t); err != nil {
		_ = dbtx.Rollback()

		return err
	}

	if err = dbtx.Commit(); err != nil {
		return fmt.Errorf("database: %w", err)
	}

	if size := b.sizes.add(t.logged); b.opt.MaxLog > 0 && size > b.opt.MaxLog {
		select {
		case b.tooLarge <- struct{}{}:
		default: // it has been told
		}
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	close(b.changed)
	b.changed = make(chan struct{})

	return nil
}

// Changed returns a channel that is closed at the next change.
func (b *Broker) Changed() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.changed
}

// newSecret returns a secret and the hash that is kept of it.
func newSecret(prefix string) (secret, hash string) {
	secret = prefix + strings.ToLower(rand.Text())

	return secret, hashed(secret)
}

func hashed(secret string) string {
	h := sha256.Sum256([]byte(secret))

	return hex.EncodeToString(h[:])
}

func millis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}

	return t.UnixMilli()
}

func fromMillis(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}

	return time.UnixMilli(ms).UTC()
}

func toJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only for this package's own plain types
	}

	return string(b)
}

// IDs carry a letter that says what they name.
const (
	tokenID    = "t-"
	limitID    = "l-"
	approvalID = "a-"
)

func showID(prefix string, id int64) string { return prefix + strconv.FormatInt(id, 10) }

func parseID(prefix, s string) (int64, error) {
	digits, ok := strings.CutPrefix(s, prefix)

	id, err := strconv.ParseInt(digits, 10, 64)
	// t-01 would find t-1, and then be kept as a name that nothing has.
	if !ok || err != nil || showID(prefix, id) != s {
		return 0, fmt.Errorf("%s: %w", s, ErrNotFound)
	}

	return id, nil
}

var plainName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

func checkName(name string) error {
	if !plainName.MatchString(name) {
		return fmt.Errorf("%w: a name is lower-case letters, digits and hyphens", ErrInvalid)
	}

	return nil
}

func notFound(err error, what string) error {
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%s: %w", what, ErrNotFound)
	}

	return err
}

// Client is a service account's session, as its token shows it.
type Client struct {
	Account string
	Session string
	Token   string
	Machine string
}

// strictJSON reads what this package stored. It fails on a field it does not
// know: a newer version may have narrowed access with it.
func strictJSON(text string, into any) error {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()

	return dec.Decode(into)
}

// load reads everything a decision about the client depends on. For a request
// that is running, that includes what has run out or been spent since it was
// admitted, at now.
func load(ctx context.Context, q querier, c Client, now time.Time, running *Ticket) (policy.Request, error) {
	r := policy.Request{Now: now, Account: c.Account, Session: c.Session, Token: c.Token}

	id, err := parseID(tokenID, c.Token)
	if err != nil {
		return r, ErrUnauthenticated
	}

	var (
		until         int64
		state, grants string
	)

	err = q.QueryRowContext(ctx, `SELECT s.until, s.state, a.grants FROM tokens t
		JOIN sessions s ON s.id = t.session JOIN accounts a ON a.name = s.account
		WHERE t.id = ? AND t.revoked = 0 AND t.until > ? AND s.state != 'revoked'`, id, now.UnixMilli()).Scan(&until, &state, &grants)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrUnauthenticated
	}

	if err != nil {
		return r, err
	}

	// Once it was seen to run out it stays so, even if the clock is set back.
	if state == "open" || running != nil {
		r.SessionUntil = fromMillis(until)
	}

	if err = strictJSON(grants, &r.Grants); err != nil {
		return r, err
	}

	limits, err := limitsOn(ctx, q, c)
	if err != nil {
		return r, err
	}

	for _, l := range limits {
		r.Limits = append(r.Limits, l.policy())
	}

	r.Approvals, err = liveApprovals(ctx, q, c, now, running)

	return r, err
}
