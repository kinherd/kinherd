// SPDX-License-Identifier: Apache-2.0

package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/export"
)

// Moving an account between hubs (docs/ACCOUNTS.md, "Export and import"). node_device_keys keeps the last device
// key each node proved (docs/E2E.md §2), so an export carries the fingerprints clients pinned. imported_nodes are
// the devices of an imported account that have not paired again yet; a device that pairs and proves the same
// device key takes its place. account_enrolments are the one-time codes that let an imported account register
// its first passkey on this hub (stored as SHA-256 hashes, single use, 24 hours by default).
const exportSchema = `
CREATE TABLE IF NOT EXISTS node_device_keys (
  key_id      INTEGER PRIMARY KEY REFERENCES keys(id),
  alg         TEXT NOT NULL,
  pub         TEXT NOT NULL,
  fingerprint TEXT NOT NULL,
  seen_at     INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS imported_nodes (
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

CREATE TABLE IF NOT EXISTS account_enrolments (
  id         INTEGER PRIMARY KEY,
  user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  hash       TEXT NOT NULL UNIQUE,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  used_at    INTEGER
);
`

// Export and import errors.
var (
	ErrEnrolmentInvalid = errors.New("this enrolment code is not valid (used, replaced or expired)")
	ErrImport           = errors.New("import")
)

// importError is a refusal caused by the file (errors.Is(err, ErrImport)).
func importError(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrImport, fmt.Sprintf(format, a...))
}

// --- device keys ---

