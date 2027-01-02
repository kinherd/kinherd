// SPDX-License-Identifier: Apache-2.0

// Package store is the hub's SQLite database (pure Go, modernc.org/sqlite): virtual keys, the audit trail and daily
// usage, and the model × device compatibility registry. Reads go straight to SQLite; audit and usage writes are
// batched by one background writer so a request never waits on the disk.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// Store is the open database.
type Store struct {
	db *sql.DB
	w  *writer

	ledgerMu sync.Mutex // serialises ledger transactions in this process (SQLite has one writer anyway)

	listCache listingCache // ListingsForModel (listings.go)

	// BudgetHook, when set, is called after every reservation of a key (placed, or refused by a budget) so budget
	// alerts can be checked. It must not block.
	BudgetHook func(keyID int64)
}

const schema = `
CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v TEXT NOT NULL);

CREATE TABLE IF NOT EXISTS keys (
  id           INTEGER PRIMARY KEY,
  name         TEXT NOT NULL,
  kind         TEXT NOT NULL CHECK (kind IN ('client','node')),
  prefix       TEXT NOT NULL,
  hash         TEXT NOT NULL UNIQUE,
  scopes       TEXT NOT NULL,
  rate_per_min INTEGER NOT NULL DEFAULT 0,
  daily_quota  INTEGER NOT NULL DEFAULT 0,
  enabled      INTEGER NOT NULL DEFAULT 1,
  created_at   INTEGER NOT NULL,
  last_used_at INTEGER,
  revoked_at   INTEGER
);
CREATE UNIQUE INDEX IF NOT EXISTS keys_name_active ON keys(name) WHERE revoked_at IS NULL;

CREATE TABLE IF NOT EXISTS audit (
  id         INTEGER PRIMARY KEY,
  ts         INTEGER NOT NULL,
  key_name   TEXT,
  ip         TEXT NOT NULL,
  method     TEXT NOT NULL,
  endpoint   TEXT NOT NULL,
  model      TEXT,
  node       TEXT,
  status     INTEGER NOT NULL,
  ms         INTEGER NOT NULL,
  bytes_in   INTEGER NOT NULL,
  bytes_out  INTEGER NOT NULL,
  request_id TEXT
);
CREATE INDEX IF NOT EXISTS audit_ts ON audit(ts);

CREATE TABLE IF NOT EXISTS usage_daily (
  day      TEXT NOT NULL,
  key_name TEXT NOT NULL,
  model    TEXT NOT NULL,
  requests INTEGER NOT NULL,
  errors   INTEGER NOT NULL,
  bytes_in INTEGER NOT NULL,
  ms_total INTEGER NOT NULL,
  PRIMARY KEY (day, key_name, model)
);

CREATE TABLE IF NOT EXISTS devices (
  id           INTEGER PRIMARY KEY,
  name         TEXT NOT NULL,
  manufacturer TEXT NOT NULL,
  model        TEXT NOT NULL,
  soc          TEXT NOT NULL DEFAULT '',
  os           TEXT NOT NULL DEFAULT '',
  ram_mb       INTEGER NOT NULL DEFAULT 0,
  accelerators TEXT NOT NULL DEFAULT '[]',
  notes        TEXT NOT NULL DEFAULT '',
  UNIQUE (manufacturer, model, soc, os)
);

CREATE TABLE IF NOT EXISTS models (
  id      TEXT NOT NULL,
  version TEXT NOT NULL,
  task    TEXT NOT NULL DEFAULT '',
  size_mb REAL NOT NULL DEFAULT 0,
  source  TEXT NOT NULL DEFAULT '',
  license TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (id, version)
);

CREATE TABLE IF NOT EXISTS results (
  id            INTEGER PRIMARY KEY,
  model_id      TEXT NOT NULL,
  model_version TEXT NOT NULL,
  device_id     INTEGER NOT NULL REFERENCES devices(id),
  backend       TEXT NOT NULL DEFAULT '',
  status        TEXT NOT NULL CHECK (status IN ('works','tweaks','fails')),
  p50_ms        REAL,
  p95_ms        REAL,
  accuracy      TEXT NOT NULL DEFAULT '',
  tweaks        TEXT NOT NULL DEFAULT '',
  notes         TEXT NOT NULL DEFAULT '',
  source        TEXT NOT NULL CHECK (source IN ('auto','manual')),
  submitted_by  TEXT NOT NULL DEFAULT '',
  created_at    INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS results_model ON results(model_id, model_version);
CREATE INDEX IF NOT EXISTS results_device ON results(device_id);
`

// Option changes how Open opens the database.
type Option func(*options)

type options struct{ driver string }

// WithDriver opens the database with this registered database/sql driver instead of "sqlite": one around it that sees
// every statement, for tests.
func WithDriver(name string) Option { return func(o *options) { o.driver = name } }

