// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

// Budgets and their alerts (docs/SERVER.md, "Budgets, teams and alerts").
//
// Spend is never a mutable counter: it is derived from the holds table (the ledger's reservations), as the sum of
// what was captured plus what is still reserved by open holds, over holds created in the current budget window.
// Reserve checks the key's and its team's caps inside the same ledger transaction that places the hold, so
// concurrent relay calls and multi-use direct tickets (price × uses) can never overshoot a budget.
const budgetSchema = `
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
	ks, err := s.keyState(id, name, l, now)
	if err != nil {
		return BudgetState{}, nil, err
	}
	t, ok, err := s.teamOf(id, l)
	if err != nil || !ok {
		return ks, nil, err
	}
	ts, err := s.teamState(t, now, "")
	return ks, &ts, err
}

// KeyCaps is KeyBudget for the request path: only the caps that exist, nil for a key or team without one. Spend is
// a sum over the window's holds (for period none: every hold the key ever had), so it is not computed for nothing.
func (s *Store) KeyCaps(id int64, name string, now time.Time) (key, team *BudgetState, err error) {
	l, err := keyLimits(s.db, id)
	if err != nil {
		return nil, nil, err
	}
	if l.MaxBudget != nil {
		ks, err := s.keyState(id, name, l, now)
		if err != nil {
			return nil, nil, err
		}
		key = &ks
	}
	t, ok, err := s.teamOf(id, l)
	if err != nil || !ok || t.MaxBudget == nil {
		return key, nil, err
	}
	ts, err := s.teamState(t, now, "")
	if err != nil {
		return nil, nil, err
	}
	return key, &ts, nil
}

func (s *Store) keyState(id int64, name string, l KeyLimits, now time.Time) (BudgetState, error) {
	start, reset := PeriodWindow(l.BudgetPeriod, now)
	spent, err := s.KeySpend(id, start)
	st := state("key", id, name, l.MaxBudget, l.BudgetPeriod, spent, start, reset)
	st.Team = l.Team
	return st, err
}

// teamOf is the team of key id (ok false when it has none, or the team was deleted meanwhile).
func (s *Store) teamOf(id int64, l KeyLimits) (t Team, ok bool, err error) {
	if l.Team == 0 {
		return t, false, nil
	}
	o, err := s.KeyOwner(id)
	if err != nil {
		return t, false, err
	}
	t, err = s.Team(o, l.Team)
	if errors.Is(err, ErrTeamNotFound) {
		return t, false, nil
	}
	return t, err == nil, err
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

func validAlerts(c *AlertConfig) error {
	if c.Format == "" {
		c.Format = AlertJSON
	}
	if c.Format != AlertJSON && c.Format != AlertSlack {
		return errors.New(`format: "json" or "slack"`)
	}
	if len(c.Thresholds) == 0 || len(c.Thresholds) > 10 {
		return errors.New("thresholds: 1 to 10 percentages")
	}
	for _, t := range c.Thresholds {
		if t < 1 || t > 1000 {
			return errors.New("thresholds: percentages from 1 to 1000")
		}
	}
	return nil
}

// SetAlertConfig stores owner's alert settings. The webhook URL must already be validated by the caller.
func (s *Store) SetAlertConfig(c AlertConfig) (AlertConfig, error) {
	if _, err := s.Owner(c.Owner); err != nil {
		return c, fmt.Errorf("owner: no owner with id %d", c.Owner)
	}
	if err := validAlerts(&c); err != nil {
		return c, err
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