// PutDeviceKey records the device key node key keyID proved. When the node's owner has an imported device with the
// same fingerprint waiting to pair again, that placeholder is removed (claimed reports it).
func (s *Store) PutDeviceKey(keyID int64, alg, pub, fingerprint string, at time.Time) (claimed bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.Exec(`INSERT INTO node_device_keys(key_id,alg,pub,fingerprint,seen_at) VALUES(?,?,?,?,?)
		ON CONFLICT(key_id) DO UPDATE SET alg=excluded.alg, pub=excluded.pub, fingerprint=excluded.fingerprint, seen_at=excluded.seen_at`,
		keyID, alg, pub, fingerprint, at.UnixMilli()); err != nil {
		return false, err
	}
	res, err := tx.Exec(`DELETE FROM imported_nodes WHERE fingerprint=? AND fingerprint<>'' AND owner_id=(SELECT owner_id FROM keys WHERE id=?)`, fingerprint, keyID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, tx.Commit()
}

// --- caps and retention ---

// OwnerClientBytesSince is the request plus response bytes the hub relayed for owner's client keys (revoked ones
// included) from day (YYYY-MM-DD) on.
func (s *Store) OwnerClientBytesSince(owner int64, day string) (int64, error) {
	var n sql.NullInt64
	err := s.db.QueryRow(`SELECT SUM(u.bytes_in+u.bytes_out) FROM usage_daily u WHERE u.day>=?1 AND u.owner_id=?2
		AND u.key_name IN (SELECT name FROM keys WHERE owner_id=?2 AND kind='client')`, day, owner).Scan(&n)
	return n.Int64, err
}

// PruneUsage deletes daily usage rows older than days (0 = keep forever).
func (s *Store) PruneUsage(days int, now time.Time) (int64, error) {
	if days <= 0 {
		return 0, nil
	}
	return s.prune("usage_daily", "day", Day(now.AddDate(0, 0, -days)))
}

// PruneAccountEvents deletes account events older than days (0 = keep forever).
func (s *Store) PruneAccountEvents(days int, now time.Time) (int64, error) {
	if days <= 0 {
		return 0, nil
	}
	return s.prune("account_events", "ts", now.AddDate(0, 0, -days).UnixMilli())
}

// --- export ---

// ExportOptions select the optional parts of an export.
type ExportOptions struct {
	History bool // daily usage (last 396 days) and account events (last 365 days)
	Now     time.Time
}

// ExportAccount builds the aigw-export-v1 file of owner's account (ErrNoUser for an owner without one, such as
// the operator, or a deleted account). Live data (models, last seen) is the caller's to add.
func (s *Store) ExportAccount(owner int64, hub string, o ExportOptions) (*export.File, error) {
	u, err := s.UserByOwner(owner)
	if err != nil {
		return nil, err
	}
	if o.Now.IsZero() {
		o.Now = time.Now()
	}
	ow, err := s.Owner(owner)
	if err != nil {
		return nil, err
	}
	f := &export.File{Format: export.Format, ExportedAt: o.Now.UTC().Truncate(time.Second), Hub: hub,
		Owner:   export.Owner{ID: ow.ID, Name: ow.Name, CreatedAt: ow.CreatedAt},
		Account: export.Account{Handle: u.Handle, DisplayName: u.DisplayName, Status: u.Status, CreatedAt: u.CreatedAt},
		Keys:    []export.Key{}, Nodes: []export.Node{}, Pairings: []export.Pairing{}, Groups: []export.Group{}, Teams: []export.Team{}}
	if l, ok := s.AccountLimits(owner); ok {
		f.Account.Limits = export.Limits(l)
	}
	if ac, err := s.AlertConfigOf(owner); err == nil && !ac.UpdatedAt.IsZero() {
		f.Account.Settings.Alerts = &export.Alerts{Thresholds: ac.Thresholds, Format: ac.Format, Enabled: ac.Enabled, WebhookOrigin: origin(ac.WebhookURL)}
	}
	teams, err := s.Teams(owner)
	if err != nil {
		return nil, err
	}
	for _, t := range teams {
		f.Teams = append(f.Teams, export.Team{Name: t.Name, MaxBudget: microInt(t.MaxBudget), BudgetPeriod: t.BudgetPeriod,
			RatePerMinute: t.RatePerMin, TPMLimit: t.TPMLimit, Models: append([]string{}, t.Models...)})
	}
	keys, err := s.OwnerKeys(owner, false)
	if err != nil {
		return nil, err
	}
	offByAccount := map[string]bool{} // keys a disable of the account turned off: their own state is on
	for _, id := range strings.Split(s.meta(fmt.Sprintf("accounts.disabledKeys.%d", owner)), ",") {
		offByAccount[id] = id != ""
	}
	for i := len(keys) - 1; i >= 0; i-- { // oldest first
		k := keys[i]
		if k.Kind == KindNode {
			n := export.Node{Name: k.Name, CreatedAt: k.CreatedAt, LastSeen: k.LastUsedAt, Models: []string{}}
			var d export.Device
			var seen int64
			if err := s.db.QueryRow(`SELECT alg,pub,fingerprint,seen_at FROM node_device_keys WHERE key_id=?`, k.ID).
				Scan(&d.Alg, &d.Pub, &d.Fingerprint, &seen); err == nil {
				d.Short, d.SeenAt = shortFingerprint(d.Fingerprint), time.UnixMilli(seen).UTC()
				n.Device = &d
			}
			f.Nodes = append(f.Nodes, n)
			continue
		}
		ek := export.Key{Name: k.Name, Scopes: append([]string{}, k.Scopes...), RatePerMinute: k.RatePerMin, DailyQuota: k.DailyQuota,
			Enabled: k.Enabled || offByAccount[strconv.FormatInt(k.ID, 10)], Routing: k.Routing, Local: k.Local, Shared: k.Shared, CreatedAt: k.CreatedAt, LastUsedAt: k.LastUsedAt}
		if l, err := keyLimits(s.db, k.ID); err == nil {
			ek.Team, ek.MaxBudget, ek.TPMLimit = l.TeamName, microInt(l.MaxBudget), l.TPMLimit
			if l.BudgetPeriod != PeriodNone {
				ek.BudgetPeriod = l.BudgetPeriod
			}
		}
		f.Keys = append(f.Keys, ek)
	}
	waiting, err := s.db.Query(`SELECT name,alg,pub,fingerprint,models,created_at,imported_at FROM imported_nodes WHERE owner_id=? ORDER BY id`, owner)
	if err != nil {
		return nil, err
	}
	for waiting.Next() {
		n := export.Node{AwaitingPairing: true}
		var d export.Device
		var models string
		var created, imported int64
		if err := waiting.Scan(&n.Name, &d.Alg, &d.Pub, &d.Fingerprint, &models, &created, &imported); err != nil {
			waiting.Close()
			return nil, err
		}
		_ = json.Unmarshal([]byte(models), &n.Models)
		if n.Models == nil {
			n.Models = []string{}
		}
		n.CreatedAt = time.UnixMilli(created).UTC()
		if d.Fingerprint != "" {
			d.Short, d.SeenAt = shortFingerprint(d.Fingerprint), time.UnixMilli(imported).UTC()
			n.Device = &d
		}
		f.Nodes = append(f.Nodes, n)
	}
	waiting.Close()
	rows, err := s.db.Query(`SELECT a.node_name,a.status,a.source,a.created_at,a.decided_at FROM node_approvals a JOIN keys k ON k.id=a.key_id
		WHERE k.owner_id=? ORDER BY a.created_at LIMIT ?`, owner, export.MaxPairings)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var p export.Pairing
		var created int64
		var decided sql.NullInt64
		if err := rows.Scan(&p.Node, &p.Status, &p.Source, &created, &decided); err != nil {
			rows.Close()
			return nil, err
		}
		p.CreatedAt = time.UnixMilli(created).UTC()
		if decided.Valid {
			t := time.UnixMilli(decided.Int64).UTC()
			p.DecidedAt = &t
		}
		f.Pairings = append(f.Pairings, p)
	}
	rows.Close()
	groups, err := s.GroupsOf(owner)
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		if g.Owner != owner {
			continue
		}
		eg := export.Group{Name: g.Name, CreatedAt: g.CreatedAt, Members: []export.Member{}, Shares: []export.Share{}}
		for _, m := range g.Members {
			eg.Members = append(eg.Members, export.Member{Handle: m.Handle, Status: m.Status})
		}
		for _, sh := range g.Shares {
			eg.Shares = append(eg.Shares, export.Share{Node: sh.Node, Models: sh.Models})
		}
		f.Groups = append(f.Groups, eg)
	}
	if o.History {
		if err := s.exportHistory(f, owner, o.Now); err != nil {
			return nil, err
		}
	}
	return f, f.Validate()
}

