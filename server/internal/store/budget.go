// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

// Budgets, teams and token limits (docs/SERVER.md, "Budgets, teams and alerts").
//
// Spend is never a mutable counter: it is derived from the holds table (the ledger's reservations), as the sum of
// what was captured plus what is still reserved by open holds, over holds created in the current budget window.
// Reserve checks the key's and its team's caps inside the same ledger transaction that places the hold, so
// concurrent relay calls and multi-use direct tickets (price × uses) can never overshoot a budget.
const budgetSchema = `
CREATE TABLE IF NOT EXISTS teams (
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

CREATE TABLE IF NOT EXISTS key_limits (
  key_id        INTEGER PRIMARY KEY REFERENCES keys(id),
  team_id       INTEGER REFERENCES teams(id),
  max_budget    INTEGER CHECK (max_budget IS NULL OR max_budget >= 0),
  budget_period TEXT NOT NULL DEFAULT 'none' CHECK (budget_period IN ('none','daily','weekly','monthly')),
  tpm_limit     INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS key_limits_team ON key_limits(team_id);

CREATE TABLE IF NOT EXISTS alert_configs (
  owner_id    INTEGER PRIMARY KEY REFERENCES owners(id),
  thresholds  TEXT NOT NULL,
  webhook_url TEXT NOT NULL DEFAULT '',
  format      TEXT NOT NULL DEFAULT 'json' CHECK (format IN ('json','slack')),
  enabled     INTEGER NOT NULL DEFAULT 1,
  updated_at  INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS alerts_fired (
  scope        TEXT NOT NULL CHECK (scope IN ('key','team')),
  scope_id     INTEGER NOT NULL,
  window_start INTEGER NOT NULL,
  threshold    INTEGER NOT NULL,
  fired_at     INTEGER NOT NULL,
  spent        INTEGER NOT NULL,
  max_budget   INTEGER NOT NULL,
  PRIMARY KEY (scope, scope_id, window_start, threshold)
);
`

// migrateBudget adds holds.team_id (the team a hold was attributed to when it was placed) and the spend indexes.
func migrateBudget(db *sql.DB) error {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('holds') WHERE name='team_id'`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		if _, err := db.Exec(`ALTER TABLE holds ADD COLUMN team_id INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("holds.team_id: %w", err)
		}
	}
	_, err := db.Exec(`CREATE INDEX IF NOT EXISTS holds_key_spend ON holds(key_id, created_at);
		CREATE INDEX IF NOT EXISTS holds_team_spend ON holds(team_id, created_at)`)
	return err
}

// Budget periods. Windows are UTC-aligned: a day starts at 00:00 UTC, a week on Monday 00:00 UTC, a month on the
// 1st at 00:00 UTC. "none" is one window for the key's whole life (never resets).
const (
	PeriodNone    = "none"
	PeriodDaily   = "daily"
	PeriodWeekly  = "weekly"
	PeriodMonthly = "monthly"
)

// ValidPeriod reports whether p is a budget period ("" counts as none).
func ValidPeriod(p string) bool {
	return p == "" || p == PeriodNone || p == PeriodDaily || p == PeriodWeekly || p == PeriodMonthly
}

// PeriodWindow returns the window of period containing now: its start and when it resets (zero for none).
func PeriodWindow(period string, now time.Time) (start, reset time.Time) {
	now = now.UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	switch period {
	case PeriodDaily:
		return day, day.AddDate(0, 0, 1)
	case PeriodWeekly:
		off := (int(day.Weekday()) + 6) % 7 // Monday = 0
		s := day.AddDate(0, 0, -off)
		return s, s.AddDate(0, 0, 7)
	case PeriodMonthly:
		s := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		return s, s.AddDate(0, 1, 0)
	default:
		return time.Unix(0, 0).UTC(), time.Time{}
	}
}

