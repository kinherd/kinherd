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
INSERT INTO "audit" VALUES(1,1798747076221,'alice.k','','POST','/x','m',NULL,200,0,0,0,NULL,NULL,NULL,NULL);
CREATE TABLE credit_canary (
  id         INTEGER PRIMARY KEY,
  ref        TEXT NOT NULL UNIQUE,
  node_key   INTEGER NOT NULL,
  owner_id   INTEGER NOT NULL,
  model      TEXT NOT NULL,
  ok         INTEGER NOT NULL,
  latency_ms REAL NOT NULL DEFAULT 0,
  reason     TEXT NOT NULL DEFAULT '',
  freeze_id  INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);
CREATE TABLE credit_earn_daily (
  day      TEXT NOT NULL,
  seller   INTEGER NOT NULL,
  buyer    INTEGER NOT NULL,
  earned   INTEGER NOT NULL DEFAULT 0,
  requests INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (day, seller, buyer)
);
CREATE TABLE credit_entries (
  id            INTEGER PRIMARY KEY,
  ref           TEXT NOT NULL UNIQUE,
  kind          TEXT NOT NULL CHECK (kind IN ('spend','earn','fee','grant','adjustment','expiry')),
  owner_id      INTEGER NOT NULL,
  amount        INTEGER NOT NULL CHECK (amount <> 0),
  counterparty  INTEGER NOT NULL DEFAULT 0,
  model         TEXT NOT NULL DEFAULT '',
  size_class    TEXT NOT NULL DEFAULT '' CHECK (size_class IN ('','S','M','L')),
  node_key      INTEGER NOT NULL DEFAULT 0,
  hold_id       INTEGER NOT NULL DEFAULT 0,
  price_version TEXT NOT NULL DEFAULT '',
  tx_id         INTEGER NOT NULL DEFAULT 0,
  tag           TEXT NOT NULL DEFAULT '',
  memo          TEXT NOT NULL DEFAULT '',
  reason        TEXT NOT NULL DEFAULT '',
  actor         TEXT NOT NULL DEFAULT '',
  reverses      INTEGER NOT NULL DEFAULT 0,
  created_at    INTEGER NOT NULL
);
INSERT INTO "credit_entries" VALUES(1,'grant:g','grant',2,100000000,0,'','',0,0,'',1,'operator','','','admin',0,1798747076220);
INSERT INTO "credit_entries" VALUES(2,'settle:h1:spend','spend',2,-10000000,3,'m','',0,1,'',4,'','','','',0,1798747076221);
INSERT INTO "credit_entries" VALUES(3,'settle:h1:earn','earn',3,8500000,2,'m','',0,1,'',4,'','','','',0,1798747076221);
INSERT INTO "credit_entries" VALUES(4,'settle:h1:fee','fee',0,1500000,0,'m','',0,1,'',4,'','','','',0,1798747076221);
CREATE TABLE credit_freezes (
  id         INTEGER PRIMARY KEY,
  ref        TEXT NOT NULL UNIQUE,
  owner_id   INTEGER NOT NULL,
  node_key   INTEGER NOT NULL DEFAULT 0,
  reason     TEXT NOT NULL,
  actor      TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  lifted_at  INTEGER,
  lifted_by  TEXT NOT NULL DEFAULT ''
);
CREATE TABLE credit_pending (
  entry_id   INTEGER PRIMARY KEY REFERENCES credit_entries(id),
  owner_id   INTEGER NOT NULL,
  node_key   INTEGER NOT NULL DEFAULT 0,
  amount     INTEGER NOT NULL CHECK (amount > 0),
  release_at INTEGER NOT NULL,
  state      TEXT NOT NULL CHECK (state IN ('pending','frozen','available','reversed')),
  freeze_id  INTEGER NOT NULL DEFAULT 0,
  done_at    INTEGER
);
CREATE TABLE credit_price_tables (
  id           INTEGER PRIMARY KEY,
  version      TEXT NOT NULL UNIQUE,
  body         TEXT NOT NULL,
  effective_at INTEGER NOT NULL,
  created_at   INTEGER NOT NULL
);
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
INSERT INTO "events" VALUES(1,'evt_32ba90caba6486615c457fe0c0ee2b1e','credits.granted',2,1798747076220,'{"id":"evt_32ba90caba6486615c457fe0c0ee2b1e","type":"credits.granted","timestamp":"2026-12-31T19:57:56Z","owner":2,"data":{"entry":{"id":1,"kind":"grant","owner":2,"amount":100},"ref":"g","tag":"operator","memo":"","actor":"admin","expiresAt":null}}',0,0,0,NULL,NULL);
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
, team_id INTEGER NOT NULL DEFAULT 0, size_class TEXT NOT NULL DEFAULT '', price_version TEXT NOT NULL DEFAULT '', node_key INTEGER NOT NULL DEFAULT 0);
INSERT INTO "holds" VALUES(1,'h1','h1',2,1,'alice.k','m','relay',10000000,1500,'captured',1798747076220,1798750676220,1798747076221,3,'',0,0,0,10000000,1500000,1,10000000,1,1,0,0,'','',0);
INSERT INTO "holds" VALUES(2,'h2','h2',2,1,'alice.k','m','relay',10000000,1500,'held',1798747076220,1798750676220,NULL,0,'',0,0,0,0,0,1,10000000,0,0,0,0,'','',0);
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
INSERT INTO "keys" VALUES(1,'alice.k','client','sk-aigw-BcSx','c61f3cd0072b4e796381898d90a74202369ff3b00d0c91be9fe4b465a7fb69ee','["*"]',0,0,1,1798747076220,1798747076221,NULL,2,'balanced',NULL,'own',0,0);
CREATE TABLE ledger_accounts (
  id       INTEGER PRIMARY KEY,
  kind     TEXT NOT NULL CHECK (kind IN ('wallet','platform','holds','issuance','pending')),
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
INSERT INTO "ledger_entries" VALUES(1,1,1,-100000000,1798747076220);
INSERT INTO "ledger_entries" VALUES(2,1,5,100000000,1798747076220);
INSERT INTO "ledger_entries" VALUES(3,2,5,-10000000,1798747076220);
INSERT INTO "ledger_entries" VALUES(4,2,3,10000000,1798747076220);
INSERT INTO "ledger_entries" VALUES(5,3,5,-10000000,1798747076220);
INSERT INTO "ledger_entries" VALUES(6,3,3,10000000,1798747076220);
INSERT INTO "ledger_entries" VALUES(7,4,3,-10000000,1798747076221);
INSERT INTO "ledger_entries" VALUES(8,4,6,8500000,1798747076221);
INSERT INTO "ledger_entries" VALUES(9,4,2,1500000,1798747076221);
CREATE TABLE ledger_tx (
  id         INTEGER PRIMARY KEY,
  kind       TEXT NOT NULL CHECK (kind IN ('grant','reserve','capture','refund','adjust','mature','reverse')),
  ref        TEXT NOT NULL UNIQUE,
  hold_id    INTEGER,
  memo       TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
INSERT INTO "ledger_tx" VALUES(1,'grant','grant:g',NULL,'',1798747076220);
INSERT INTO "ledger_tx" VALUES(2,'reserve','reserve:h1',1,'m',1798747076220);
INSERT INTO "ledger_tx" VALUES(3,'reserve','reserve:h2',2,'m',1798747076220);
INSERT INTO "ledger_tx" VALUES(4,'capture','capture:h1',1,'m',1798747076221);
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
INSERT INTO "meta" VALUES('migrate.credits.1','ledger kinds');
INSERT INTO "meta" VALUES('migrate.credits.2','hold columns');
INSERT INTO "meta" VALUES('migrate.credits.3','opening balances');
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
INSERT INTO "owners" VALUES(1,'home',1798747076218,0);
INSERT INTO "owners" VALUES(2,'alice',1798747076219,0);
INSERT INTO "owners" VALUES(3,'bob',1798747076219,0);
CREATE TABLE pairings (
  id         INTEGER PRIMARY KEY,
  code_hash  TEXT NOT NULL UNIQUE,
  name       TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  used_at    INTEGER,
  key_id     INTEGER,
  node_name  TEXT NOT NULL DEFAULT '',
  device     TEXT NOT NULL DEFAULT '',
  owner_id   INTEGER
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
INSERT INTO "passkeys" VALUES(1,1,X'63',X'64','Passkey',1798747076219,NULL);
CREATE TABLE provision_optins (
  request_id   INTEGER NOT NULL REFERENCES provision_requests(id) ON DELETE CASCADE,
  owner_id     INTEGER NOT NULL REFERENCES owners(id),
  node_key_id  INTEGER NOT NULL REFERENCES keys(id),
  limits       TEXT NOT NULL DEFAULT '{}',
  status       TEXT NOT NULL CHECK (status IN ('offered','applying','gating','serving','paused','failed','withdrawn')),
  gate_result  TEXT NOT NULL DEFAULT '',
  opted_in_at  INTEGER NOT NULL,
  updated_at   INTEGER NOT NULL,
  withdrawn_at INTEGER,
  PRIMARY KEY (request_id, node_key_id)
);
CREATE TABLE provision_requests (
  id               INTEGER PRIMARY KEY,
  group_id         INTEGER NOT NULL REFERENCES groups_(id) ON DELETE CASCADE,
  requester_id     INTEGER NOT NULL REFERENCES owners(id),
  recipe_id        TEXT NOT NULL,
  recipe_version   INTEGER NOT NULL,
  recipe_sha256    TEXT NOT NULL,
  models           TEXT NOT NULL DEFAULT '',
  capacity_nodes   INTEGER NOT NULL DEFAULT 1,
  capacity_min_tps REAL NOT NULL DEFAULT 0,
  privacy_class    TEXT NOT NULL,
  credits_offered  INTEGER NOT NULL DEFAULT 0,
  note             TEXT NOT NULL DEFAULT '',
  valid_until      INTEGER NOT NULL,
  status           TEXT NOT NULL CHECK (status IN ('open','closed','expired')),
  created_at       INTEGER NOT NULL,
  closed_at        INTEGER,
  closed_reason    TEXT NOT NULL DEFAULT ''
);
CREATE TABLE recipe_status (
  id             INTEGER PRIMARY KEY,
  recipe_id      TEXT NOT NULL,
  recipe_version INTEGER NOT NULL,
  node           TEXT NOT NULL,
  device_id      INTEGER REFERENCES devices(id),
  status         TEXT NOT NULL CHECK (status IN ('applied','failed','skipped','revoked')),
  notes          TEXT NOT NULL DEFAULT '',
  created_at     INTEGER NOT NULL, owner_id INTEGER NOT NULL DEFAULT 0,
  UNIQUE (recipe_id, recipe_version, node)
);
INSERT INTO "recipe_status" VALUES(1,'r',1,'n',NULL,'applied','',1798747076221,1);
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
INSERT INTO "recovery_codes" VALUES(1,1,'b5cb9c7665b6916284e107b5035f9e636e6c614dc7d63def3d01dac5ba20ee5c',NULL);
INSERT INTO "recovery_codes" VALUES(2,1,'f12974ff9eadb522b3bf758d84041483a6bae68255e8b132fe0d9f59608515b2',NULL);
INSERT INTO "recovery_codes" VALUES(3,1,'7f0de2d6d4365b0e5c4ae87659ffa94d913fae2c488116577f084133f1af5838',NULL);
INSERT INTO "recovery_codes" VALUES(4,1,'342ff8e92392ae569bdaf45eebc0b2c3189aebad10ee9e0d1c11817aff7b86ab',NULL);
INSERT INTO "recovery_codes" VALUES(5,1,'991032d65e6baf377082f31e8eeb9b4f49c35c2adaccd05aaecc07876c4e0609',NULL);
INSERT INTO "recovery_codes" VALUES(6,1,'f954d9f8fa589a7bf34c4ccdaba6a73da6828f883fda619de6962fa94005c025',NULL);
INSERT INTO "recovery_codes" VALUES(7,1,'242ee27218dd0f01ea8b0010a82c1d2a5b4daa262f50d3f34097bf334116ad2e',NULL);
INSERT INTO "recovery_codes" VALUES(8,1,'21fc427aa03490e4c5fe2e53fea5a4d87d86245b1557490edb3e970a15240fd8',NULL);
INSERT INTO "recovery_codes" VALUES(9,1,'a255595bedc799b4390a620f2a9e3755f206d8d9fb8e824ea25af0eb33d0f1c3',NULL);
INSERT INTO "recovery_codes" VALUES(10,1,'107e6bfcbf8bdd0dcaa52d2a037e47e1f8766e8eb5460e34963956b799cef37d',NULL);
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
CREATE TABLE revocation_lists (
  serial     INTEGER PRIMARY KEY,
  doc        TEXT NOT NULL,
  signer     TEXT NOT NULL,
  not_after  INTEGER NOT NULL,
  created_at INTEGER NOT NULL
);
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
INSERT INTO "users" VALUES(1,2,'alice','',X'77','active',1798747076219,NULL);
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
CREATE INDEX provision_requests_group ON provision_requests(group_id, status);
CREATE INDEX provision_optins_owner ON provision_optins(owner_id);
CREATE INDEX provision_optins_key ON provision_optins(node_key_id);
CREATE INDEX registry_moderation_at ON registry_moderation(at);
CREATE INDEX events_due ON events(next_at) WHERE delivered_at IS NULL AND failed_at IS NULL;
CREATE INDEX events_created ON events(created_at);
CREATE INDEX credit_entries_owner ON credit_entries(owner_id, id);
CREATE INDEX credit_entries_hold ON credit_entries(hold_id);
CREATE INDEX credit_entries_kind ON credit_entries(kind, owner_id, created_at);
CREATE INDEX credit_pending_due ON credit_pending(state, release_at);
CREATE INDEX credit_pending_owner ON credit_pending(owner_id, state);
CREATE INDEX credit_freezes_owner ON credit_freezes(owner_id) WHERE lifted_at IS NULL;
CREATE INDEX credit_canary_node ON credit_canary(node_key, id);
CREATE INDEX credit_price_tables_effective ON credit_price_tables(effective_at, id);
CREATE INDEX usage_daily_owner ON usage_daily(owner_id, day);
CREATE INDEX holds_key_spend ON holds(key_id, created_at);
CREATE INDEX holds_team_spend ON holds(team_id, created_at);
DELETE FROM "sqlite_sequence";
INSERT INTO "sqlite_sequence" VALUES('events',1);
COMMIT;