func (s *Store) exportHistory(f *export.File, owner int64, now time.Time) error {
	rows, err := s.db.Query(`SELECT day,key_name,model,requests,errors,bytes_in,bytes_out,ms_total+direct_ms_total,routes,tickets,direct,direct_errors,
		direct_bytes_in,direct_bytes_out FROM usage_daily WHERE owner_id=? AND day>=? ORDER BY day, key_name, model LIMIT ?`,
		owner, Day(now.AddDate(0, 0, -396)), export.MaxUsage)
	if err != nil {
		return err
	}
	for rows.Next() {
		var u export.Usage
		if err := rows.Scan(&u.Day, &u.Key, &u.Model, &u.Requests, &u.Errors, &u.BytesIn, &u.BytesOut, &u.MSTotal, &u.Routes, &u.Tickets,
			&u.Direct, &u.DirectErrors, &u.DirectBytesIn, &u.DirectBytesOut); err != nil {
			rows.Close()
			return err
		}
		f.Usage = append(f.Usage, u)
	}
	rows.Close()
	rows, err = s.db.Query(`SELECT ts,actor,event,detail FROM account_events WHERE owner_id=? AND ts>=? ORDER BY id DESC LIMIT ?`,
		owner, now.AddDate(0, 0, -365).UnixMilli(), export.MaxEvents)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var e export.Event
		var ts int64
		if err := rows.Scan(&ts, &e.Actor, &e.Event, &e.Detail); err != nil {
			return err
		}
		e.TS = time.UnixMilli(ts).UTC()
		f.Events = append(f.Events, e)
	}
	return rows.Err()
}