// Limits of a key beyond its scopes, rate limit and quota. A missing row is the zero value (no team, no caps).
type KeyLimits struct {
	Team         int64          `json:"team,omitempty"` // 0 = no team
	TeamName     string         `json:"teamName,omitempty"`
	MaxBudget    *credits.Micro `json:"maxBudget"` // nil = no cap
	BudgetPeriod string         `json:"budgetPeriod"`
	TPMLimit     int            `json:"tpmLimit"` // tokens per minute, 0 = none
}

// Team groups keys of one owner under shared caps.
type Team struct {
	ID           int64          `json:"id"`
	Owner        int64          `json:"owner"`
	Name         string         `json:"name"`
	MaxBudget    *credits.Micro `json:"maxBudget"`
	BudgetPeriod string         `json:"budgetPeriod"`
	RatePerMin   int            `json:"ratePerMinute"` // 0 = none
	TPMLimit     int            `json:"tpmLimit"`      // 0 = none
	Models       []string       `json:"models"`        // allow-list of model globs; empty = every model the key allows
	CreatedAt    time.Time      `json:"createdAt"`
	Keys         int            `json:"keys"`
}

// AllowsModel reports whether the team's allow-list admits model id (an empty list admits everything).
func (t *Team) AllowsModel(id string) bool {
	if t == nil || len(t.Models) == 0 {
		return true
	}
	for _, s := range t.Models {
		if s == "*" || s == id {
			return true
		}
		if ok, _ := path.Match(s, id); ok {
			return true
		}
	}
	return false
}

// TeamInput creates a team or changes one (nil fields unchanged on update; ClearMaxBudget removes the cap).
type TeamInput struct {
	Name           *string        `json:"name"`
	MaxBudget      *credits.Micro `json:"maxBudget"`
	ClearMaxBudget bool           `json:"clearMaxBudget"`
	BudgetPeriod   *string        `json:"budgetPeriod"`
	RatePerMin     *int           `json:"ratePerMinute"`
	TPMLimit       *int           `json:"tpmLimit"`
	Models         *[]string      `json:"models"`
}

// KeyLimitsInput changes a key's limits (nil fields unchanged; Team 0 removes it from its team).
type KeyLimitsInput struct {
	Team           *int64         `json:"team"`
	MaxBudget      *credits.Micro `json:"maxBudget"`
	ClearMaxBudget bool           `json:"clearMaxBudget"`
	BudgetPeriod   *string        `json:"budgetPeriod"`
	TPMLimit       *int           `json:"tpmLimit"`
}

// ErrTeamNotFound is returned for a team that does not exist or belongs to another owner (indistinguishable).
var ErrTeamNotFound = errors.New("no such team")

// ErrTeamExists is returned when the owner already has a team with the name.
var ErrTeamExists = errors.New("this owner already has a team with this name")

// ErrBudgetExceeded is the sentinel of *BudgetError (errors.Is).
var ErrBudgetExceeded = errors.New("budget exceeded")

// BudgetError says which cap a reservation would break.
type BudgetError struct {
	Scope   string // key | team
	ID      int64
	Name    string
	Limit   credits.Micro
	Spent   credits.Micro // in the window, before this reservation
	Asked   credits.Micro
	Period  string
	ResetAt time.Time // zero for period none
}

func (e *BudgetError) Error() string {
	m := fmt.Sprintf("%s %s budget of %s credits", e.Scope, e.Name, e.Limit)
	if e.Period != "" && e.Period != PeriodNone {
		m = fmt.Sprintf("%s %s %s budget of %s credits", e.Scope, e.Name, e.Period, e.Limit)
	}
	m += fmt.Sprintf(" would be exceeded: %s spent or reserved, this call reserves up to %s", e.Spent, e.Asked)
	if !e.ResetAt.IsZero() {
		m += "; resets at " + e.ResetAt.UTC().Format(time.RFC3339)
	}
	return m
}

// Is makes errors.Is(err, ErrBudgetExceeded) true.
func (e *BudgetError) Is(target error) bool { return target == ErrBudgetExceeded }

const maxTPM = 1_000_000_000

