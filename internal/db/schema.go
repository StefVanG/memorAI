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
	`
CREATE TABLE records(
	row INTEGER PRIMARY KEY,
	kind TEXT NOT NULL CHECK(kind IN ('note','decision','lesson','rule')),
	key TEXT NOT NULL,
	scope TEXT NOT NULL DEFAULT 'global',
	text TEXT NOT NULL,                 -- note text / decision choice / lesson: what was tried / rule text
	question TEXT NOT NULL DEFAULT '',  -- decision
	reason TEXT NOT NULL DEFAULT '',    -- decision reason / lesson: why it failed or worked
	outcome TEXT NOT NULL DEFAULT '',   -- lesson
	conditions TEXT NOT NULL DEFAULT '',-- lesson
	why_changed TEXT NOT NULL DEFAULT '',
	source_class TEXT NOT NULL CHECK(source_class IN ('S1','S2','S3')),
	status TEXT NOT NULL CHECK(status IN ('verified','stated-unverified','disputed','superseded','retracted')),
	decided_by TEXT NOT NULL DEFAULT '',
	valid_from TEXT NOT NULL,
	valid_to TEXT,
	supersedes INTEGER REFERENCES records(row)
);
CREATE UNIQUE INDEX records_current ON records(kind, key, scope) WHERE status NOT IN ('superseded','retracted');
CREATE VIRTUAL TABLE records_fts USING fts5(key, text, question, reason, outcome, conditions, content='records', content_rowid='row');
CREATE TRIGGER records_ai AFTER INSERT ON records BEGIN
	INSERT INTO records_fts(rowid, key, text, question, reason, outcome, conditions)
		VALUES (new.row, new.key, new.text, new.question, new.reason, new.outcome, new.conditions);
END;
CREATE TRIGGER records_ad AFTER DELETE ON records BEGIN
	INSERT INTO records_fts(records_fts, rowid, key, text, question, reason, outcome, conditions)
		VALUES ('delete', old.row, old.key, old.text, old.question, old.reason, old.outcome, old.conditions);
END;
CREATE TRIGGER records_au AFTER UPDATE ON records BEGIN
	INSERT INTO records_fts(records_fts, rowid, key, text, question, reason, outcome, conditions)
		VALUES ('delete', old.row, old.key, old.text, old.question, old.reason, old.outcome, old.conditions);
	INSERT INTO records_fts(rowid, key, text, question, reason, outcome, conditions)
		VALUES (new.row, new.key, new.text, new.question, new.reason, new.outcome, new.conditions);
END;
ALTER TABLE review_items ADD COLUMN target TEXT NOT NULL DEFAULT 'fact';
ALTER TABLE review_items ADD COLUMN scope TEXT NOT NULL DEFAULT 'global';
ALTER TABLE review_items ADD COLUMN base_row INTEGER NOT NULL DEFAULT 0;
DROP INDEX review_open;
CREATE UNIQUE INDEX review_open ON review_items(target, fact_key, scope) WHERE state='open';
`,
	`
CREATE TABLE settings(
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`,
	`
CREATE TABLE coverage(
	source TEXT PRIMARY KEY,
	kind TEXT NOT NULL CHECK(kind IN ('session','file','repo')),
	adapter TEXT NOT NULL DEFAULT '',
	digest TEXT NOT NULL,
	state TEXT NOT NULL CHECK(state IN ('parsed','skipped','failed','pending')),
	reason TEXT NOT NULL DEFAULT '',
	units INTEGER NOT NULL DEFAULT 0,
	candidates INTEGER NOT NULL DEFAULT 0,
	dropped_certain INTEGER NOT NULL DEFAULT 0,
	dropped_uncertain INTEGER NOT NULL DEFAULT 0,
	scanned_at TEXT NOT NULL
);
`,
	`
CREATE TABLE mined(
	hash TEXT PRIMARY KEY,
	kind TEXT NOT NULL,
	scope TEXT NOT NULL,
	item_id INTEGER,
	state TEXT NOT NULL CHECK(state IN ('open','approved','rejected','duplicate')),
	first_seen TEXT NOT NULL
);
CREATE INDEX mined_open ON mined(state) WHERE state='open';
`,
	// Migration 6: the repo_commit evidence kind (phase 2, task 5).
	// SQLite cannot add a kind to a CHECK constraint in place, so the
	// table is rebuilt: the rows are copied with their ids, and no
	// index on evidence exists to recreate.
	`
CREATE TABLE evidence_new(
	id INTEGER PRIMARY KEY,
	record_tbl TEXT NOT NULL,
	record_row INTEGER NOT NULL,
	source_class TEXT NOT NULL,
	kind TEXT NOT NULL CHECK(kind IN ('statement','repo_file','home_file','session','repo_commit')),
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
INSERT INTO evidence_new(id, record_tbl, record_row, source_class, kind, repo_id, rel_path,
	adapter, session_fp, line_start, line_end, fingerprint, observed_at, summary, quote, agents_account)
	SELECT id, record_tbl, record_row, source_class, kind, repo_id, rel_path,
	adapter, session_fp, line_start, line_end, fingerprint, observed_at, summary, quote, agents_account
	FROM evidence;
DROP TABLE evidence;
ALTER TABLE evidence_new RENAME TO evidence;
`,
	// Migration 7: the pass-2 coverage table (phase 3, task 3). One
	// row per mined session fingerprint: its state, the locators and
	// counts (windows, requests, candidates, the items the parser
	// dropped, the secret spans the cleaning dropped), and the batch
	// the run that wrote it belongs to (batch quality, task 5).
	// Locators, not transcripts: no raw turn text.
	`
CREATE TABLE pass2(
	source TEXT PRIMARY KEY,
	digest TEXT NOT NULL,
	state TEXT NOT NULL CHECK(state IN ('summarized','failed','skipped')),
	reason TEXT NOT NULL DEFAULT '',
	windows INTEGER NOT NULL DEFAULT 0,
	requests INTEGER NOT NULL DEFAULT 0,
	candidates INTEGER NOT NULL DEFAULT 0,
	invalid INTEGER NOT NULL DEFAULT 0,
	dropped_certain INTEGER NOT NULL DEFAULT 0,
	dropped_uncertain INTEGER NOT NULL DEFAULT 0,
	batch INTEGER NOT NULL DEFAULT 0,
	scanned_at TEXT NOT NULL
);
`,
	// Migration 8: the batch column on review items (phase 3,
	// task 4): the batch the mine run that proposed the item
	// belongs to, set only for the model-mined items (proposer
	// memorai-model); 0 for everything else. The batch quality
	// (task 5) measures the model's batches, and a flagged batch
	// waits for the user.
	`
ALTER TABLE review_items ADD COLUMN batch INTEGER NOT NULL DEFAULT 0;
`,
	// Migration 9: the shared picture's understanding sections
	// (phase 4, task 2). A section is bound to the files it
	// describes: files holds one {path, hash} per bound file, the
	// hash being the content's sha256 (hex) when the writer last
	// read it. Sections are superseded, never deleted: the old row
	// keeps state='superseded' (or 'retired' with its reason) and
	// the new row links it through supersedes. Working notes only —
	// no FTS, no recall index: they never enter rules, brief or
	// recall (design 2026-11-20, §3.2).
	`
CREATE TABLE picture_sections(
	id INTEGER PRIMARY KEY,
	repo TEXT NOT NULL,
	title TEXT NOT NULL,
	files TEXT NOT NULL,
	text TEXT NOT NULL,
	writer TEXT NOT NULL,
	written_at TEXT NOT NULL,
	head TEXT NOT NULL,
	state TEXT NOT NULL CHECK(state IN ('current','superseded','retired')),
	supersedes INTEGER,
	reason TEXT NOT NULL DEFAULT ''
);
CREATE INDEX picture_sections_idx ON picture_sections(repo, state, title);
`,
	// Migration 10: the edges between repos, files and settings
	// (phase 5, task 1). An edge links an up end (the
	// producer/definer) to a down end (the consumer/user) with one of
	// the fixed relations; only verified edges are ever followed, a
	// missing edge is an unknown boundary, never "no impact"
	// (design §5). Every end carries evidence in the evidence table:
	// a repo_file row (line, whole-file fingerprint, cleaned quote)
	// for a file end, a statement row holding the user's note for a
	// whole-repo end (template edges only). Supersede or retract,
	// never delete (design §4); the unique index keeps one verified
	// row per seven-part key.
	`
CREATE TABLE edges(
	row integer primary key,
	up_repo TEXT NOT NULL,
	up_path TEXT NOT NULL DEFAULT '',
	up_setting TEXT NOT NULL DEFAULT '',
	up_line INTEGER NOT NULL DEFAULT 0,
	up_via TEXT NOT NULL DEFAULT '',
	down_repo TEXT NOT NULL,
	down_path TEXT NOT NULL DEFAULT '',
	down_setting TEXT NOT NULL DEFAULT '',
	down_line INTEGER NOT NULL DEFAULT 0,
	relation TEXT NOT NULL CHECK(relation IN ('image','template','setting')),
	note TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL CHECK(status IN ('verified','superseded','retracted')),
	source_class TEXT NOT NULL CHECK(source_class IN ('S1','S2','S3')),
	valid_from TEXT NOT NULL,
	valid_to TEXT,
	supersedes INTEGER REFERENCES edges(row),
	reason TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX edges_current ON edges(
	up_repo, up_path, up_setting, down_repo, down_path, down_setting, relation
) WHERE status='verified';
`,
	// Migration 11: the record's subjects (phase 5, task 5): the
	// files and settings the record is about, one string per subject
	// in the canonical <full-repo-id>:<path>[#SETTING] form (a
	// whole-repo subject is <full-repo-id>:), JSON in a text column.
	// The existing rows keep '[]' — they name no file — and the
	// impact's lesson matching reads the stored strings as memorAI
	// canonicalized them, never re-parsing them (design §5).
	`
ALTER TABLE records ADD COLUMN subjects TEXT NOT NULL DEFAULT '[]';
`,
	// Migration 12: the autonomy ledger (phase 4): every proposal
	// stores the bucket it belongs to — the seven-field key the
	// decision counts are grouped by — and every approval stores the
	// row the change wrote (result_tbl is the table, result_row the
	// row; "none"/0 when the approval changed nothing), so an undo
	// can find the row to compensate. The undos table is the
	// compensation log (an undone change keeps its row, the undo is
	// what says what happened to it). ledger_since marks when the
	// ledger starts counting: the clean-approval count only covers
	// what was decided after this database moved to this version.
	// Old items keep '' / '' / 0: they have no bucket, no approval
	// row to point at (phase 4, task 1).
	`
ALTER TABLE review_items ADD COLUMN bucket TEXT NOT NULL DEFAULT '';
ALTER TABLE review_items ADD COLUMN result_tbl TEXT NOT NULL DEFAULT '';
ALTER TABLE review_items ADD COLUMN result_row INTEGER NOT NULL DEFAULT 0;
CREATE TABLE undos(item_id INTEGER PRIMARY KEY REFERENCES review_items(id), at TEXT NOT NULL, reason TEXT NOT NULL);
INSERT OR IGNORE INTO settings(key, value) VALUES('ledger_since', strftime('%Y-%m-%dT%H:%M:%SZ','now'));
`,
	// Migration 13: the model that produced each pass2 row (review
	// finding 8): the configured model name for the endpoint
	// transport, or <agent>:<model> (or <agent>:default when the
	// agent block names no model) for the agent transport. A
	// summary is never attributed to its source history alone, and
	// the batch and coverage reports can name the model that
	// produced a batch of rows. Rows written before the column
	// exists keep the default '' — the model is unknown, not
	// recorded. The column is provenance, never an input to the
	// unchanged-digest shortcut (no re-mining).
	`
ALTER TABLE pass2 ADD COLUMN model TEXT NOT NULL DEFAULT '';
`,
	// Migration 14: the sightings table (v1, task 2): which agent
	// client reached memorAI (connected, the first message that
	// identifies the client to the MCP server) and which session
	// received a repo's rules (receiving, a session start). An
	// observation log, not memory: the row is overwritten in place
	// on the next sighting (WriteSighting, an unaudited write
	// alongside the tool call counts, WriteToolCall), and the table
	// never enters recall, brief or rules.
	`
CREATE TABLE sightings(client TEXT NOT NULL, kind TEXT NOT NULL, repo TEXT NOT NULL, at TEXT NOT NULL, PRIMARY KEY(client, kind, repo));
`,
	// Migration 15: the tool call counts (agent adoption, task 3):
	// how often each agent client called each memorai tool in each
	// repo, per UTC day. An observation count, not memory: counts
	// only — never arguments, results or text — the table never
	// enters recall, brief or rules, and rows older than 90 days
	// are pruned by the next write (WriteToolCall, an unaudited
	// write alongside the sightings, WriteSighting).
	`
CREATE TABLE tool_calls(client TEXT NOT NULL, repo TEXT NOT NULL, tool TEXT NOT NULL, day TEXT NOT NULL, n INTEGER NOT NULL, PRIMARY KEY(client, repo, tool, day));
`,
}

// SchemaV1 returns the migration-1 SQL. Exported for tests in other
// packages that create a version-1 database by hand before opening it
// with the current code (the migration-2 test in package records).
func SchemaV1() string { return migrations[0] }

// CurrentVersion returns the number of migrations: the PRAGMA
// user_version of a fully current database. Exported for the same
// tests: they build an old database by hand and expect the current
// version after opening it, without counting migrations themselves.
func CurrentVersion() int { return len(migrations) }
