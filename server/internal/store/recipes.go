// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"
)

const recipeSchema = `
CREATE TABLE IF NOT EXISTS recipes (
  id         TEXT NOT NULL,
  version    INTEGER NOT NULL,
  title      TEXT NOT NULL,
  doc        TEXT NOT NULL,
  key_id     TEXT NOT NULL,
  source     TEXT NOT NULL CHECK (source IN ('seed','upload')),
  created_at INTEGER NOT NULL,
  PRIMARY KEY (id, version)
);

CREATE TABLE IF NOT EXISTS recipe_status (
  id             INTEGER PRIMARY KEY,
  recipe_id      TEXT NOT NULL,
  recipe_version INTEGER NOT NULL,
  node           TEXT NOT NULL,
  device_id      INTEGER REFERENCES devices(id),
  status         TEXT NOT NULL CHECK (status IN ('applied','failed','skipped','revoked')),
  notes          TEXT NOT NULL DEFAULT '',
  created_at     INTEGER NOT NULL,
  UNIQUE (recipe_id, recipe_version, node)
);
CREATE INDEX IF NOT EXISTS recipe_status_recipe ON recipe_status(recipe_id);
`

// StoredRecipe is a recipe row: Doc is the signed recipe in canonical JSON.
type StoredRecipe struct {
	ID        string    `json:"id"`
	Version   int       `json:"version"`
	Title     string    `json:"title"`
	Doc       string    `json:"-"`
	KeyID     string    `json:"keyId"`
	Source    string    `json:"source"`
	CreatedAt time.Time `json:"createdAt"`
}

// ErrRecipeExists refuses a second upload of the same id and version.
var ErrRecipeExists = errors.New("this recipe version is already stored (raise version, or delete it first)")

// AddRecipe stores a verified recipe. With replace an existing id+version is overwritten; seeding uses
// ignoreExisting so restarts never touch uploaded rows.
func (s *Store) AddRecipe(r StoredRecipe, replace bool) error {
	q := `INSERT INTO recipes(id,version,title,doc,key_id,source,created_at) VALUES(?,?,?,?,?,?,?)`
	if replace {
		q += ` ON CONFLICT(id,version) DO UPDATE SET title=excluded.title, doc=excluded.doc, key_id=excluded.key_id, source=excluded.source, created_at=excluded.created_at`
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now()
	}
	_, err := s.db.Exec(q, r.ID, r.Version, r.Title, r.Doc, r.KeyID, r.Source, r.CreatedAt.UnixMilli())
	if err != nil && !replace && isUnique(err) {
		return ErrRecipeExists
	}
	return err
}

// SeedRecipe stores r unless that id+version was seeded before (so a seeded recipe an admin deleted stays deleted)
// or already exists; it reports whether it was added.
func (s *Store) SeedRecipe(r StoredRecipe) (bool, error) {
	mk := "seed_recipe:" + r.ID + "@" + strconv.Itoa(r.Version)
	if s.meta(mk) != "" {
		return false, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback() //nolint:errcheck
	res, err := tx.Exec(`INSERT OR IGNORE INTO recipes(id,version,title,doc,key_id,source,created_at) VALUES(?,?,?,?,?,'seed',?)`,
		r.ID, r.Version, r.Title, r.Doc, r.KeyID, time.Now().UnixMilli())
	if err != nil {
		return false, err
	}
	if err := s.setMeta(tx, mk, "1"); err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, tx.Commit()
}

func isUnique(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "UNIQUE constraint") || strings.Contains(err.Error(), "PRIMARY KEY"))
}