func validateCap(maxBudget *credits.Micro, period *string, tpm *int, rpm *int) error {
	if maxBudget != nil && (*maxBudget < 0 || *maxBudget > credits.Max) {
		return errors.New("maxBudget: 0 or more credits")
	}
	if period != nil && !ValidPeriod(*period) {
		return errors.New(`budgetPeriod: "none", "daily", "weekly" or "monthly"`)
	}
	if tpm != nil && (*tpm < 0 || *tpm > maxTPM) {
		return errors.New("tpmLimit: 0 (none) to 1000000000 tokens per minute")
	}
	if rpm != nil && (*rpm < 0 || *rpm > 100000) {
		return errors.New("ratePerMinute: 0 (none) to 100000")
	}
	return nil
}

func normPeriod(p string) string {
	if p == "" {
		return PeriodNone
	}
	return p
}

func nullMicro(m *credits.Micro) any {
	if m == nil {
		return nil
	}
	return int64(*m)
}

func microPtr(v sql.NullInt64) *credits.Micro {
	if !v.Valid {
		return nil
	}
	m := credits.Micro(v.Int64)
	return &m
}

func validModels(ms []string) error {
	if len(ms) > 64 {
		return errors.New("models: at most 64")
	}
	for i, s := range ms {
		s = strings.TrimSpace(s)
		if s == "" || len(s) > 128 || strings.ContainsAny(s, " \t\r\n") {
			return fmt.Errorf("models[%d]: a model id or glob such as clip-* (no spaces)", i)
		}
		ms[i] = s
	}
	return nil
}

// --- teams ---

const teamSelect = `SELECT t.id, t.owner_id, t.name, t.max_budget, t.budget_period, t.rate_per_min, t.tpm_limit, t.models, t.created_at,
	(SELECT COUNT(*) FROM key_limits l JOIN keys k ON k.id=l.key_id WHERE l.team_id=t.id AND k.revoked_at IS NULL AND k.owner_id=t.owner_id)
	FROM teams t`

func scanTeam(row interface{ Scan(...any) error }) (Team, error) {
	var t Team
	var mb sql.NullInt64
	var models sql.NullString
	var created int64
	if err := row.Scan(&t.ID, &t.Owner, &t.Name, &mb, &t.BudgetPeriod, &t.RatePerMin, &t.TPMLimit, &models, &created, &t.Keys); err != nil {
		return t, err
	}
	t.MaxBudget, t.CreatedAt = microPtr(mb), time.UnixMilli(created).UTC()
	t.Models = []string{}
	if models.Valid {
		_ = json.Unmarshal([]byte(models.String), &t.Models)
	}
	return t, nil
}

// CreateTeam adds a team under owner.
func (s *Store) CreateTeam(owner int64, in TeamInput) (Team, error) {
	if _, err := s.Owner(owner); err != nil {
		return Team{}, fmt.Errorf("owner: no owner with id %d", owner)
	}
	if in.Name == nil || !validName(strings.TrimSpace(*in.Name)) {
		return Team{}, errors.New("name: 1-64 characters from A-Z a-z 0-9 . _ -")
	}
	t := Team{Owner: owner, Name: strings.TrimSpace(*in.Name), BudgetPeriod: PeriodNone, Models: []string{}}
	if err := applyTeamInput(&t, in); err != nil {
		return Team{}, err
	}
	models, _ := json.Marshal(t.Models)
	res, err := s.db.Exec(`INSERT INTO teams(owner_id,name,max_budget,budget_period,rate_per_min,tpm_limit,models,created_at) VALUES(?,?,?,?,?,?,?,?)`,
		owner, t.Name, nullMicro(t.MaxBudget), t.BudgetPeriod, t.RatePerMin, t.TPMLimit, string(models), time.Now().UnixMilli())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return Team{}, ErrTeamExists
		}
		return Team{}, err
	}
	id, _ := res.LastInsertId()
	return s.Team(owner, id)
}