// origin is scheme://host of a webhook URL: the path and query of a webhook URL are often its secret.
func origin(raw string) string {
	u, err := url.Parse(raw)
	if raw == "" || err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func microInt(m *credits.Micro) *int64 {
	if m == nil {
		return nil
	}
	v := int64(*m)
	return &v
}

func shortFingerprint(fp string) string {
	if len(fp) < 20 {
		return ""
	}
	s := fp[:20]
	return s[0:4] + " " + s[4:8] + " " + s[8:12] + " " + s[12:16] + " " + s[16:20]
}

// --- import ---

// IssuedKey is a client key re-issued on import; Secret is shown once.
type IssuedKey struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Secret string `json:"secret"`
}

// Imported is the result of ImportAccount.
type Imported struct {
	User         User        `json:"account"`
	Keys         []IssuedKey `json:"keys"`
	Nodes        int         `json:"nodesAwaitingPairing"`
	Teams        int         `json:"teams"`
	Groups       int         `json:"groups"`
	Invited      int         `json:"membersInvited"`
	Notes        []string    `json:"notes"`
	EnrolCode    string      `json:"-"`
	EnrolExpires time.Time   `json:"-"`
}

// ImportOptions bound an import.
type ImportOptions struct {
	MaxAccounts int           // the hub's account cap (0 = none)
	Hosted      bool          // the hub runs as a hosted service: local-only keys cannot be used there (kept, with a note)
	EnrolTTL    time.Duration // how long the passkey enrolment code is valid
	Actor, IP   string        // for the account event
	// Limits are the new account's limits: the hub's defaults for a new account. Nil keeps the file's limits, only
	// for a file the operator trusts (a move between the operator's own hubs).
	Limits *Limits
}