// Open opens (creating if needed) the database at path and starts the audit writer. jsonlPath, when set, also
// appends every audit entry there as one JSON line.
func Open(path, jsonlPath string, opts ...Option) (*Store, error) {
	o := options{driver: "sqlite"}
	for _, f := range opts {
		f(&o)
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("store: %w", err)
		}
	}
	// _txlock=immediate: transactions take the write lock at BEGIN (waiting up to busy_timeout). A deferred
	// transaction that reads and then writes fails at once with SQLITE_BUSY when another connection wrote in
	// between (WAL snapshot upgrade), which dropped ledger settlements of direct uses under load.
	// journal_size_limit: after a large write or a backup the WAL file shrinks back to 64 MB at the next checkpoint.
	// temp_store(2): sorts stay in memory. A large one (a new index, a year of usage) otherwise needs a temporary
	// file, and in a read-only container only /data is writable, which SQLite does not try.
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_pragma=journal_size_limit(67108864)&_pragma=temp_store(2)&_txlock=immediate"
	db, err := sql.Open(o.driver, dsn)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(8) // a new connection sets its pragmas and reads the schema: keep them (Go's default is 2)
	if _, err := db.Exec(schema + waitlistSchema + recipeSchema + pairingSchema + approvalSchema + ticketSchema + ownerSchema + listingSchema + marketSchema + teamSchema + budgetSchema + probeSchema + trustSchema + revocationSchema + accountSchema + groupSchema + provisionSchema + registryModSchema + eventsSchema + exportSchema + creditsSchema + creditReportsSchema + creditPricesSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: schema: %w", err)
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: migrate: %w", err)
	}
	if err := migrateRegistry(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: migrate registry: %w", err)
	}
	if err := migrateBudget(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: migrate budgets: %w", err)
	}
	if err := keepDeviceAuthNumber(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: device request number: %w", err)
	}
	s := &Store{db: db}
	if err := s.seedMarket(); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: market: %w", err)
	}
	if err := migrateCredits(db); err != nil { // credits_migrate.go: after the market's seed rows exist
		db.Close()
		return nil, fmt.Errorf("store: migrate credits: %w", err)
	}
	w, err := newWriter(db, jsonlPath)
	if err != nil {
		db.Close()
		return nil, err
	}
	s.w = w
	return s, nil
}

// Ping checks the database answers (for /readyz).
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// Flush waits until every audit entry recorded so far is written.
func (s *Store) Flush() { s.w.flush() }

// Close flushes pending writes and closes the database.
func (s *Store) Close() error {
	s.w.close()
	return s.db.Close()
}

