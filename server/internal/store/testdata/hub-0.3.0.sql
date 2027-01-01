BEGIN TRANSACTION;
CREATE TABLE account_enrolments (
  id         INTEGER PRIMARY KEY,
  user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  hash       TEXT NOT NULL UNIQUE,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  used_at    INTEGER
);
CREATE TABLE account_events (
  id       INTEGER PRIMARY KEY,
  ts       INTEGER NOT NULL,
  owner_id INTEGER,
  actor    TEXT NOT NULL CHECK (actor IN ('account','admin','system')),
  event    TEXT NOT NULL,
  ip       TEXT NOT NULL DEFAULT '',
  detail   TEXT NOT NULL DEFAULT ''
);
CREATE TABLE account_limits (
  owner_id     INTEGER PRIMARY KEY REFERENCES owners(id),
  max_keys     INTEGER NOT NULL,
  max_nodes    INTEGER NOT NULL,
  rate_per_min INTEGER NOT NULL,
  daily_quota  INTEGER NOT NULL
, monthly_bytes INTEGER NOT NULL DEFAULT 0, max_in_flight INTEGER NOT NULL DEFAULT 0);
INSERT INTO "account_limits" VALUES(2,9,9,0,0,0,0);
CREATE TABLE account_sessions (
  hash       TEXT PRIMARY KEY,
  user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  csrf       TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  last_seen  INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  ip         TEXT NOT NULL DEFAULT '',
  user_agent TEXT NOT NULL DEFAULT ''
, reauth_at INTEGER NOT NULL DEFAULT 0);
CREATE TABLE alert_configs (
  owner_id    INTEGER PRIMARY KEY REFERENCES owners(id),
  thresholds  TEXT NOT NULL,
  webhook_url TEXT NOT NULL DEFAULT '',
  format      TEXT NOT NULL DEFAULT 'json' CHECK (format IN ('json','slack')),
  enabled     INTEGER NOT NULL DEFAULT 1,
  updated_at  INTEGER NOT NULL
);
CREATE TABLE alerts_fired (
  scope        TEXT NOT NULL CHECK (scope IN ('key','team')),
  scope_id     INTEGER NOT NULL,
  window_start INTEGER NOT NULL,
  threshold    INTEGER NOT NULL,
  fired_at     INTEGER NOT NULL,
  spent        INTEGER NOT NULL,
  max_budget   INTEGER NOT NULL,
  PRIMARY KEY (scope, scope_id, window_start, threshold)
);
CREATE TABLE audit (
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
, source TEXT, path TEXT, owner_id INTEGER);
INSERT INTO "audit" VALUES(1,1798747071543,'alice.k','','POST','/x','m',NULL,200,0,0,0,NULL,NULL,NULL,NULL);
CREATE TABLE device_auth (
  id           INTEGER PRIMARY KEY,
  device_hash  TEXT NOT NULL UNIQUE,
  user_hash    TEXT NOT NULL UNIQUE,
  name         TEXT NOT NULL DEFAULT '',
  device       TEXT NOT NULL DEFAULT '',
  ip           TEXT NOT NULL DEFAULT '',
  created_at   INTEGER NOT NULL,
  expires_at   INTEGER NOT NULL,
  interval_sec INTEGER NOT NULL,
  last_poll    INTEGER,
  status       TEXT NOT NULL CHECK (status IN ('pending','approved','denied','consumed')),
  key_id       INTEGER,
  node_name    TEXT NOT NULL DEFAULT ''
, owner_id INTEGER);
CREATE TABLE devices (
  id           INTEGER PRIMARY KEY,
  name         TEXT NOT NULL,
  manufacturer TEXT NOT NULL,
  model        TEXT NOT NULL,
  soc          TEXT NOT NULL DEFAULT '',
  os           TEXT NOT NULL DEFAULT '',
  ram_mb       INTEGER NOT NULL DEFAULT 0,
  accelerators TEXT NOT NULL DEFAULT '[]',
  notes        TEXT NOT NULL DEFAULT '', provenance TEXT NOT NULL DEFAULT 'node',
  UNIQUE (manufacturer, model, soc, os)
);
CREATE TABLE direct_tickets (
  jti         TEXT PRIMARY KEY,
  key_id      INTEGER NOT NULL,
  key_name    TEXT NOT NULL,
  node        TEXT NOT NULL,
  model       TEXT NOT NULL,
  version     TEXT NOT NULL DEFAULT '',
  issued_at   INTEGER NOT NULL,
  expires_at  INTEGER NOT NULL,
  reported_at INTEGER
, price INTEGER NOT NULL DEFAULT 0, listing_id INTEGER NOT NULL DEFAULT 0, uses INTEGER NOT NULL DEFAULT 1, rpk TEXT NOT NULL DEFAULT '');
CREATE TABLE direct_uses (
  jti TEXT NOT NULL,
  seq INTEGER NOT NULL,
  at  INTEGER NOT NULL,
  PRIMARY KEY (jti, seq)
);
CREATE TABLE events (
  seq          INTEGER PRIMARY KEY AUTOINCREMENT,
  id           TEXT NOT NULL UNIQUE,
  type         TEXT NOT NULL,
  owner_id     INTEGER NOT NULL,
  created_at   INTEGER NOT NULL,
  body         TEXT NOT NULL,
  attempts     INTEGER NOT NULL DEFAULT 0,
  next_at      INTEGER NOT NULL DEFAULT 0,
  last_status  INTEGER NOT NULL DEFAULT 0,
  delivered_at INTEGER,
  failed_at    INTEGER
);
CREATE TABLE group_members (
  group_id   INTEGER NOT NULL REFERENCES groups_(id) ON DELETE CASCADE,
  owner_id   INTEGER NOT NULL REFERENCES owners(id),
  status     TEXT NOT NULL CHECK (status IN ('invited','active')),
  invited_at INTEGER NOT NULL,
  joined_at  INTEGER,
  PRIMARY KEY (group_id, owner_id)
);
CREATE TABLE group_shares (
  group_id INTEGER NOT NULL REFERENCES groups_(id) ON DELETE CASCADE,
  key_id   INTEGER NOT NULL REFERENCES keys(id),
  models   TEXT NOT NULL DEFAULT '*',
  PRIMARY KEY (group_id, key_id)
);
CREATE TABLE groups_ (
  id         INTEGER PRIMARY KEY,
  owner_id   INTEGER NOT NULL REFERENCES owners(id),
  name       TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  UNIQUE (owner_id, name)
);
CREATE TABLE holds (
  id            INTEGER PRIMARY KEY,
  ref           TEXT NOT NULL UNIQUE,
  base_ref      TEXT NOT NULL,
  buyer_owner   INTEGER NOT NULL,
  key_id        INTEGER NOT NULL,
  key_name      TEXT NOT NULL,
  model         TEXT NOT NULL,
  source        TEXT NOT NULL CHECK (source IN ('relay','direct')),
  amount        INTEGER NOT NULL CHECK (amount > 0),
  fee_bps       INTEGER NOT NULL,
  state         TEXT NOT NULL CHECK (state IN ('held','captured','refunded')),
  created_at    INTEGER NOT NULL,
  expires_at    INTEGER NOT NULL,
  settled_at    INTEGER,
  seller_owner  INTEGER NOT NULL DEFAULT 0,
  node          TEXT NOT NULL DEFAULT '',
  listing_id    INTEGER NOT NULL DEFAULT 0,
  base_price    INTEGER NOT NULL DEFAULT 0,
  per_sec       INTEGER NOT NULL DEFAULT 0,
  captured      INTEGER NOT NULL DEFAULT 0,
  fee           INTEGER NOT NULL DEFAULT 0,
  uses          INTEGER NOT NULL DEFAULT 1,
  unit          INTEGER NOT NULL DEFAULT 0,
  consumed      INTEGER NOT NULL DEFAULT 0,
  charged_uses  INTEGER NOT NULL DEFAULT 0,
  unverified    INTEGER NOT NULL DEFAULT 0
, team_id INTEGER NOT NULL DEFAULT 0);
INSERT INTO "holds" VALUES(1,'h1','h1',2,1,'alice.k','m','relay',10000000,1500,'captured',1798747071542,1798750671542,1798747071542,3,'',0,0,0,10000000,1500000,1,10000000,1,1,0,0);
INSERT INTO "holds" VALUES(2,'h2','h2',2,1,'alice.k','m','relay',10000000,1500,'held',1798747071542,1798750671542,NULL,0,'',0,0,0,0,0,1,10000000,0,0,0,0);
CREATE TABLE imported_nodes (
  id          INTEGER PRIMARY KEY,
  owner_id    INTEGER NOT NULL REFERENCES owners(id),
  name        TEXT NOT NULL,
  alg         TEXT NOT NULL DEFAULT '',
  pub         TEXT NOT NULL DEFAULT '',
  fingerprint TEXT NOT NULL DEFAULT '',
  models      TEXT NOT NULL DEFAULT '[]',
  created_at  INTEGER NOT NULL,
  imported_at INTEGER NOT NULL,
  UNIQUE (owner_id, name)
);
CREATE TABLE invites (
  id         INTEGER PRIMARY KEY,
  hash       TEXT NOT NULL UNIQUE,
  note       TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  uses_left  INTEGER NOT NULL CHECK (uses_left >= 0),
  revoked_at INTEGER,
  handle     TEXT NOT NULL DEFAULT ''
);
CREATE TABLE key_limits (
  key_id        INTEGER PRIMARY KEY REFERENCES keys(id),
  team_id       INTEGER REFERENCES teams(id),
  max_budget    INTEGER CHECK (max_budget IS NULL OR max_budget >= 0),
  budget_period TEXT NOT NULL DEFAULT 'none' CHECK (budget_period IN ('none','daily','weekly','monthly')),
  tpm_limit     INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE keys (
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
, owner_id INTEGER NOT NULL DEFAULT 1, routing TEXT NOT NULL DEFAULT 'balanced', max_price INTEGER, reach TEXT NOT NULL DEFAULT 'own', local INTEGER NOT NULL DEFAULT 0, shared INTEGER NOT NULL DEFAULT 0);
INSERT INTO "keys" VALUES(1,'alice.k','client','sk-aigw-qoBy','34e550673db06b56fc61552383a7e8254528fe5aeb232a10b4f0abf9f7708d2c','["*"]',0,0,1,1798747071542,1798747071543,NULL,2,'balanced',NULL,'own',0,0);
CREATE TABLE ledger_accounts (
  id       INTEGER PRIMARY KEY,
  kind     TEXT NOT NULL CHECK (kind IN ('wallet','platform','holds','issuance')),
  owner_id INTEGER NOT NULL DEFAULT 0,
  balance  INTEGER NOT NULL DEFAULT 0 CHECK (kind = 'issuance' OR balance >= 0),
  UNIQUE (kind, owner_id)
);
INSERT INTO "ledger_accounts" VALUES(1,'issuance',0,-100000000);
INSERT INTO "ledger_accounts" VALUES(2,'platform',0,1500000);
INSERT INTO "ledger_accounts" VALUES(3,'holds',0,10000000);
INSERT INTO "ledger_accounts" VALUES(4,'wallet',1,0);
INSERT INTO "ledger_accounts" VALUES(5,'wallet',2,80000000);
INSERT INTO "ledger_accounts" VALUES(6,'wallet',3,8500000);
CREATE TABLE ledger_entries (
  id         INTEGER PRIMARY KEY,
  tx_id      INTEGER NOT NULL REFERENCES ledger_tx(id),
  account_id INTEGER NOT NULL REFERENCES ledger_accounts(id),
  amount     INTEGER NOT NULL,
  created_at INTEGER NOT NULL
);
INSERT INTO "ledger_entries" VALUES(1,1,1,-100000000,1798747071542);
INSERT INTO "ledger_entries" VALUES(2,1,5,100000000,1798747071542);
INSERT INTO "ledger_entries" VALUES(3,2,5,-10000000,1798747071542);
INSERT INTO "ledger_entries" VALUES(4,2,3,10000000,1798747071542);
INSERT INTO "ledger_entries" VALUES(5,3,5,-10000000,1798747071542);
INSERT INTO "ledger_entries" VALUES(6,3,3,10000000,1798747071542);
INSERT INTO "ledger_entries" VALUES(7,4,3,-10000000,1798747071542);
INSERT INTO "ledger_entries" VALUES(8,4,6,8500000,1798747071542);
INSERT INTO "ledger_entries" VALUES(9,4,2,1500000,1798747071542);
CREATE TABLE ledger_tx (
  id         INTEGER PRIMARY KEY,
  kind       TEXT NOT NULL CHECK (kind IN ('grant','reserve','capture','refund')),
  ref        TEXT NOT NULL UNIQUE,
  hold_id    INTEGER,
  memo       TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
INSERT INTO "ledger_tx" VALUES(1,'grant','grant:g',NULL,'',1798747071542);
INSERT INTO "ledger_tx" VALUES(2,'reserve','reserve:h1',1,'m',1798747071542);
INSERT INTO "ledger_tx" VALUES(3,'reserve','reserve:h2',2,'m',1798747071542);
INSERT INTO "ledger_tx" VALUES(4,'capture','capture:h1',1,'m',1798747071542);
CREATE TABLE listings (
  id            INTEGER PRIMARY KEY,
  owner_id      INTEGER NOT NULL REFERENCES owners(id),
  node          TEXT NOT NULL,
  model         TEXT NOT NULL,
  price         INTEGER NOT NULL CHECK (price >= 0),
  price_per_sec INTEGER NOT NULL DEFAULT 0 CHECK (price_per_sec >= 0),
  enabled       INTEGER NOT NULL DEFAULT 1,
  visibility    TEXT NOT NULL CHECK (visibility IN ('private','market')),
  updated_at    INTEGER NOT NULL,
  UNIQUE (node, model)
);
CREATE TABLE meta (k TEXT PRIMARY KEY, v TEXT NOT NULL);
INSERT INTO "meta" VALUES('migrate.owners','1');
INSERT INTO "meta" VALUES('migrate.recipe_owners','1');
INSERT INTO "meta" VALUES('registry_backfill_v2','1');
CREATE TABLE models (
  id      TEXT NOT NULL,
  version TEXT NOT NULL,
  task    TEXT NOT NULL DEFAULT '',
  size_mb REAL NOT NULL DEFAULT 0,
  source  TEXT NOT NULL DEFAULT '',
  license TEXT NOT NULL DEFAULT '', memory_mb INTEGER NOT NULL DEFAULT 0, runtime TEXT NOT NULL DEFAULT '', accelerators TEXT NOT NULL DEFAULT '', compute TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (id, version)
);
CREATE TABLE node_approvals (
  key_id     INTEGER PRIMARY KEY,
  node_name  TEXT NOT NULL,
  status     TEXT NOT NULL CHECK (status IN ('pending','approved','rejected')),
  source     TEXT NOT NULL,
  device     TEXT NOT NULL DEFAULT '',
  ip         TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  decided_at INTEGER
);
CREATE TABLE node_device_keys (
  key_id      INTEGER PRIMARY KEY REFERENCES keys(id),
  alg         TEXT NOT NULL,
  pub         TEXT NOT NULL,
  fingerprint TEXT NOT NULL,
  seen_at     INTEGER NOT NULL
);
CREATE TABLE node_probes (
  node         TEXT PRIMARY KEY,
  key_id       INTEGER NOT NULL,
  probe        TEXT NOT NULL,
  class_key    TEXT NOT NULL DEFAULT '',
  excluded     INTEGER NOT NULL DEFAULT 0,
  received_at  INTEGER NOT NULL
);
CREATE TABLE owners (
  id         INTEGER PRIMARY KEY,
  name       TEXT NOT NULL UNIQUE,
  created_at INTEGER NOT NULL
, registry_trusted INTEGER NOT NULL DEFAULT 0);
INSERT INTO "owners" VALUES(1,'home',1798747071541,0);
INSERT INTO "owners" VALUES(2,'alice',1798747071541,0);
INSERT INTO "owners" VALUES(3,'bob',1798747071541,0);
CREATE TABLE pairings (
  id         INTEGER PRIMARY KEY,
  code_hash  TEXT NOT NULL UNIQUE,
  name       TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  used_at    INTEGER,
  key_id     INTEGER,
  node_name  TEXT NOT NULL DEFAULT '',
  device     TEXT NOT NULL DEFAULT ''
);
CREATE TABLE passkeys (
  id            INTEGER PRIMARY KEY,
  user_id       INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  credential_id BLOB NOT NULL UNIQUE,
  data          BLOB NOT NULL,
  name          TEXT NOT NULL DEFAULT '',
  created_at    INTEGER NOT NULL,
  last_used_at  INTEGER
);
INSERT INTO "passkeys" VALUES(1,1,X'63',X'64','Passkey',1798747071541,NULL);
CREATE TABLE recipe_status (
  id             INTEGER PRIMARY KEY,
  recipe_id      TEXT NOT NULL,
  recipe_version INTEGER NOT NULL,
  node           TEXT NOT NULL,
  device_id      INTEGER REFERENCES devices(id),
  status         TEXT NOT NULL CHECK (status IN ('applied','failed','skipped')),
  notes          TEXT NOT NULL DEFAULT '',
  created_at     INTEGER NOT NULL, owner_id INTEGER NOT NULL DEFAULT 0,
  UNIQUE (recipe_id, recipe_version, node)
);
INSERT INTO "recipe_status" VALUES(1,'r',1,'n',NULL,'applied','',1798747071543,1);
CREATE TABLE recipes (
  id         TEXT NOT NULL,
  version    INTEGER NOT NULL,
  title      TEXT NOT NULL,
  doc        TEXT NOT NULL,
  key_id     TEXT NOT NULL,
  source     TEXT NOT NULL CHECK (source IN ('seed','upload')),
  created_at INTEGER NOT NULL,
  PRIMARY KEY (id, version)
);
CREATE TABLE recovery_codes (
  id      INTEGER PRIMARY KEY,
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  hash    TEXT NOT NULL UNIQUE,
  used_at INTEGER
);
INSERT INTO "recovery_codes" VALUES(1,1,'d83f9a74a0858731a637876b3b68a920fc3012aa5e2fe0487254efc5e873a05f',NULL);
INSERT INTO "recovery_codes" VALUES(2,1,'4a5596924d34f8f98e0f732708e8c6d569dd4fec38ad8c08b967319de565814f',NULL);
INSERT INTO "recovery_codes" VALUES(3,1,'80431a57313915e93c31736d856b969665e76805ff8d78af1245e4b015b900b5',NULL);
INSERT INTO "recovery_codes" VALUES(4,1,'7e67aa42e6dad8885430d6274113dcc66c6557245f972fef0e34c6917a0fe518',NULL);
INSERT INTO "recovery_codes" VALUES(5,1,'77ae8c0c9c5ecdc2577ec0dadd8df8b83505d3ecc240c896f1cdfaaa4f13c7f2',NULL);
INSERT INTO "recovery_codes" VALUES(6,1,'a2ef56c74a225c01b34f37d0523ee3744230dc4038700d0c3c9d51aa7a118fc4',NULL);
INSERT INTO "recovery_codes" VALUES(7,1,'ee9d6264350cf3591a182f6a5bf744fd3c4822e1e0ad92930e506cd61c7b736c',NULL);
INSERT INTO "recovery_codes" VALUES(8,1,'062fabf9c42234680baebe5f89991be71a3787e52ce1fd81a4011ec19f5d3d8d',NULL);
INSERT INTO "recovery_codes" VALUES(9,1,'0d19010cbe5470975809e4cf1bf545502ceedc357f4c4d76dc4f7d41a2a38d50',NULL);
INSERT INTO "recovery_codes" VALUES(10,1,'960713e10a9d2a0594bebbae6f721445909d64ed97f6301fdafa0979067821f4',NULL);
CREATE TABLE registry_excluded (
  node      TEXT NOT NULL,
  owner_id  INTEGER NOT NULL,
  reason    TEXT NOT NULL DEFAULT '',
  at        INTEGER NOT NULL,
  PRIMARY KEY (node, owner_id)
);
CREATE TABLE registry_moderation (
  id        INTEGER PRIMARY KEY,
  at        INTEGER NOT NULL,
  actor     TEXT NOT NULL,
  action    TEXT NOT NULL,
  result_id INTEGER NOT NULL DEFAULT 0,
  node      TEXT NOT NULL DEFAULT '',
  owner_id  INTEGER NOT NULL DEFAULT 0,
  reason    TEXT NOT NULL DEFAULT ''
);
CREATE TABLE results (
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
, owner_id INTEGER NOT NULL DEFAULT 1, via TEXT NOT NULL DEFAULT '', hidden INTEGER NOT NULL DEFAULT 0, key_id INTEGER NOT NULL DEFAULT 0);
CREATE TABLE teams (
  id            INTEGER PRIMARY KEY,
  owner_id      INTEGER NOT NULL REFERENCES owners(id),
  name          TEXT NOT NULL,
  max_budget    INTEGER CHECK (max_budget IS NULL OR max_budget >= 0),
  budget_period TEXT NOT NULL DEFAULT 'none' CHECK (budget_period IN ('none','daily','weekly','monthly')),
  rate_per_min  INTEGER NOT NULL DEFAULT 0,
  tpm_limit     INTEGER NOT NULL DEFAULT 0,
  models        TEXT,
  created_at    INTEGER NOT NULL,
  UNIQUE (owner_id, name)
);
CREATE TABLE ticket_keys (
  id         INTEGER PRIMARY KEY,
  key_id     TEXT NOT NULL UNIQUE,
  seed       TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  retired_at INTEGER
);
CREATE TABLE trust_updates (
  serial     INTEGER PRIMARY KEY,
  prev       INTEGER NOT NULL,
  doc        TEXT NOT NULL,
  signers    TEXT NOT NULL,
  created_at INTEGER NOT NULL
);
CREATE TABLE "usage_daily" (
		  day TEXT NOT NULL, key_name TEXT NOT NULL, model TEXT NOT NULL,
		  requests INTEGER NOT NULL, errors INTEGER NOT NULL, bytes_in INTEGER NOT NULL, ms_total INTEGER NOT NULL,
		  tickets INTEGER NOT NULL DEFAULT 0, direct INTEGER NOT NULL DEFAULT 0, direct_errors INTEGER NOT NULL DEFAULT 0,
		  direct_bytes_in INTEGER NOT NULL DEFAULT 0, direct_ms_total INTEGER NOT NULL DEFAULT 0, routes INTEGER NOT NULL DEFAULT 0,
		  owner_id INTEGER NOT NULL DEFAULT 0, bytes_out INTEGER NOT NULL DEFAULT 0, direct_bytes_out INTEGER NOT NULL DEFAULT 0,
		  PRIMARY KEY (day, key_name, model, owner_id));
INSERT INTO "usage_daily" VALUES('2026-12-31','alice.k','m',1,0,0,0,0,0,0,0,0,0,0,0,0);
CREATE TABLE users (
  id           INTEGER PRIMARY KEY,
  owner_id     INTEGER NOT NULL UNIQUE REFERENCES owners(id),
  handle       TEXT NOT NULL UNIQUE,
  display_name TEXT NOT NULL DEFAULT '',
  webauthn_id  BLOB NOT NULL UNIQUE,
  status       TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','disabled')),
  created_at   INTEGER NOT NULL,
  invite_id    INTEGER
);
INSERT INTO "users" VALUES(1,2,'alice','',X'77','active',1798747071541,NULL);
CREATE TABLE waitlist (
  id         INTEGER PRIMARY KEY,
  email      TEXT NOT NULL UNIQUE,
  name       TEXT NOT NULL DEFAULT '',
  company    TEXT NOT NULL DEFAULT '',
  use_case   TEXT NOT NULL DEFAULT '',
  ip         TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX keys_name_active ON keys(name) WHERE revoked_at IS NULL;
CREATE INDEX audit_ts ON audit(ts);
CREATE INDEX results_model ON results(model_id, model_version);
CREATE INDEX results_device ON results(device_id);
CREATE INDEX recipe_status_recipe ON recipe_status(recipe_id);
CREATE INDEX direct_tickets_issued ON direct_tickets(issued_at);
CREATE INDEX listings_model ON listings(model);
CREATE INDEX ledger_entries_account ON ledger_entries(account_id, id);
CREATE INDEX holds_base ON holds(base_ref);
CREATE INDEX holds_open ON holds(state, expires_at);
CREATE INDEX holds_seller ON holds(seller_owner, created_at);
CREATE INDEX holds_buyer ON holds(buyer_owner, created_at);
CREATE INDEX key_limits_team ON key_limits(team_id);
CREATE INDEX node_probes_class ON node_probes(class_key);
CREATE INDEX passkeys_user ON passkeys(user_id);
CREATE INDEX account_sessions_user ON account_sessions(user_id);
CREATE INDEX account_events_owner ON account_events(owner_id, ts);
CREATE INDEX group_members_owner ON group_members(owner_id);
CREATE INDEX group_shares_key ON group_shares(key_id);
CREATE INDEX registry_moderation_at ON registry_moderation(at);
CREATE INDEX events_due ON events(next_at) WHERE delivered_at IS NULL AND failed_at IS NULL;
CREATE INDEX events_created ON events(created_at);
CREATE INDEX usage_daily_owner ON usage_daily(owner_id, day);
CREATE INDEX holds_key_spend ON holds(key_id, created_at);
CREATE INDEX holds_team_spend ON holds(team_id, created_at);
DELETE FROM "sqlite_sequence";
COMMIT;
