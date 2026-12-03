package store

// migrations are applied in order; each runs once, in its own transaction.
// Never edit a released migration: append a new one.
var migrations = []string{
	// 1: initial schema
	`
CREATE TABLE meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE providers (
	id                    TEXT PRIMARY KEY,
	kind                  TEXT NOT NULL,
	domain                TEXT NOT NULL,
	state                 TEXT NOT NULL DEFAULT 'healthy',
	draining              INTEGER NOT NULL DEFAULT 0,
	quota_used            INTEGER NOT NULL DEFAULT 0,
	quota_total           INTEGER NOT NULL DEFAULT 0,
	quota_unlimited       INTEGER NOT NULL DEFAULT 0,
	quota_at              INTEGER NOT NULL DEFAULT 0,
	consecutive_failures  INTEGER NOT NULL DEFAULT 0,
	consecutive_successes INTEGER NOT NULL DEFAULT 0,
	first_failure_at      INTEGER NOT NULL DEFAULT 0,
	last_success_at       INTEGER NOT NULL DEFAULT 0,
	last_error            TEXT NOT NULL DEFAULT '',
	last_activity_at      INTEGER NOT NULL DEFAULT 0,
	added_at              INTEGER NOT NULL
);

CREATE TABLE chunks (
	id          BLOB PRIMARY KEY,
	plain_size  INTEGER NOT NULL,
	sealed_size INTEGER NOT NULL,
	digest      BLOB NOT NULL,
	k           INTEGER NOT NULL,
	m           INTEGER NOT NULL,
	gen         INTEGER NOT NULL DEFAULT 0,
	compressed  INTEGER NOT NULL,
	packed      INTEGER NOT NULL,
	created_at  INTEGER NOT NULL
);

CREATE TABLE shards (
	chunk_id    BLOB NOT NULL REFERENCES chunks(id) ON DELETE CASCADE,
	idx         INTEGER NOT NULL,
	provider_id TEXT NOT NULL,
	name        TEXT NOT NULL,
	size        INTEGER NOT NULL,
	checksum    BLOB NOT NULL,
	verified_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (chunk_id, idx)
);
CREATE INDEX shards_by_provider ON shards(provider_id);

CREATE TABLE files (
	id         INTEGER PRIMARY KEY,
	path       TEXT NOT NULL UNIQUE,
	size       INTEGER NOT NULL,
	mode       INTEGER NOT NULL,
	mtime      INTEGER NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);

-- extents reference chunks without cascade: a referenced chunk can never be
-- deleted, which protects against garbage-collection bugs.
CREATE TABLE extents (
	file_id  INTEGER NOT NULL REFERENCES files(id) ON DELETE CASCADE,
	seq      INTEGER NOT NULL,
	chunk_id BLOB NOT NULL REFERENCES chunks(id),
	off      INTEGER NOT NULL,
	len      INTEGER NOT NULL,
	PRIMARY KEY (file_id, seq)
);
CREATE INDEX extents_by_chunk ON extents(chunk_id);

CREATE TABLE small_files (
	id       BLOB PRIMARY KEY,
	chunk_id BLOB NOT NULL REFERENCES chunks(id) ON DELETE CASCADE,
	off      INTEGER NOT NULL,
	len      INTEGER NOT NULL
);
CREATE INDEX small_files_by_chunk ON small_files(chunk_id);

CREATE TABLE health_events (
	id          INTEGER PRIMARY KEY,
	provider_id TEXT NOT NULL,
	at          INTEGER NOT NULL,
	kind        TEXT NOT NULL,
	ok          INTEGER NOT NULL,
	detail      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX health_by_provider ON health_events(provider_id, at);

CREATE TABLE repair_queue (
	chunk_id    BLOB NOT NULL REFERENCES chunks(id) ON DELETE CASCADE,
	idx         INTEGER NOT NULL,
	reason      TEXT NOT NULL,
	enqueued_at INTEGER NOT NULL,
	attempts    INTEGER NOT NULL DEFAULT 0,
	next_at     INTEGER NOT NULL DEFAULT 0,
	last_error  TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (chunk_id, idx)
);

CREATE TABLE pending_deletes (
	provider_id TEXT NOT NULL,
	name        TEXT NOT NULL,
	enqueued_at INTEGER NOT NULL,
	PRIMARY KEY (provider_id, name)
);
`,
	// 2: alerts, scheduled job runs, confirmed web logins
	`
ALTER TABLE providers ADD COLUMN login_confirmed_at INTEGER NOT NULL DEFAULT 0;

CREATE TABLE alerts (
	key         TEXT PRIMARY KEY,
	severity    TEXT NOT NULL,
	title       TEXT NOT NULL,
	message     TEXT NOT NULL,
	provider_id TEXT NOT NULL DEFAULT '',
	first_at    INTEGER NOT NULL,
	last_at     INTEGER NOT NULL,
	notified_at INTEGER NOT NULL DEFAULT 0,
	resolved_at INTEGER NOT NULL DEFAULT 0,
	count       INTEGER NOT NULL DEFAULT 1
);

CREATE TABLE job_runs (
	name       TEXT PRIMARY KEY,
	last_start INTEGER NOT NULL DEFAULT 0,
	last_end   INTEGER NOT NULL DEFAULT 0,
	last_ok    INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	next_at    INTEGER NOT NULL DEFAULT 0
);
`,
}