func applyTeamInput(t *Team, in TeamInput) error {
	if err := validateCap(in.MaxBudget, in.BudgetPeriod, in.TPMLimit, in.RatePerMin); err != nil {
		return err
	}
	if in.Name != nil {
		n := strings.TrimSpace(*in.Name)
		if !validName(n) {
			return errors.New("name: 1-64 characters from A-Z a-z 0-9 . _ -")
		}
		t.Name = n
	}
	if in.MaxBudget != nil {
		m := *in.MaxBudget
		t.MaxBudget = &m
	}
	if in.ClearMaxBudget {
		t.MaxBudget = nil
	}
	if in.BudgetPeriod != nil {
		t.BudgetPeriod = normPeriod(*in.BudgetPeriod)
	}
	if in.RatePerMin != nil {
		t.RatePerMin = *in.RatePerMin
	}
	if in.TPMLimit != nil {
		t.TPMLimit = *in.TPMLimit
	}
	if in.Models != nil {
		ms := append([]string{}, (*in.Models)...)
		if err := validModels(ms); err != nil {
			return err
		}
		t.Models = ms
	}
	return nil
}

// Team returns owner's team id; ErrTeamNotFound when it does not exist or belongs to another owner.
func (s *Store) Team(owner, id int64) (Team, error) {
	t, err := scanTeam(s.db.QueryRow(teamSelect+` WHERE t.id=? AND t.owner_id=?`, id, owner))
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrTeamNotFound
	}
	return t, err
}