func scanRecipes(rows *sql.Rows) ([]StoredRecipe, error) {
	defer rows.Close()
	var out []StoredRecipe
	for rows.Next() {
		var r StoredRecipe
		var ms int64
		if err := rows.Scan(&r.ID, &r.Version, &r.Title, &r.Doc, &r.KeyID, &r.Source, &ms); err != nil {
			return nil, err
		}
		r.CreatedAt = time.UnixMilli(ms).UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

// Recipes lists every stored recipe version, by id then version (newest last).
func (s *Store) Recipes() ([]StoredRecipe, error) {
	rows, err := s.db.Query(`SELECT id,version,title,doc,key_id,source,created_at FROM recipes ORDER BY id, version`)
	if err != nil {
		return nil, err
	}
	return scanRecipes(rows)
}

// RecipeVersions lists the versions of one recipe, newest first.
func (s *Store) RecipeVersions(id string) ([]StoredRecipe, error) {
	rows, err := s.db.Query(`SELECT id,version,title,doc,key_id,source,created_at FROM recipes WHERE id=? ORDER BY version DESC`, id)
	if err != nil {
		return nil, err
	}
	return scanRecipes(rows)
}

// DeleteRecipe removes one version (version > 0) or all versions of id; it reports how many rows went.
func (s *Store) DeleteRecipe(id string, version int) (int64, error) {
	var res sql.Result
	var err error
	if version > 0 {
		res, err = s.db.Exec(`DELETE FROM recipes WHERE id=? AND version=?`, id, version)
	} else {
		res, err = s.db.Exec(`DELETE FROM recipes WHERE id=?`, id)
	}
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RecipeStatus is one node's report on applying a recipe.
type RecipeStatus struct {
	Recipe  string `json:"recipe"`
	Version int    `json:"version"`
	Node    string `json:"node"`
	// Owner is the owner of the reporting node's key (0: HomeOwner; negative: unknown, stored unattributed). Only
	// the operator's reports file their device as an operator row; other owners' devices stay node rows.
	Owner     int64     `json:"-"`
	Device    *Device   `json:"device,omitempty"`
	Status    string    `json:"status"`
	Notes     string    `json:"notes,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// AddRecipeStatus records (replacing) a node's latest status for a recipe version. The device is optional; when
// given it is filed in the registry's device table, so "verified on N devices" counts distinct devices.
func (s *Store) AddRecipeStatus(st RecipeStatus) error {
	switch st.Status {
	case "applied", "failed", "skipped", "revoked": // revoked: a removed key or a revocation list (docs/REVOCATION.md)
	default:
		return errors.New(`status: applied, failed, skipped or revoked`)
	}
	if len(st.Notes) > 2000 {
		st.Notes = st.Notes[:2000]
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if st.Owner == 0 {
		st.Owner = HomeOwner
	} else if st.Owner < 0 {
		st.Owner = 0
	}
	prov := ProvNode
	if st.Owner == HomeOwner {
		prov = ProvOperator
	}
	var devID any
	if st.Device != nil {
		if id, err := upsertDevice(tx, *st.Device, prov); err == nil {
			devID = id
		}
	}
	_, err = tx.Exec(`INSERT INTO recipe_status(recipe_id,recipe_version,node,device_id,status,notes,created_at,owner_id) VALUES(?,?,?,?,?,?,?,?)
		ON CONFLICT(recipe_id,recipe_version,node) DO UPDATE SET device_id=excluded.device_id, status=excluded.status, notes=excluded.notes,
		  created_at=excluded.created_at, owner_id=excluded.owner_id`, st.Recipe, st.Version, st.Node, devID, st.Status, st.Notes, time.Now().UnixMilli(), st.Owner)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// RecipeStatuses lists the reports for one recipe (all versions; empty id = all recipes), newest first.
func (s *Store) RecipeStatuses(id string, limit int) ([]RecipeStatus, error) {
	if limit <= 0 || limit > 5000 {
		limit = 500
	}
	q := `SELECT r.recipe_id, r.recipe_version, r.node, r.status, r.notes, r.created_at,
	        d.name, d.manufacturer, d.model, d.soc, d.os, d.ram_mb
	      FROM recipe_status r LEFT JOIN devices d ON d.id = r.device_id`
	args := []any{}
	if id != "" {
		q += ` WHERE r.recipe_id=?`
		args = append(args, id)
	}
	q += ` ORDER BY r.created_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RecipeStatus
	for rows.Next() {
		var st RecipeStatus
		var ms int64
		var name, man, mod, soc, os sql.NullString
		var ram sql.NullInt64
		if err := rows.Scan(&st.Recipe, &st.Version, &st.Node, &st.Status, &st.Notes, &ms, &name, &man, &mod, &soc, &os, &ram); err != nil {
			return nil, err
		}
		st.CreatedAt = time.UnixMilli(ms).UTC()
		if man.Valid {
			st.Device = &Device{Name: name.String, Manufacturer: man.String, Model: mod.String, SoC: soc.String, OS: os.String, RAMMB: int(ram.Int64)}
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// RecipeCounts is how many distinct devices reported each status for a recipe (any version).
type RecipeCounts struct {
	Applied, Failed, Skipped, Revoked int
	Devices                           []Device // devices with an applied status (with their provenance)
}

// RecipeStats returns the per-recipe device counts, by recipe id.
func (s *Store) RecipeStats() (map[string]*RecipeCounts, error) {
	rows, err := s.db.Query(`SELECT r.recipe_id, r.status, d.id, d.name, d.manufacturer, d.model, d.soc, d.os, d.ram_mb, d.provenance
		FROM recipe_status r JOIN devices d ON d.id = r.device_id
		GROUP BY r.recipe_id, r.status, d.id ORDER BY r.recipe_id, d.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*RecipeCounts{}
	for rows.Next() {
		var id, status string
		var d Device
		if err := rows.Scan(&id, &status, &d.ID, &d.Name, &d.Manufacturer, &d.Model, &d.SoC, &d.OS, &d.RAMMB, &d.Provenance); err != nil {
			return nil, err
		}
		c := out[id]
		if c == nil {
			c = &RecipeCounts{}
			out[id] = c
		}
		switch status {
		case "applied":
			c.Applied++
			c.Devices = append(c.Devices, d)
		case "failed":
			c.Failed++
		case "skipped":
			c.Skipped++
		case "revoked":
			c.Revoked++
		}
	}
	return out, rows.Err()
}

// AppliedRecipes is the recipes (with their documents) whose latest status reported by node is "applied", newest
// version per recipe id. The account pages use it to list models a recipe installed on a device that has not
// reported them yet (a node reports its models only while it serves).
func (s *Store) AppliedRecipes(node string) ([]StoredRecipe, error) {
	rows, err := s.db.Query(`SELECT r.id, r.version, r.title, r.doc, r.key_id, r.source, r.created_at
	      FROM recipe_status st JOIN recipes r ON r.id = st.recipe_id AND r.version = st.recipe_version
	     WHERE st.node = ? AND st.status = 'applied'
	       AND st.recipe_version = (SELECT MAX(s2.recipe_version) FROM recipe_status s2
	                                 WHERE s2.node = st.node AND s2.recipe_id = st.recipe_id AND s2.status = 'applied')
	     ORDER BY r.id`, node)
	if err != nil {
		return nil, err
	}
	return scanRecipes(rows)
}
