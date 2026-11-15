package db

// migrations holds the schema, one entry per version. They are applied in
// order, each inside its own transaction, and PRAGMA user_version records
// how many have been applied, so a freshly opened database is always
// exactly len(migrations) versions current.
var migrations = []string{
	`
CREATE TABLE audit(
	id INTEGER PRIMARY KEY,
	at TEXT NOT NULL,
	actor TEXT NOT NULL,
	op TEXT NOT NULL,
	tbl TEXT NOT NULL,
	record_id TEXT NOT NULL,
	before TEXT,
	after TEXT
);

CREATE TABLE repos(
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	role TEXT NOT NULL DEFAULT 'unknown',
	remote TEXT NOT NULL DEFAULT '',
	path TEXT NOT NULL DEFAULT '',
	seen_at TEXT
);

CREATE TABLE facts(
	row INTEGER PRIMARY KEY,
	key TEXT NOT NULL,
	value TEXT NOT NULL,
	kind TEXT NOT NULL,
	scope TEXT NOT NULL DEFAULT 'global',
	source_class TEXT NOT NULL CHECK(source_class IN ('S1','S2','S3')),
	status TEXT NOT NULL CHECK(status IN ('verified','stated-unverified','disputed','superseded','retracted')),
	valid_from TEXT NOT NULL,
	valid_to TEXT,
	last_checked TEXT,
	supersedes INTEGER REFERENCES facts(row)
);

CREATE UNIQUE INDEX facts_current ON facts(key) WHERE status NOT IN ('superseded','retracted');

CREATE TABLE evidence(
	id INTEGER PRIMARY KEY,
	record_tbl TEXT NOT NULL,
	record_row INTEGER NOT NULL,
	source_class TEXT NOT NULL,
	kind TEXT NOT NULL CHECK(kind IN ('statement','repo_file','home_file','session')),
	repo_id TEXT,
	rel_path TEXT,
	adapter TEXT,
	session_fp TEXT,
	line_start INTEGER,
	line_end INTEGER,
	fingerprint TEXT,
	observed_at TEXT NOT NULL,
	summary TEXT NOT NULL,
	quote TEXT NOT NULL DEFAULT '',
	agents_account INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE copies(
	id INTEGER PRIMARY KEY,
	fact_key TEXT NOT NULL,
	repo_id TEXT NOT NULL,
	rel_path TEXT NOT NULL,
	pattern TEXT NOT NULL,
	UNIQUE(fact_key, repo_id, rel_path, pattern)
);

CREATE TABLE review_items(
	id INTEGER PRIMARY KEY,
	kind TEXT NOT NULL,
	fact_key TEXT NOT NULL,
	proposal TEXT NOT NULL,
	base_value TEXT NOT NULL DEFAULT '',
	proposer TEXT NOT NULL,
	created_at TEXT NOT NULL,
	state TEXT NOT NULL DEFAULT 'open' CHECK(state IN ('open','approved','rejected')),
	decided_by TEXT,
	decided_at TEXT,
	checked TEXT
);

CREATE UNIQUE INDEX review_open ON review_items(fact_key) WHERE state='open';
`,
}