// Teams lists owner's teams by name.
func (s *Store) Teams(owner int64) ([]Team, error) {
	rows, err := s.db.Query(teamSelect+` WHERE t.owner_id=? ORDER BY t.name`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Team{}
	for rows.Next() {
		t, err := scanTeam(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// UpdateTeam changes owner's team id.
func (s *Store) UpdateTeam(owner, id int64, in TeamInput) (Team, error) {
	t, err := s.Team(owner, id)
	if err != nil {
		return t, err
	}
	if err := applyTeamInput(&t, in); err != nil {
		return t, err
	}
	models, _ := json.Marshal(t.Models)
	_, err = s.db.Exec(`UPDATE teams SET name=?, max_budget=?, budget_period=?, rate_per_min=?, tpm_limit=?, models=? WHERE id=? AND owner_id=?`,
		t.Name, nullMicro(t.MaxBudget), t.BudgetPeriod, t.RatePerMin, t.TPMLimit, string(models), id, owner)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return t, ErrTeamExists
		}
		return t, err
	}
	return s.Team(owner, id)
}

// DeleteTeam removes owner's team id; its keys leave the team (their own caps stay). Holds keep the team they were
// attributed to, so past spend reports stay as they were.
func (s *Store) DeleteTeam(owner, id int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM teams WHERE id=? AND owner_id=?`, id, owner).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return ErrTeamNotFound
	}
	if _, err := tx.Exec(`UPDATE key_limits SET team_id=NULL WHERE team_id=?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM teams WHERE id=? AND owner_id=?`, id, owner); err != nil {
		return err
	}
	return tx.Commit()
}

// --- key limits ---

// KeyLimitsOf returns key id's limits. The team is only reported when it belongs to the key's current owner.
func (s *Store) KeyLimitsOf(id int64) (KeyLimits, error) {
	return keyLimits(s.db, id)
}

type queryRower interface {
	QueryRow(query string, args ...any) *sql.Row
}

func keyLimits(q queryRower, id int64) (KeyLimits, error) {
	l := KeyLimits{BudgetPeriod: PeriodNone}
	var team sql.NullInt64
	var teamName sql.NullString
	var mb sql.NullInt64
	err := q.QueryRow(`SELECT t.id, t.name, l.max_budget, l.budget_period, l.tpm_limit FROM key_limits l JOIN keys k ON k.id=l.key_id
		LEFT JOIN teams t ON t.id=l.team_id AND t.owner_id=k.owner_id WHERE l.key_id=?`, id).Scan(&team, &teamName, &mb, &l.BudgetPeriod, &l.TPMLimit)
	if errors.Is(err, sql.ErrNoRows) {
		return l, nil
	}
	if err != nil {
		return l, err
	}
	l.Team, l.TeamName, l.MaxBudget = team.Int64, teamName.String, microPtr(mb)
	return l, nil
}

// KeyTeam returns the team of key id (nil when it has none).
func (s *Store) KeyTeam(id int64) (*Team, error) {
	l, err := keyLimits(s.db, id)
	if err != nil || l.Team == 0 {
		return nil, err
	}
	o, err := s.KeyOwner(id)
	if err != nil {
		return nil, err
	}
	t, err := s.Team(o, l.Team)
	if errors.Is(err, ErrTeamNotFound) {
		return nil, nil
	}
	return &t, err
}

// ValidateKeyLimits checks in for a key of owner (the team must be one of owner's).
func (s *Store) ValidateKeyLimits(owner int64, in KeyLimitsInput) error {
	if err := validateCap(in.MaxBudget, in.BudgetPeriod, in.TPMLimit, nil); err != nil {
		return err
	}
	if in.Team != nil && *in.Team != 0 {
		if _, err := s.Team(owner, *in.Team); err != nil {
			return fmt.Errorf("team: owner %d has no team %d", owner, *in.Team)
		}
	}
	return nil
}

// SetKeyLimits applies in to key id. The team must belong to the key's owner.
func (s *Store) SetKeyLimits(id int64, in KeyLimitsInput) (KeyLimits, error) {
	owner, err := s.KeyOwner(id)
	if err != nil {
		return KeyLimits{}, err
	}
	if id == 0 {
		return KeyLimits{}, sql.ErrNoRows
	}
	if err := s.ValidateKeyLimits(owner, in); err != nil {
		return KeyLimits{}, err
	}
	cur, err := keyLimits(s.db, id)
	if err != nil {
		return cur, err
	}
	if in.Team != nil {
		cur.Team = *in.Team
	}
	if in.MaxBudget != nil {
		m := *in.MaxBudget
		cur.MaxBudget = &m
	}
	if in.ClearMaxBudget {
		cur.MaxBudget = nil
	}
	if in.BudgetPeriod != nil {
		cur.BudgetPeriod = normPeriod(*in.BudgetPeriod)
	}
	if in.TPMLimit != nil {
		cur.TPMLimit = *in.TPMLimit
	}
	var team any
	if cur.Team != 0 {
		team = cur.Team
	}
	if _, err := s.db.Exec(`INSERT INTO key_limits(key_id,team_id,max_budget,budget_period,tpm_limit) VALUES(?,?,?,?,?)
		ON CONFLICT(key_id) DO UPDATE SET team_id=excluded.team_id, max_budget=excluded.max_budget, budget_period=excluded.budget_period,
		tpm_limit=excluded.tpm_limit`, id, team, nullMicro(cur.MaxBudget), cur.BudgetPeriod, cur.TPMLimit); err != nil {
		return cur, err
	}
	return keyLimits(s.db, id)
}

// attachLimits fills Limits of keys that have any.
func (s *Store) attachLimits(keys []Key) {
	for i := range keys {
		if l, err := keyLimits(s.db, keys[i].ID); err == nil && (l.Team != 0 || l.MaxBudget != nil || l.TPMLimit != 0) {
			keys[i].Limits = &l
		}
	}
}

// --- spend ---

const spendExpr = `COALESCE(SUM(CASE WHEN state='held' THEN amount ELSE captured END),0)`

func spendOf(q queryRower, col string, id int64, since time.Time) (credits.Micro, error) {
	var v int64
	err := q.QueryRow(`SELECT `+spendExpr+` FROM holds WHERE `+col+`=? AND created_at>=?`, id, since.UnixMilli()).Scan(&v)
	return credits.Micro(v), err
}

// KeySpend is what key id spent (captured) or has reserved (open holds) since.
func (s *Store) KeySpend(id int64, since time.Time) (credits.Micro, error) {
	return spendOf(s.db, "key_id", id, since)
}

// TeamSpend is what team id's keys spent or have reserved since.
func (s *Store) TeamSpend(id int64, since time.Time) (credits.Micro, error) {
	return spendOf(s.db, "team_id", id, since)
}

// enforceBudgets runs inside Reserve's ledger transaction after the hold row was inserted: it attributes the hold
// to the key's team and fails with *BudgetError when the key's or the team's spend in its current window,
// including this hold, would exceed the cap.
func enforceBudgets(tx *sql.Tx, holdID int64, r HoldRequest, now time.Time) error {
	if r.KeyID == 0 {
		return nil
	}
	var team sql.NullInt64
	var teamName sql.NullString
	var kmb, tmb sql.NullInt64
	var kper string
	var tper sql.NullString
	err := tx.QueryRow(`SELECT t.id, t.name, t.max_budget, t.budget_period, l.max_budget, l.budget_period FROM key_limits l JOIN keys k ON k.id=l.key_id
		LEFT JOIN teams t ON t.id=l.team_id AND t.owner_id=k.owner_id WHERE l.key_id=?`, r.KeyID).Scan(&team, &teamName, &tmb, &tper, &kmb, &kper)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if team.Valid {
		if _, err := tx.Exec(`UPDATE holds SET team_id=? WHERE id=?`, team.Int64, holdID); err != nil {
			return err
		}
	}
	check := func(scope, col string, id int64, name string, mb sql.NullInt64, period string) error {
		if !mb.Valid {
			return nil
		}
		start, reset := PeriodWindow(period, now)
		spent, err := spendOf(tx, col, id, start)
		if err != nil {
			return err
		}
		if spent > credits.Micro(mb.Int64) {
			return &BudgetError{Scope: scope, ID: id, Name: name, Limit: credits.Micro(mb.Int64), Spent: spent - r.Amount, Asked: r.Amount,
				Period: period, ResetAt: reset}
		}
		return nil
	}
	if err := check("key", "key_id", r.KeyID, r.KeyName, kmb, kper); err != nil {
		return err
	}
	if team.Valid {
		return check("team", "team_id", team.Int64, teamName.String, tmb, tper.String)
	}
	return nil
}

// lateUseWithinBudget refuses (with *BudgetError) charging amt afresh for a late use of closed hold h when that
// would take the key's or the hold's team's spend in the current window over its cap: the hold's reservation was
// released at expiry, so the late charge is checked like a new reservation.
func lateUseWithinBudget(tx *sql.Tx, h Hold, amt credits.Micro, now time.Time) error {
	if h.KeyID == 0 {
		return nil
	}
	var holdTeam int64
	if err := tx.QueryRow(`SELECT team_id FROM holds WHERE id=?`, h.ID).Scan(&holdTeam); err != nil {
		return err
	}
	var kmb, tmb sql.NullInt64
	var kper string
	var tper, tname sql.NullString
	err := tx.QueryRow(`SELECT l.max_budget, l.budget_period, t.max_budget, t.budget_period, t.name FROM key_limits l
		LEFT JOIN teams t ON t.id=? WHERE l.key_id=?`, holdTeam, h.KeyID).Scan(&kmb, &kper, &tmb, &tper, &tname)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRow(`SELECT max_budget, budget_period, name FROM teams WHERE id=?`, holdTeam).Scan(&tmb, &tper, &tname)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
	}
	if err != nil {
		return err
	}
	check := func(scope, col string, id int64, name string, mb sql.NullInt64, period string) error {
		if !mb.Valid {
			return nil
		}
		start, reset := PeriodWindow(period, now)
		spent, err := spendOf(tx, col, id, start)
		if err != nil {
			return err
		}
		if spent+amt > credits.Micro(mb.Int64) {
			return &BudgetError{Scope: scope, ID: id, Name: name, Limit: credits.Micro(mb.Int64), Spent: spent, Asked: amt, Period: period, ResetAt: reset}
		}
		return nil
	}
	if err := check("key", "key_id", h.KeyID, h.KeyName, kmb, kper); err != nil {
		return err
	}
	if holdTeam != 0 {
		return check("team", "team_id", holdTeam, tname.String, tmb, tper.String)
	}
	return nil
}

// BudgetState is one cap and where its window stands.
type BudgetState struct {
	Scope       string         `json:"scope"` // key | team
	ID          int64          `json:"id"`
	Name        string         `json:"name"`
	Team        int64          `json:"team,omitempty"` // key rows: the key's team
	MaxBudget   *credits.Micro `json:"maxBudget"`
	Period      string         `json:"budgetPeriod"`
	Spent       credits.Micro  `json:"spent"` // captured + still reserved, in the window
	Remaining   *credits.Micro `json:"remaining"`
	Percent     *float64       `json:"percent"`
	WindowStart time.Time      `json:"windowStart"`
	ResetAt     *time.Time     `json:"resetAt"`
}

func state(scope string, id int64, name string, mb *credits.Micro, period string, spent credits.Micro, start, reset time.Time) BudgetState {
	b := BudgetState{Scope: scope, ID: id, Name: name, MaxBudget: mb, Period: normPeriod(period), Spent: spent, WindowStart: start}
	if !reset.IsZero() {
		r := reset
		b.ResetAt = &r
	}
	if mb != nil {
		rem := max(*mb-spent, 0)
		b.Remaining = &rem
		pct := 100.0
		if *mb > 0 {
			pct = float64(spent) / float64(*mb) * 100
		}
		b.Percent = &pct
	}
	return b
}

// KeyBudget returns the state of key id's cap and of its team's (nil when the key has no team).
func (s *Store) KeyBudget(id int64, name string, now time.Time) (BudgetState, *BudgetState, error) {
	l, err := keyLimits(s.db, id)
	if err != nil {
		return BudgetState{}, nil, err
	}
	start, reset := PeriodWindow(l.BudgetPeriod, now)
	spent, err := s.KeySpend(id, start)
	if err != nil {
		return BudgetState{}, nil, err
	}
	ks := state("key", id, name, l.MaxBudget, l.BudgetPeriod, spent, start, reset)
	ks.Team = l.Team
	if l.Team == 0 {
		return ks, nil, nil
	}
	o, err := s.KeyOwner(id)
	if err != nil {
		return ks, nil, err
	}
	t, err := s.Team(o, l.Team)
	if err != nil {
		return ks, nil, nil
	}
	ts, err := s.teamState(t, now, "")
	return ks, &ts, err
}

// TeamBudget returns the state of team t's cap in its current window.
func (s *Store) TeamBudget(t Team, now time.Time) (BudgetState, error) {
	return s.teamState(t, now, "")
}

func (s *Store) teamState(t Team, now time.Time, period string) (BudgetState, error) {
	if period == "" {
		period = t.BudgetPeriod
	}
	start, reset := PeriodWindow(period, now)
	spent, err := s.TeamSpend(t.ID, start)
	return state("team", t.ID, t.Name, t.MaxBudget, period, spent, start, reset), err
}

// BudgetReport is the spend of an owner's client keys and teams, each in its own current window (or, with period
// set, in the current window of that period).
func (s *Store) BudgetReport(owner int64, period string, now time.Time) (keys, teams []BudgetState, err error) {
	if !ValidPeriod(period) {
		return nil, nil, errors.New(`period: "none", "daily", "weekly" or "monthly"`)
	}
	ts, err := s.Teams(owner)
	if err != nil {
		return nil, nil, err
	}
	teams = []BudgetState{}
	for _, t := range ts {
		st, err := s.teamState(t, now, period)
		if err != nil {
			return nil, nil, err
		}
		teams = append(teams, st)
	}
	rows, err := s.db.Query(`SELECT id, name FROM keys WHERE owner_id=? AND kind='client' AND revoked_at IS NULL ORDER BY name`, owner)
	if err != nil {
		return nil, nil, err
	}
	type kn struct {
		id   int64
		name string
	}
	var ks []kn
	for rows.Next() {
		var k kn
		if err := rows.Scan(&k.id, &k.name); err != nil {
			rows.Close()
			return nil, nil, err
		}
		ks = append(ks, k)
	}
	rows.Close()
	keys = []BudgetState{}
	for _, k := range ks {
		l, err := keyLimits(s.db, k.id)
		if err != nil {
			return nil, nil, err
		}
		p := period
		if p == "" {
			p = l.BudgetPeriod
		}
		start, reset := PeriodWindow(p, now)
		spent, err := s.KeySpend(k.id, start)
		if err != nil {
			return nil, nil, err
		}
		st := state("key", k.id, k.name, l.MaxBudget, p, spent, start, reset)
		st.Team = l.Team
		keys = append(keys, st)
	}
	return keys, teams, nil
}

// --- alerts ---

// Alert formats.
const (
	AlertJSON  = "json"
	AlertSlack = "slack"
)

// DefaultThresholds are the budget alert thresholds (percent) of owners without a config.
var DefaultThresholds = []int{50, 80, 100}

// AlertConfig is an owner's budget alert settings.
type AlertConfig struct {
	Owner      int64     `json:"owner"`
	Thresholds []int     `json:"thresholds"`
	WebhookURL string    `json:"webhookUrl"`
	Format     string    `json:"format"`
	Enabled    bool      `json:"enabled"`
	UpdatedAt  time.Time `json:"updatedAt,omitzero"`
}

// AlertConfigOf returns owner's alert settings (defaults when none are stored: default thresholds, no webhook).
func (s *Store) AlertConfigOf(owner int64) (AlertConfig, error) {
	c := AlertConfig{Owner: owner, Thresholds: append([]int{}, DefaultThresholds...), Format: AlertJSON, Enabled: true}
	var th string
	var en int
	var upd int64
	err := s.db.QueryRow(`SELECT thresholds, webhook_url, format, enabled, updated_at FROM alert_configs WHERE owner_id=?`, owner).
		Scan(&th, &c.WebhookURL, &c.Format, &en, &upd)
	if errors.Is(err, sql.ErrNoRows) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	_ = json.Unmarshal([]byte(th), &c.Thresholds)
	c.Enabled, c.UpdatedAt = en == 1, time.UnixMilli(upd).UTC()
	return c, nil
}

// SetAlertConfig stores owner's alert settings. The webhook URL must already be validated by the caller.
func (s *Store) SetAlertConfig(c AlertConfig) (AlertConfig, error) {
	if _, err := s.Owner(c.Owner); err != nil {
		return c, fmt.Errorf("owner: no owner with id %d", c.Owner)
	}
	if c.Format == "" {
		c.Format = AlertJSON
	}
	if c.Format != AlertJSON && c.Format != AlertSlack {
		return c, errors.New(`format: "json" or "slack"`)
	}
	if len(c.Thresholds) == 0 || len(c.Thresholds) > 10 {
		return c, errors.New("thresholds: 1 to 10 percentages")
	}
	for _, t := range c.Thresholds {
		if t < 1 || t > 1000 {
			return c, errors.New("thresholds: percentages from 1 to 1000")
		}
	}
	th, _ := json.Marshal(c.Thresholds)
	en := 0
	if c.Enabled {
		en = 1
	}
	if _, err := s.db.Exec(`INSERT INTO alert_configs(owner_id,thresholds,webhook_url,format,enabled,updated_at) VALUES(?,?,?,?,?,?)
		ON CONFLICT(owner_id) DO UPDATE SET thresholds=excluded.thresholds, webhook_url=excluded.webhook_url, format=excluded.format,
		enabled=excluded.enabled, updated_at=excluded.updated_at`, c.Owner, string(th), c.WebhookURL, c.Format, en, time.Now().UnixMilli()); err != nil {
		return c, err
	}
	return s.AlertConfigOf(c.Owner)
}

// ClaimAlert records that threshold fired for (scope, id) in the window starting at windowStart. It returns false
// when it fired before, so every threshold fires at most once per window, across restarts and concurrent checks.
func (s *Store) ClaimAlert(scope string, id int64, windowStart time.Time, threshold int, spent, maxBudget credits.Micro) (bool, error) {
	res, err := s.db.Exec(`INSERT OR IGNORE INTO alerts_fired(scope,scope_id,window_start,threshold,fired_at,spent,max_budget) VALUES(?,?,?,?,?,?,?)`,
		scope, id, windowStart.UnixMilli(), threshold, time.Now().UnixMilli(), int64(spent), int64(maxBudget))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}
