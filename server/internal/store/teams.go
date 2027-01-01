// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

// Teams and the limits of keys (docs/SERVER.md, "Budgets, teams and alerts"): who may spend and use how much.
const teamSchema = `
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
`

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
	tx, err := s.db.Begin()
	if err != nil {
		return Team{}, err
	}
	defer tx.Rollback() //nolint:errcheck
	id, err := s.newTeamID(tx)
	if err != nil {
		return Team{}, err
	}
	_, err = tx.Exec(`INSERT INTO teams(id,owner_id,name,max_budget,budget_period,rate_per_min,tpm_limit,models,created_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		id, owner, t.Name, nullMicro(t.MaxBudget), t.BudgetPeriod, t.RatePerMin, t.TPMLimit, string(models), time.Now().UnixMilli())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return Team{}, ErrTeamExists
		}
		return Team{}, err
	}
	if err := tx.Commit(); err != nil {
		return Team{}, err
	}
	return s.Team(owner, id)
}

// newTeamID is a number no team had before: the holds and fired alerts of a deleted team keep its number, and a new one
// with it would start with that spend. The last number given is kept in meta; the other tables know those from before.
func (s *Store) newTeamID(tx *sql.Tx) (int64, error) {
	const last = "teams.lastId"
	var id int64
	if err := tx.QueryRow(`SELECT 1+MAX(COALESCE((SELECT MAX(id) FROM teams),0), COALESCE((SELECT MAX(team_id) FROM holds),0),
		COALESCE((SELECT MAX(scope_id) FROM alerts_fired WHERE scope='team'),0),
		COALESCE((SELECT CAST(v AS INTEGER) FROM meta WHERE k=?),0))`, last).Scan(&id); err != nil {
		return 0, err
	}
	return id, s.setMeta(tx, last, strconv.FormatInt(id, 10))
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
func (s *Store) Team(owner, id int64) (Team, error) { return teamByID(s.db, owner, id) }

func teamByID(q queryRower, owner, id int64) (Team, error) {
	t, err := scanTeam(q.QueryRow(teamSelect+` WHERE t.id=? AND t.owner_id=?`, id, owner))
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
	tx, err := s.db.Begin() // read and write under the write lock, or two changes at once lose one
	if err != nil {
		return Team{}, err
	}
	defer tx.Rollback() //nolint:errcheck
	t, err := teamByID(tx, owner, id)
	if err != nil {
		return t, err
	}
	if err := applyTeamInput(&t, in); err != nil {
		return t, err
	}
	models, _ := json.Marshal(t.Models)
	_, err = tx.Exec(`UPDATE teams SET name=?, max_budget=?, budget_period=?, rate_per_min=?, tpm_limit=?, models=? WHERE id=? AND owner_id=?`,
		t.Name, nullMicro(t.MaxBudget), t.BudgetPeriod, t.RatePerMin, t.TPMLimit, string(models), id, owner)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return t, ErrTeamExists
		}
		return t, err
	}
	if err := tx.Commit(); err != nil {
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

// validateKeyLimits checks in for a key of owner (the team must be one of owner's).
func validateKeyLimits(q queryRower, owner int64, in KeyLimitsInput) error {
	if err := validateCap(in.MaxBudget, in.BudgetPeriod, in.TPMLimit, nil); err != nil {
		return err
	}
	if in.Team != nil && *in.Team != 0 {
		if _, err := teamByID(q, owner, *in.Team); err != nil {
			return fmt.Errorf("team: owner %d has no team %d", owner, *in.Team)
		}
	}
	return nil
}

// SetKeyLimits applies in to key id. The team must belong to the key's owner.
func (s *Store) SetKeyLimits(id int64, in KeyLimitsInput) (KeyLimits, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return KeyLimits{}, err
	}
	defer tx.Rollback() //nolint:errcheck
	l, err := setKeyLimits(tx, id, in)
	if err != nil {
		return l, err
	}
	return l, tx.Commit()
}

// setKeyLimits reads, changes and writes key id's limits in the caller's transaction, so no change made at the
// same time is lost.
func setKeyLimits(tx *sql.Tx, id int64, in KeyLimitsInput) (KeyLimits, error) {
	var owner int64
	if err := tx.QueryRow(`SELECT owner_id FROM keys WHERE id=?`, id).Scan(&owner); err != nil {
		return KeyLimits{}, err
	}
	if err := validateKeyLimits(tx, owner, in); err != nil {
		return KeyLimits{}, err
	}
	cur, err := keyLimits(tx, id)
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
	if _, err := tx.Exec(`INSERT INTO key_limits(key_id,team_id,max_budget,budget_period,tpm_limit) VALUES(?,?,?,?,?)
		ON CONFLICT(key_id) DO UPDATE SET team_id=excluded.team_id, max_budget=excluded.max_budget, budget_period=excluded.budget_period,
		tpm_limit=excluded.tpm_limit`, id, team, nullMicro(cur.MaxBudget), cur.BudgetPeriod, cur.TPMLimit); err != nil {
		return cur, err
	}
	return keyLimits(tx, id)
}

// attachLimits fills Limits of keys that have any.
func (s *Store) attachLimits(keys []Key) {
	for i := range keys {
		if l, err := keyLimits(s.db, keys[i].ID); err == nil && (l.Team != 0 || l.MaxBudget != nil || l.TPMLimit != 0) {
			keys[i].Limits = &l
		}
	}
}