// ImportAccount creates the account of f in one transaction: a new owner and sign-in with the file's handle (it
// must be free here), its limits, teams, alert settings without the webhook URL, its client keys re-issued with new
// secrets, its devices as placeholders awaiting pairing (with the device keys clients pinned), and its groups with
// the members that have an account here invited again. Usage, events and pairing history stay in the file. The
// file is untrusted: every name is checked with the hub's own rules and kept inside the account's namespace
// ("<handle>.<name>"), every device fingerprint must match its public key, and the account gets no passkey: it
// registers one with the returned enrolment code.
func (s *Store) ImportAccount(pepper string, f *export.File, o ImportOptions) (Imported, error) {
	if err := f.Validate(); err != nil {
		return Imported{}, importError("%v", err)
	}
	h, err := NormalizeHandle(f.Account.Handle)
	if err != nil {
		return Imported{}, importError("account.handle: %v", err)
	}
	if !s.HandleAvailable(h) {
		return Imported{}, ErrHandleTaken
	}
	l := Limits(f.Account.Limits)
	if o.Limits != nil {
		l = *o.Limits
	}
	if len(f.Keys) > l.MaxKeys {
		if o.Limits == nil { // the file's own limits are in use already: the hint would loop
			return Imported{}, importError("the file has %d client keys and its own limit is %d", len(f.Keys), l.MaxKeys)
		}
		return Imported{}, importError("the file has %d client keys and the account's limit is %d (raise accounts.defaults, "+
			"or for a file you trust keep its limits: ?keepLimits=1)", len(f.Keys), l.MaxKeys)
	}
	if o.EnrolTTL <= 0 {
		o.EnrolTTL = 24 * time.Hour
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Imported{}, err
	}
	defer tx.Rollback() //nolint:errcheck
	now := time.Now()
	ms := now.UnixMilli()
	if o.MaxAccounts > 0 {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n); err != nil {
			return Imported{}, err
		}
		if n >= o.MaxAccounts {
			return Imported{}, ErrTooManyAccounts
		}
	}
	res, err := tx.Exec(`INSERT INTO owners(name,created_at) VALUES(?,?)`, h, ms)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return Imported{}, ErrHandleTaken
		}
		return Imported{}, err
	}
	owner, _ := res.LastInsertId()
	wid := make([]byte, 32)
	if _, err := rand.Read(wid); err != nil {
		return Imported{}, err
	}
	display := strings.TrimSpace(f.Account.DisplayName)
	if len(display) > 64 {
		display = display[:64]
	}
	res, err = tx.Exec(`INSERT INTO users(owner_id,handle,display_name,webauthn_id,status,created_at) VALUES(?,?,?,?,?,?)`,
		owner, h, display, wid, UserActive, ms)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return Imported{}, ErrHandleTaken
		}
		return Imported{}, err
	}
	uid, _ := res.LastInsertId()
	if err := insertLimits(tx, owner, l); err != nil {
		return Imported{}, importError("account.limits: %v", err)
	}
	out := Imported{Keys: []IssuedKey{}, Notes: []string{}}
	ns := func(name string) (string, error) { // keep every name inside the account's namespace
		name = strings.TrimSpace(name)
		if !strings.HasPrefix(name, h+".") {
			name = h + "." + name
		}
		if !validName(name) || name == h+"." {
			return "", fmt.Errorf("%q is not a valid name (1-64 characters from A-Z a-z 0-9 . _ -)", name)
		}
		return name, nil
	}
	teams := map[string]int64{}
	for i, t := range f.Teams {
		tm := Team{Owner: owner, BudgetPeriod: PeriodNone, Models: []string{}}
		name, period, models := t.Name, t.BudgetPeriod, append([]string{}, t.Models...)
		in := TeamInput{Name: &name, BudgetPeriod: &period, RatePerMin: &t.RatePerMinute, TPMLimit: &t.TPMLimit, Models: &models}
		if t.MaxBudget != nil {
			m := credits.Micro(*t.MaxBudget)
			in.MaxBudget = &m
		}
		if err := applyTeamInput(&tm, in); err != nil {
			return Imported{}, importError("teams[%d]: %v", i, err)
		}
		mj, _ := json.Marshal(tm.Models)
		id, err := s.newTeamID(tx)
		if err != nil {
			return Imported{}, err
		}
		_, err = tx.Exec(`INSERT INTO teams(id,owner_id,name,max_budget,budget_period,rate_per_min,tpm_limit,models,created_at) VALUES(?,?,?,?,?,?,?,?,?)`,
			id, owner, tm.Name, nullMicro(tm.MaxBudget), tm.BudgetPeriod, tm.RatePerMin, tm.TPMLimit, string(mj), ms)
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				return Imported{}, importError("teams[%d]: the name %q appears twice", i, tm.Name)
			}
			return Imported{}, err
		}
		teams[tm.Name] = id
	}
	out.Teams = len(teams)
	localKeys := 0
	for i, k := range f.Keys {
		name, err := ns(k.Name)
		if err != nil {
			return Imported{}, importError("keys[%d]: %v", i, err)
		}
		nk := NewKey{Name: name, Kind: KindClient, Scopes: append([]string{}, k.Scopes...), RatePerMin: k.RatePerMinute, DailyQuota: k.DailyQuota,
			Owner: owner, Routing: k.Routing, Reach: ReachOwn, Local: k.Local, Shared: k.Shared}
		if nk.Local && o.Hosted {
			// kept local-only (it is never served here) rather than widened to every path
			localKeys++
		}
		if err := ValidateNewKey(&nk); err != nil {
			return Imported{}, importError("keys[%d]: %v", i, err)
		}
		var lim KeyLimits
		lim.BudgetPeriod = normPeriod(k.BudgetPeriod)
		lim.TPMLimit = k.TPMLimit
		if k.MaxBudget != nil {
			m := credits.Micro(*k.MaxBudget)
			lim.MaxBudget = &m
		}
		if err := validateCap(lim.MaxBudget, &lim.BudgetPeriod, &lim.TPMLimit, nil); err != nil {
			return Imported{}, importError("keys[%d]: %v", i, err)
		}
		if k.Team != "" {
			id, ok := teams[strings.TrimSpace(k.Team)]
			if !ok {
				return Imported{}, importError("keys[%d]: team %q is not in the file", i, k.Team)
			}
			lim.Team = id
		}
		id, secret, err := insertKey(tx, pepper, nk)
		if errors.Is(err, ErrNameTaken) {
			return Imported{}, importError("keys[%d]: an active key named %q already exists on this hub", i, name)
		}
		if err != nil {
			return Imported{}, err
		}
		if !k.Enabled {
			if _, err := tx.Exec(`UPDATE keys SET enabled=0 WHERE id=?`, id); err != nil {
				return Imported{}, err
			}
		}
		if lim.Team != 0 || lim.MaxBudget != nil || lim.TPMLimit != 0 || lim.BudgetPeriod != PeriodNone {
			var team any
			if lim.Team != 0 {
				team = lim.Team
			}
			if _, err := tx.Exec(`INSERT INTO key_limits(key_id,team_id,max_budget,budget_period,tpm_limit) VALUES(?,?,?,?,?)`,
				id, team, nullMicro(lim.MaxBudget), lim.BudgetPeriod, lim.TPMLimit); err != nil {
				return Imported{}, err
			}
		}
		out.Keys = append(out.Keys, IssuedKey{ID: id, Name: name, Secret: secret})
	}
	nodeNames := map[string]bool{}
	for i, n := range f.Nodes {
		name, err := ns(n.Name)
		if err != nil {
			return Imported{}, importError("nodes[%d]: %v", i, err)
		}
		if nodeNames[name] {
			return Imported{}, importError("nodes[%d]: the name %q appears twice", i, name)
		}
		nodeNames[name] = true
		var alg, pub, fp string
		if d := n.Device; d != nil {
			if err := checkDevice(d); err != nil {
				return Imported{}, importError("nodes[%d].device: %v", i, err)
			}
			alg, pub, fp = d.Alg, d.Pub, d.Fingerprint
		}
		models := []string{}
		for _, m := range n.Models {
			if m = strings.TrimSpace(m); m != "" && len(m) <= 128 && !strings.ContainsAny(m, " \t\r\n") {
				models = append(models, m)
			}
		}
		mj, _ := json.Marshal(models)
		created := n.CreatedAt.UnixMilli()
		if n.CreatedAt.IsZero() || created > ms {
			created = ms
		}
		if _, err := tx.Exec(`INSERT INTO imported_nodes(owner_id,name,alg,pub,fingerprint,models,created_at,imported_at) VALUES(?,?,?,?,?,?,?,?)`,
			owner, name, alg, pub, fp, string(mj), created, ms); err != nil {
			return Imported{}, err
		}
		out.Nodes++
	}
	shares, skippedGroups, skippedInvites := 0, 0, 0
	for i, g := range f.Groups {
		name, err := cleanGroupName(g.Name)
		if err != nil {
			return Imported{}, importError("groups[%d]: %v", i, err)
		}
		if out.Groups >= MaxGroupsPerAccount { // the same cap as CreateGroup
			skippedGroups++
			shares += len(g.Shares) // not imported either: the shares note counts them
			continue
		}
		res, err := tx.Exec(`INSERT INTO groups_(owner_id,name,created_at) VALUES(?,?,?)`, owner, name, ms)
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				return Imported{}, importError("groups[%d]: the name %q appears twice", i, name)
			}
			return Imported{}, err
		}
		gid, _ := res.LastInsertId()
		out.Groups++
		shares += len(g.Shares)
		invited := 0
		seen := map[string]bool{}
		for _, m := range g.Members {
			mh, err := NormalizeHandle(m.Handle)
			if err != nil || mh == h || seen[mh] || invited >= MaxGroupMembers {
				continue // a handle listed twice in a group is one invitation, and one skipped one
			}
			seen[mh] = true
			var member int64
			if tx.QueryRow(`SELECT owner_id FROM users WHERE handle=? AND status='active'`, mh).Scan(&member) != nil {
				continue // no such (active) account here: the owner invites them again when they arrive
			}
			// the open-invite caps of InviteToGroup: per inviter and per invitee
			var fromOwner, open int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM group_members m JOIN groups_ g ON g.id=m.group_id
				WHERE m.owner_id=? AND m.status='invited' AND g.owner_id=?`, member, owner).Scan(&fromOwner); err != nil {
				return Imported{}, err
			}
			if err := tx.QueryRow(`SELECT COUNT(*) FROM group_members WHERE owner_id=? AND status='invited'`, member).Scan(&open); err != nil {
				return Imported{}, err
			}
			if fromOwner >= MaxOpenInvitesFromOne || open >= MaxOpenInvites {
				skippedInvites++
				continue
			}
			res, err := tx.Exec(`INSERT OR IGNORE INTO group_members(group_id,owner_id,status,invited_at) VALUES(?,?,?,?)`,
				gid, member, MemberInvited, ms)
			if err != nil {
				return Imported{}, err
			}
			if n, _ := res.RowsAffected(); n == 1 {
				invited++
			}
		}
		out.Invited += invited
	}
	if localKeys > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%d key(s) are limited to the home network, which this hosted service cannot reach: they work nowhere here; create new keys instead", localKeys))
	}
	if skippedGroups > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%d group(s) were not imported: an account owns at most %d", skippedGroups, MaxGroupsPerAccount))
	}
	if skippedInvites > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%d group invitation(s) were not sent: those people have too many open invitations (invite them again later)", skippedInvites))
	}
	if shares > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%d device share(s) were not imported: share the devices again once they are paired", shares))
	}
	if out.Invited > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%d group member(s) were invited again and must accept", out.Invited))
	}
	if a := f.Account.Settings.Alerts; a != nil {
		c := AlertConfig{Owner: owner, Thresholds: append([]int{}, a.Thresholds...), Format: a.Format, Enabled: a.Enabled}
		if err := validAlerts(&c); err != nil {
			return Imported{}, importError("account.settings.alerts: %v", err)
		}
		th, _ := json.Marshal(c.Thresholds)
		if _, err := tx.Exec(`INSERT INTO alert_configs(owner_id,thresholds,webhook_url,format,enabled,updated_at) VALUES(?,?,'',?,?,?)`,
			owner, string(th), c.Format, boolInt(c.Enabled), ms); err != nil {
			return Imported{}, err
		}
		if a.WebhookOrigin != "" {
			out.Notes = append(out.Notes, "the alert webhook URL is not exported: enter it again ("+a.WebhookOrigin+")")
		}
	}
	code := RandomToken(32)
	exp := now.Add(o.EnrolTTL)
	if _, err := tx.Exec(`INSERT INTO account_enrolments(user_id,hash,created_at,expires_at) VALUES(?,?,?,?)`, uid, TokenHash(code), ms, exp.UnixMilli()); err != nil {
		return Imported{}, err
	}
	detail := fmt.Sprintf("from %s: %d key(s) re-issued, %d device(s) awaiting pairing", trunc64(f.Hub), len(out.Keys), out.Nodes)
	if _, err := tx.Exec(`INSERT INTO account_events(ts,owner_id,actor,event,ip,detail) VALUES(?,?,?,?,?,?)`,
		ms, owner, o.Actor, "account-imported", o.IP, detail); err != nil {
		return Imported{}, err
	}
	if err := tx.Commit(); err != nil {
		return Imported{}, err
	}
	out.User, err = s.User(uid)
	out.EnrolCode, out.EnrolExpires = code, exp
	return out, err
}

func trunc64(s string) string {
	if len(s) > 64 {
		return s[:64]
	}
	return s
}

// checkDevice checks an imported device key: a known algorithm, standard base64, and a fingerprint that is the
// SHA-256 of the key (so a file cannot attach a fingerprint to a key it does not belong to).
func checkDevice(d *export.Device) error {
	if d.Alg != "ed25519" && d.Alg != "es256" {
		return errors.New(`alg: "ed25519" or "es256"`)
	}
	b, err := base64.StdEncoding.Strict().DecodeString(d.Pub)
	if err != nil || len(b) == 0 || len(b) > 512 {
		return errors.New("pub: standard base64, at most 512 bytes")
	}
	sum := sha256.Sum256(b)
	if hex.EncodeToString(sum[:]) != strings.ToLower(d.Fingerprint) {
		return errors.New("fingerprint: not the SHA-256 of pub")
	}
	d.Fingerprint = strings.ToLower(d.Fingerprint)
	return nil
}

// --- passkey enrolment of an imported account ---

// NewEnrolment replaces account uid's unused enrolment codes with a new one valid for ttl and returns it.
func (s *Store) NewEnrolment(uid int64, ttl time.Duration) (string, time.Time, error) {
	if _, err := s.User(uid); err != nil {
		return "", time.Time{}, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", time.Time{}, err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.Exec(`DELETE FROM account_enrolments WHERE user_id=? AND used_at IS NULL`, uid); err != nil {
		return "", time.Time{}, err
	}
	code, now := RandomToken(32), time.Now()
	if _, err := tx.Exec(`INSERT INTO account_enrolments(user_id,hash,created_at,expires_at) VALUES(?,?,?,?)`,
		uid, TokenHash(code), now.UnixMilli(), now.Add(ttl).UnixMilli()); err != nil {
		return "", time.Time{}, err
	}
	return code, now.Add(ttl), tx.Commit()
}

// EnrolmentUser returns the active account an unused, unexpired enrolment code belongs to.
func (s *Store) EnrolmentUser(code string) (User, error) {
	if len(code) != 64 {
		return User{}, ErrEnrolmentInvalid
	}
	var uid int64
	if err := s.db.QueryRow(`SELECT e.user_id FROM account_enrolments e JOIN users u ON u.id=e.user_id
		WHERE e.hash=? AND e.used_at IS NULL AND e.expires_at>? AND u.status='active'`, TokenHash(code), time.Now().UnixMilli()).Scan(&uid); err != nil {
		return User{}, ErrEnrolmentInvalid
	}
	return s.User(uid)
}

// CompleteEnrolment uses the code once: in one transaction it marks the code used, adds the passkey and creates
// the account's recovery codes, which it returns in clear (shown once).
func (s *Store) CompleteEnrolment(code string, uid int64, p Passkey) ([]string, error) {
	if len(p.CredentialID) == 0 || len(p.Data) == 0 {
		return nil, errors.New("a passkey is required")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck
	now := time.Now().UnixMilli()
	res, err := tx.Exec(`UPDATE account_enrolments SET used_at=? WHERE hash=? AND user_id=? AND used_at IS NULL AND expires_at>?
		AND (SELECT status FROM users WHERE id=?)='active'`, now, TokenHash(code), uid, now, uid)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, ErrEnrolmentInvalid
	}
	if _, err := tx.Exec(`INSERT INTO passkeys(user_id,credential_id,data,name,created_at) VALUES(?,?,?,?,?)`,
		uid, p.CredentialID, p.Data, passkeyName(p.Name), now); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, errors.New("this passkey is already registered on this hub")
		}
		return nil, err
	}
	codes, err := replaceRecoveryCodes(tx, uid)
	if err != nil {
		return nil, err
	}
	return codes, tx.Commit()
}
