-- Times are Unix milliseconds; 0 means none. Secrets are kept as SHA-256
-- hashes, which is enough because they are random, never chosen by a person.

CREATE TABLE logins (
	name       TEXT PRIMARY KEY,
	hash       TEXT NOT NULL UNIQUE,
	rights     TEXT NOT NULL, -- JSON list
	machine    TEXT NOT NULL, -- the only machine it works from
	created_at INTEGER NOT NULL
) STRICT;

CREATE TABLE accounts (
	name       TEXT PRIMARY KEY,
	hash       TEXT NOT NULL UNIQUE,
	session_ms INTEGER NOT NULL,
	machines   INTEGER NOT NULL DEFAULT 1, -- how many can use it at once
	grants     TEXT NOT NULL, -- JSON list
	created_at INTEGER NOT NULL
) STRICT;

CREATE TABLE sessions (
	id         TEXT PRIMARY KEY,
	account    TEXT NOT NULL REFERENCES accounts (name) ON DELETE CASCADE,
	opened_at  INTEGER NOT NULL,
	until      INTEGER NOT NULL,
	state      TEXT NOT NULL CHECK (state IN ('open', 'expired', 'revoked')),
	held_until INTEGER NOT NULL DEFAULT 0 -- how long its machine counts as one of the account's
) STRICT;

CREATE TABLE tokens (
	id      INTEGER PRIMARY KEY AUTOINCREMENT,
	hash    TEXT NOT NULL UNIQUE,
	session TEXT NOT NULL REFERENCES sessions (id) ON DELETE CASCADE,
	machine TEXT NOT NULL,
	until   INTEGER NOT NULL,
	revoked INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE TABLE limits (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	on_kind    TEXT NOT NULL,
	on_id      TEXT NOT NULL,
	stop       INTEGER NOT NULL,
	scope      TEXT NOT NULL, -- JSON
	set_by     TEXT NOT NULL,
	why        TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	until      INTEGER NOT NULL
) STRICT;

CREATE INDEX limits_by_target ON limits (on_kind, on_id);

CREATE TABLE approvals (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	account      TEXT NOT NULL,
	session      TEXT NOT NULL,
	machine      TEXT NOT NULL,
	needs        TEXT NOT NULL, -- JSON list
	details      TEXT NOT NULL, -- JSON, shortened once it has ended
	diff         TEXT NOT NULL, -- cleared once answered
	status       TEXT NOT NULL CHECK (status IN ('pending', 'allowed', 'refused', 'used', 'expired', 'revoked')),
	requested_at INTEGER NOT NULL,
	expires_at   INTEGER NOT NULL,
	answered_at  INTEGER NOT NULL DEFAULT 0,
	answered_by  TEXT NOT NULL DEFAULT '',
	once         INTEGER NOT NULL DEFAULT 0,
	until        INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE INDEX approvals_by_session ON approvals (session, status);

-- The record. Rows are added, and after a while the oldest are removed
-- (prune.go). An ID is never used again.
CREATE TABLE events (
	id      INTEGER PRIMARY KEY AUTOINCREMENT,
	at      INTEGER NOT NULL,
	type    TEXT NOT NULL,
	account TEXT NOT NULL,
	data    TEXT NOT NULL -- JSON
) STRICT;

CREATE INDEX events_by_account ON events (account, id);
CREATE INDEX events_by_type ON events (type, id);
CREATE INDEX events_by_time ON events (at);

-- How far the log has been pruned, in one row.
CREATE TABLE pruning (
	one     INTEGER PRIMARY KEY CHECK (one = 1),
	through INTEGER NOT NULL -- the newest event that was removed
) STRICT;

INSERT INTO pruning (one, through) VALUES (1, 0);