// HasKeys reports whether the database holds an API key or node token that is not revoked.
func (s *Store) HasKeys() (bool, error) {
	var has bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM keys WHERE revoked_at IS NULL)`).Scan(&has)
	return has, err
}

// DB exposes the handle for tests.
func (s *Store) DB() *sql.DB { return s.db }

// columns added after the first release: table → column → definition. Added when missing.
var addedColumns = []struct{ table, column, def string }{
	{"audit", "source", "TEXT"},
	{"usage_daily", "tickets", "INTEGER NOT NULL DEFAULT 0"},
	{"usage_daily", "direct", "INTEGER NOT NULL DEFAULT 0"},
	{"usage_daily", "direct_errors", "INTEGER NOT NULL DEFAULT 0"},
	{"usage_daily", "direct_bytes_in", "INTEGER NOT NULL DEFAULT 0"},
	{"usage_daily", "direct_ms_total", "INTEGER NOT NULL DEFAULT 0"},
	// Marketplace: every existing key belongs to owner 1 ("home").
	{"keys", "owner_id", "INTEGER NOT NULL DEFAULT 1"},
	// Accounts (docs/ACCOUNTS.md): the account that approved a device request owns the node it pairs.
	{"device_auth", "owner_id", "INTEGER"},
	// Accounts: when the session last proved the person (sign-in, recovery code, passkey confirmation).
	{"account_sessions", "reauth_at", "INTEGER NOT NULL DEFAULT 0"},
	{"keys", "routing", "TEXT NOT NULL DEFAULT 'balanced'"},
	{"keys", "max_price", "INTEGER"},
	// Key reach: every existing key is limited to its owner's own nodes.
	{"keys", "reach", "TEXT NOT NULL DEFAULT 'own'"},
	// Local only (docs/SERVER.md): existing keys keep every path (off).
	{"keys", "local", "INTEGER NOT NULL DEFAULT 0"},
	// Trusted groups (docs/GROUPS.md): the key may use devices shared with its owner.
	{"keys", "shared", "INTEGER NOT NULL DEFAULT 0"},
	// How each audited request was served (ipc | direct-lan | hub-lan | hub-public | direct-public | cloud-provider).
	{"audit", "path", "TEXT"},
	{"direct_tickets", "price", "INTEGER NOT NULL DEFAULT 0"},
	{"direct_tickets", "listing_id", "INTEGER NOT NULL DEFAULT 0"},
	{"direct_tickets", "uses", "INTEGER NOT NULL DEFAULT 1"},
	{"direct_tickets", "rpk", "TEXT NOT NULL DEFAULT ''"},
	{"holds", "unverified", "INTEGER NOT NULL DEFAULT 0"},
	{"usage_daily", "routes", "INTEGER NOT NULL DEFAULT 0"},
	// Catalogue metadata for the device estimator (docs/DEVICE_PROBE.md).
	{"models", "memory_mb", "INTEGER NOT NULL DEFAULT 0"},
	{"models", "runtime", "TEXT NOT NULL DEFAULT ''"},
	{"models", "accelerators", "TEXT NOT NULL DEFAULT ''"},
	{"models", "compute", "TEXT NOT NULL DEFAULT ''"},
	// Public benchmark registry (docs/DEVICE_PROBE.md): who submitted (k-anonymity), how, and moderation.
	{"results", "owner_id", "INTEGER NOT NULL DEFAULT 1"},
	{"results", "via", "TEXT NOT NULL DEFAULT ''"},
	{"results", "hidden", "INTEGER NOT NULL DEFAULT 0"},
	{"results", "key_id", "INTEGER NOT NULL DEFAULT 0"},
	{"devices", "provenance", "TEXT NOT NULL DEFAULT 'node'"},
	// Owner of the node that reported a recipe status (registry device scoping; migrateRecipeOwners backfills).
	{"recipe_status", "owner_id", "INTEGER NOT NULL DEFAULT 0"},
	// Public benchmark registry: the operator vouches for an account before it counts toward k.
	{"owners", "registry_trusted", "INTEGER NOT NULL DEFAULT 0"},
	// Usage per account (docs/SERVER.md, "Usage"): the owner of the key, and the response bytes the hub sent and
	// nodes reported. Rows written before these columns existed get their owner from the key (backfillOwners).
	{"audit", "owner_id", "INTEGER"},
	{"usage_daily", "owner_id", "INTEGER NOT NULL DEFAULT 0"},
	{"usage_daily", "bytes_out", "INTEGER NOT NULL DEFAULT 0"},
	{"usage_daily", "direct_bytes_out", "INTEGER NOT NULL DEFAULT 0"},
	// Invites for one handle (docs/ACCOUNTS.md, "Invites"): "" = any handle.
	{"invites", "handle", "TEXT NOT NULL DEFAULT ''"},
	// Per-account caps (docs/ACCOUNTS.md, "Limits"): relayed bytes per month and requests in flight; 0 = none.
	{"account_limits", "monthly_bytes", "INTEGER NOT NULL DEFAULT 0"},
	{"account_limits", "max_in_flight", "INTEGER NOT NULL DEFAULT 0"},
	// Account pairing codes (docs/ACCOUNTS.md): the account that created a code owns the node it pairs; NULL = the
	// operator's code, as every code before this column was.
	{"pairings", "owner_id", "INTEGER"},
}

func migrate(db *sql.DB) error {
	for _, c := range addedColumns {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=?`, c.table, c.column).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := db.Exec(`ALTER TABLE ` + c.table + ` ADD COLUMN ` + c.column + ` ` + c.def); err != nil {
				return fmt.Errorf("%s.%s: %w", c.table, c.column, err)
			}
		}
	}
	if err := backfillOwners(db); err != nil {
		return fmt.Errorf("owner backfill: %w", err)
	}
	if err := migrateRecipeOwners(db); err != nil {
		return fmt.Errorf("recipe status owners: %w", err)
	}
	if err := usageOwnerKey(db); err != nil {
		return fmt.Errorf("usage owner key: %w", err)
	}
	if err := recipeStatusRevoked(db); err != nil {
		return fmt.Errorf("recipe status revoked: %w", err)
	}
	// Indexes on columns the list above adds: created here, after the columns exist, never in the schema strings
	// (an older database would fail to open). keys_owner serves the owner-scoped key reads (some run under the
	// authenticator's lock), direct_uses_at the hourly prune of direct uses.
	for _, q := range []string{
		`CREATE INDEX IF NOT EXISTS usage_daily_owner ON usage_daily(owner_id, day)`,
		`CREATE INDEX IF NOT EXISTS keys_owner ON keys(owner_id, kind)`,
		`CREATE INDEX IF NOT EXISTS direct_uses_at ON direct_uses(at)`,
	} {
		if _, err := db.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

// ownerOfName is the owner of the key a usage or audit row names, used only by the one-time backfill: the owner
// when every key ever given that name (active or revoked) belongs to one owner; the admin key's rows (no key row
// of that name) are the operator's (HomeOwner). Anything else (a name reused by several owners, or no key) is 0
// and stays 0: such rows are never attributed to an owner later.
const ownerOfName = `CASE (SELECT COUNT(DISTINCT k.owner_id) FROM keys k WHERE k.name=%[1]s)
	WHEN 1 THEN (SELECT k.owner_id FROM keys k WHERE k.name=%[1]s LIMIT 1)
	WHEN 0 THEN CASE WHEN %[1]s='admin' THEN 1 ELSE 0 END
	ELSE 0 END`

// backfillOwners fills owner_id of audit and usage rows written before the column existed, once (meta flag).
func backfillOwners(db *sql.DB) error {
	var done int
	if err := db.QueryRow(`SELECT COUNT(*) FROM meta WHERE k='migrate.owners'`).Scan(&done); err != nil || done > 0 {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.Exec(`UPDATE usage_daily SET owner_id=` + fmt.Sprintf(ownerOfName, "usage_daily.key_name") + ` WHERE owner_id=0`); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE audit SET owner_id=NULLIF(` + fmt.Sprintf(ownerOfName, "audit.key_name") + `,0) WHERE owner_id IS NULL AND key_name IS NOT NULL`); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO meta(k,v) VALUES('migrate.owners','1')`); err != nil {
		return err
	}
	return tx.Commit()
}

// recipeStatusRevoked lets recipe_status hold "revoked" (a removed key or a revocation list, docs/REVOCATION.md).
// SQLite cannot change a CHECK constraint in place: the table is rebuilt once, in one transaction, from its own
// definition with the wider check.
func recipeStatusRevoked(db *sql.DB) error {
	var def string
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='recipe_status'`).Scan(&def); err != nil {
		return err
	}
	const old, wide = `'applied','failed','skipped')`, `'applied','failed','skipped','revoked')`
	if strings.Contains(def, wide) || !strings.Contains(def, old) {
		return nil
	}
	rows, err := db.Query(`SELECT name FROM pragma_table_info('recipe_status')`)
	if err != nil {
		return err
	}
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			rows.Close()
			return err
		}
		cols = append(cols, c)
	}
	rows.Close()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	list := strings.Join(cols, ",")
	create := strings.Replace(strings.Replace(def, old, wide, 1), "recipe_status", "recipe_status_new", 1)
	for _, q := range []string{
		create,
		`INSERT INTO recipe_status_new(` + list + `) SELECT ` + list + ` FROM recipe_status`,
		`DROP TABLE recipe_status`,
		`ALTER TABLE recipe_status_new RENAME TO recipe_status`,
		`CREATE INDEX IF NOT EXISTS recipe_status_recipe ON recipe_status(recipe_id)`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// usageOwnerKey makes owner_id part of usage_daily's primary key (day, key_name, model, owner_id), so rows of
// two owners never merge, even when a key name is used by one owner after another's key of that name was
// revoked. SQLite cannot change a primary key in place: the table is rebuilt once, in one transaction.
func usageOwnerKey(db *sql.DB) error {
	var inPK int
	if err := db.QueryRow(`SELECT pk FROM pragma_table_info('usage_daily') WHERE name='owner_id'`).Scan(&inPK); err != nil || inPK > 0 {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	const cols = `day,key_name,model,requests,errors,bytes_in,ms_total,tickets,direct,direct_errors,direct_bytes_in,direct_ms_total,routes,owner_id,bytes_out,direct_bytes_out`
	for _, q := range []string{
		`DROP INDEX IF EXISTS usage_daily_owner`,
		`CREATE TABLE usage_daily_new (
		  day TEXT NOT NULL, key_name TEXT NOT NULL, model TEXT NOT NULL,
		  requests INTEGER NOT NULL, errors INTEGER NOT NULL, bytes_in INTEGER NOT NULL, ms_total INTEGER NOT NULL,
		  tickets INTEGER NOT NULL DEFAULT 0, direct INTEGER NOT NULL DEFAULT 0, direct_errors INTEGER NOT NULL DEFAULT 0,
		  direct_bytes_in INTEGER NOT NULL DEFAULT 0, direct_ms_total INTEGER NOT NULL DEFAULT 0, routes INTEGER NOT NULL DEFAULT 0,
		  owner_id INTEGER NOT NULL DEFAULT 0, bytes_out INTEGER NOT NULL DEFAULT 0, direct_bytes_out INTEGER NOT NULL DEFAULT 0,
		  PRIMARY KEY (day, key_name, model, owner_id))`,
		`INSERT INTO usage_daily_new(` + cols + `) SELECT ` + cols + ` FROM usage_daily`,
		`DROP TABLE usage_daily`,
		`ALTER TABLE usage_daily_new RENAME TO usage_daily`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return tx.Commit()
}
