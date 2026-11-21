// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/compute"
)

// Device is one hardware/software combination in the compatibility registry.
type Device struct {
	ID           int64    `json:"id,omitempty"`
	Name         string   `json:"name"`
	Manufacturer string   `json:"manufacturer"`
	Model        string   `json:"model"`
	SoC          string   `json:"soc"`
	OS           string   `json:"os"`
	RAMMB        int      `json:"ramMB"`
	Accelerators []string `json:"accelerators"`
	Notes        string   `json:"notes,omitempty"`
	// Provenance is who first filed the row (seed, operator, node); only seed and operator rows are listed
	// publicly, and only they may set or change the display name and notes.
	Provenance string `json:"provenance,omitempty"`
}

// Device provenances.
const (
	ProvSeed     = "seed"
	ProvOperator = "operator"
	ProvNode     = "node"
)

// ModelEntry describes a model version in the registry.
type ModelEntry struct {
	ID      string  `json:"id"`
	Version string  `json:"version"`
	Task    string  `json:"task,omitempty"`
	SizeMB  float64 `json:"sizeMB,omitempty"`
	Source  string  `json:"source,omitempty"`
	License string  `json:"license,omitempty"`
	// Catalogue metadata for the estimator (docs/MODEL_PACKAGE.md "compute"; seed/registry.json): what the
	// package's manifest says, kept here too because the published packages predate the compute field.
	MemoryMB     int           `json:"memoryMB,omitempty"`
	Runtime      string        `json:"runtime,omitempty"`
	Accelerators []string      `json:"accelerators,omitempty"`
	Compute      *compute.Meta `json:"compute,omitempty"`
}

func validateModel(m ModelEntry) error {
	if m.MemoryMB < 0 || m.MemoryMB > 64000 || len(m.Accelerators) > 8 || len(m.Runtime) > 32 {
		return errors.New("memoryMB 0..64000, at most 8 accelerators, runtime at most 32 characters")
	}
	return m.Compute.Validate()
}

// Result is one "model M version V on device D with backend B: works/tweaks/fails" report.
type Result struct {
	ID          int64     `json:"id"`
	Model       string    `json:"model"`
	Version     string    `json:"version"`
	Device      Device    `json:"device"`
	Backend     string    `json:"backend"`
	Status      string    `json:"status"`
	P50MS       *float64  `json:"p50ms"`
	P95MS       *float64  `json:"p95ms"`
	Accuracy    string    `json:"accuracy,omitempty"`
	Tweaks      string    `json:"tweaks,omitempty"`
	Notes       string    `json:"notes,omitempty"`
	Source      string    `json:"source"`
	SubmittedBy string    `json:"submittedBy"`
	Date        time.Time `json:"date"`
	// Owner is the account the submission came from (HomeOwner for the admin key, the seed and the operator's own
	// nodes): the unit of k-anonymity in the public aggregates (docs/DEVICE_PROBE.md "Public benchmark registry").
	Owner int64 `json:"owner,omitempty"`
	// Via tags how the result arrived: frame (a node's benchmark frame), api (POST /v1/registry/results), seed.
	Via string `json:"via,omitempty"`
	// Hidden by a moderator; NodeExcluded: its node's submissions are excluded. Neither is aggregated or public.
	Hidden       bool `json:"hidden,omitempty"`
	NodeExcluded bool `json:"nodeExcluded,omitempty"`
	// KeyID is the node key that submitted it (0: the admin key, the seed, or unknown).
	KeyID int64 `json:"-"`
	// Trusted: the submitter counts toward the public registry's k (registry-trusted owners): the operator, or an
	// owner the operator flagged registry-trusted that is at least TrustOwnerAge old (and not a disabled account)
	// whose submitting node key was active at least TrustKeyAge. Earlier results count once the owner is trusted.
	Trusted bool `json:"trusted,omitempty"`
}

// Registry trust (docs/DEVICE_PROBE.md "Public benchmark registry"): fresh accounts and fresh node keys do not
// count toward k, so a burst of new accounts cannot make a cell public (Sybil).
const (
	TrustOwnerAge = 14 * 24 * time.Hour
	TrustKeyAge   = 7 * 24 * time.Hour
)

// Via tags (Result.Via).
const (
	ViaFrame = "frame"
	ViaAPI   = "api"
	ViaSeed  = "seed"
)

// NormStatus maps accepted spellings to works|tweaks|fails.
func NormStatus(s string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "works", "ok", "working":
		return "works", true
	case "tweaks", "works-with-tweaks", "works_with_tweaks":
		return "tweaks", true
	case "fails", "fail", "broken":
		return "fails", true
	}
	return "", false
}

// NormDevice fills the display name and checks lengths.
func NormDevice(d *Device) error {
	d.Manufacturer, d.Model = strings.TrimSpace(d.Manufacturer), strings.TrimSpace(d.Model)
	if d.Manufacturer == "" || d.Model == "" {
		return errors.New("device: manufacturer and model are required")
	}
	if d.Name == "" {
		d.Name = d.Manufacturer + " " + d.Model
		if strings.HasPrefix(strings.ToLower(d.Model), strings.ToLower(d.Manufacturer)) {
			d.Name = d.Model
		}
	}
	for _, f := range []string{d.Name, d.Manufacturer, d.Model, d.SoC, d.OS} {
		if len(f) > 128 {
			return errors.New("device: fields at most 128 characters")
		}
	}
	if len(d.Notes) > 1000 || len(d.Accelerators) > 16 {
		return errors.New("device: notes ≤ 1000 chars, ≤ 16 accelerators")
	}
	if d.Accelerators == nil {
		d.Accelerators = []string{}
	}
	return nil
}

type execer interface {
	Exec(string, ...any) (sql.Result, error)
	QueryRow(string, ...any) *sql.Row
}

// upsertDevice files a device row. prov is who files it: a node (any owner's submission) never sets or changes
// the display name or notes (its name is derived from manufacturer and model), and never downgrades a row's
// provenance; seed and operator submissions do both.
func upsertDevice(x execer, d Device, prov string) (int64, error) {
	if prov != ProvSeed && prov != ProvOperator {
		prov = ProvNode
		d.Name, d.Notes = "", ""
	}
	if err := NormDevice(&d); err != nil {
		return 0, err
	}
	acc, _ := json.Marshal(d.Accelerators)
	_, err := x.Exec(`INSERT INTO devices(name,manufacturer,model,soc,os,ram_mb,accelerators,notes,provenance) VALUES(?,?,?,?,?,?,?,?,?)
		ON CONFLICT(manufacturer,model,soc,os) DO UPDATE SET
		  name=CASE WHEN excluded.provenance!='node' THEN excluded.name ELSE devices.name END,
		  ram_mb=CASE WHEN excluded.ram_mb>0 THEN excluded.ram_mb ELSE devices.ram_mb END,
		  accelerators=CASE WHEN excluded.accelerators!='[]' THEN excluded.accelerators ELSE devices.accelerators END,
		  notes=CASE WHEN excluded.provenance!='node' AND excluded.notes!='' THEN excluded.notes ELSE devices.notes END,
		  provenance=CASE WHEN devices.provenance='node' THEN excluded.provenance ELSE devices.provenance END`,
		d.Name, d.Manufacturer, d.Model, d.SoC, d.OS, d.RAMMB, string(acc), d.Notes, prov)
	if err != nil {
		return 0, err
	}
	var id int64
	err = x.QueryRow(`SELECT id FROM devices WHERE manufacturer=? AND model=? AND soc=? AND os=?`, d.Manufacturer, d.Model, d.SoC, d.OS).Scan(&id)
	return id, err
}

func upsertModel(x execer, m ModelEntry) error {
	if err := validateModel(m); err != nil {
		return err
	}
	acc, comp := "", ""
	if len(m.Accelerators) > 0 {
		b, _ := json.Marshal(m.Accelerators)
		acc = string(b)
	}
	if m.Compute != nil {
		b, _ := json.Marshal(m.Compute)
		comp = string(b)
	}
	_, err := x.Exec(`INSERT INTO models(id,version,task,size_mb,source,license,memory_mb,runtime,accelerators,compute) VALUES(?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id,version) DO UPDATE SET
		  task=CASE WHEN excluded.task!='' THEN excluded.task ELSE models.task END,
		  size_mb=CASE WHEN excluded.size_mb>0 THEN excluded.size_mb ELSE models.size_mb END,
		  source=CASE WHEN excluded.source!='' THEN excluded.source ELSE models.source END,
		  license=CASE WHEN excluded.license!='' THEN excluded.license ELSE models.license END,
		  memory_mb=CASE WHEN excluded.memory_mb>0 THEN excluded.memory_mb ELSE models.memory_mb END,
		  runtime=CASE WHEN excluded.runtime!='' THEN excluded.runtime ELSE models.runtime END,
		  accelerators=CASE WHEN excluded.accelerators!='' THEN excluded.accelerators ELSE models.accelerators END,
		  compute=CASE WHEN excluded.compute!='' THEN excluded.compute ELSE models.compute END`,
		m.ID, m.Version, m.Task, m.SizeMB, m.Source, m.License, m.MemoryMB, m.Runtime, acc, comp)
	return err
}

// UpsertModel records model metadata (empty fields never overwrite known ones).
func (s *Store) UpsertModel(m ModelEntry) error { return upsertModel(s.db, m) }

// ValidateResult normalises a submitted result.
func ValidateResult(r *Result) error {
	r.Model, r.Version = strings.TrimSpace(r.Model), strings.TrimSpace(r.Version)
	if r.Model == "" || len(r.Model) > 64 {
		return errors.New("model: required, at most 64 characters")
	}
	if r.Version == "" {
		r.Version = "?"
	}
	st, ok := NormStatus(r.Status)
	if !ok {
		return fmt.Errorf("status: works, tweaks or fails (got %q)", r.Status)
	}
	r.Status = st
	for _, p := range []*float64{r.P50MS, r.P95MS} {
		if p != nil && (*p < 0 || *p > 1e7) {
			return errors.New("p50ms/p95ms: 0..1e7")
		}
	}
	if len(r.Backend) > 128 || len(r.Accuracy) > 1000 || len(r.Tweaks) > 2000 || len(r.Notes) > 2000 {
		return errors.New("backend ≤ 128, accuracy ≤ 1000, tweaks/notes ≤ 2000 characters")
	}
	if r.Source != "auto" && r.Source != "manual" {
		return errors.New(`source: "auto" or "manual"`)
	}
	if r.Owner == 0 {
		r.Owner = HomeOwner
	}
	if r.Owner < 0 {
		return errors.New("owner: invalid")
	}
	if len(r.Via) > 16 {
		return errors.New("via: at most 16 characters")
	}
	return NormDevice(&r.Device)
}

// AddResult stores a result. Automatic results (from node benchmarks) replace the previous automatic result of the
// same node (submitter and owner), model, version and backend, so reconnecting nodes do not flood the table and a
// node counts once per combination; a moderator's "hidden" carries over to the replacement. Manual results are
// always added.
func (s *Store) AddResult(r Result) (int64, error) {
	if err := ValidateResult(&r); err != nil {
		return 0, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck
	id, err := addResult(tx, r)
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

func addResult(tx *sql.Tx, r Result) (int64, error) {
	prov := ProvNode
	if r.Via == ViaSeed {
		prov = ProvSeed
	} else if r.Owner == HomeOwner && r.KeyID == 0 {
		prov = ProvOperator
	}
	devID, err := upsertDevice(tx, r.Device, prov)
	if err != nil {
		return 0, err
	}
	if err := upsertModel(tx, ModelEntry{ID: r.Model, Version: r.Version}); err != nil {
		return 0, err
	}
	now := r.Date
	if now.IsZero() {
		now = time.Now().UTC()
	}
	hidden := r.Hidden
	if r.Source == "auto" {
		var prev int
		_ = tx.QueryRow(`SELECT COALESCE(MAX(hidden),0) FROM results WHERE source='auto' AND model_id=? AND model_version=? AND backend=? AND submitted_by=? AND owner_id=?`,
			r.Model, r.Version, r.Backend, r.SubmittedBy, r.Owner).Scan(&prev)
		hidden = hidden || prev != 0
		if _, err := tx.Exec(`DELETE FROM results WHERE source='auto' AND model_id=? AND model_version=? AND backend=? AND submitted_by=? AND owner_id=?`,
			r.Model, r.Version, r.Backend, r.SubmittedBy, r.Owner); err != nil {
			return 0, err
		}
	}
	res, err := tx.Exec(`INSERT INTO results(model_id,model_version,device_id,backend,status,p50_ms,p95_ms,accuracy,tweaks,notes,source,submitted_by,created_at,owner_id,via,hidden,key_id)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, r.Model, r.Version, devID, r.Backend, r.Status, r.P50MS, r.P95MS, r.Accuracy, r.Tweaks, r.Notes,
		r.Source, r.SubmittedBy, now.UnixMilli(), r.Owner, r.Via, hidden, r.KeyID)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// Filter selects registry results. Device matches the device name, manufacturer, model or SoC (substring, any case)
// or its numeric id. Latest keeps only the newest result per model, version, device and backend (PerNode: and per
// submitting node, so every node's automatic result is kept). Hidden results and results of excluded nodes are left
// out unless Moderation is set. Owners, when set, keeps only results submitted by those owners.
type Filter struct {
	Model, Device, Status, Backend string
	Latest, PerNode                bool
	Moderation                     bool
	Owners                         []int64
	Limit                          int
}

// Results returns matching results, newest first.
func (s *Store) Results(f Filter) ([]Result, error) {
	where, args := []string{"1=1"}, []any{}
	if f.Model != "" {
		if strings.ContainsAny(f.Model, "*?") {
			where = append(where, "r.model_id GLOB ?")
		} else {
			where = append(where, "r.model_id=?")
		}
		args = append(args, f.Model)
	}
	if f.Status != "" {
		st, ok := NormStatus(f.Status)
		if !ok {
			return nil, fmt.Errorf("status: works, tweaks or fails")
		}
		where = append(where, "r.status=?")
		args = append(args, st)
	}
	if f.Backend != "" {
		where = append(where, "LOWER(r.backend) LIKE ?")
		args = append(args, "%"+strings.ToLower(f.Backend)+"%")
	}
	if f.Device != "" {
		if id, err := strconv.ParseInt(f.Device, 10, 64); err == nil {
			where = append(where, "d.id=?")
			args = append(args, id)
		} else {
			like := "%" + strings.ToLower(f.Device) + "%"
			where = append(where, "(LOWER(d.name) LIKE ? OR LOWER(d.manufacturer) LIKE ? OR LOWER(d.model) LIKE ? OR LOWER(d.soc) LIKE ?)")
			args = append(args, like, like, like, like)
		}
	}
	if !f.Moderation {
		where = append(where, "r.hidden=0", "x.node IS NULL")
	}
	if len(f.Owners) > 0 {
		where = append(where, "r.owner_id IN ("+strings.TrimSuffix(strings.Repeat("?,", len(f.Owners)), ",")+")")
		for _, o := range f.Owners {
			args = append(args, o)
		}
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 1000
	}
	limit = min(limit, 100000)
	now := time.Now().UnixMilli()
	trust := []any{HomeOwner, now - TrustOwnerAge.Milliseconds(), now, TrustKeyAge.Milliseconds()}
	rows, err := s.db.Query(`SELECT r.id,r.model_id,r.model_version,r.backend,r.status,r.p50_ms,r.p95_ms,r.accuracy,r.tweaks,r.notes,r.source,
		r.submitted_by,r.created_at,r.owner_id,r.via,r.hidden,x.node IS NOT NULL,r.key_id,
		CASE WHEN r.owner_id=? THEN 1
		  WHEN r.owner_id<=0 OR k.id IS NULL OR k.owner_id!=r.owner_id OR o.id IS NULL THEN 0
		  WHEN o.registry_trusted=0 OR o.created_at>? OR (u.id IS NOT NULL AND u.status!='active') THEN 0
		  WHEN COALESCE(k.revoked_at,?)-k.created_at<? THEN 0
		  ELSE 1 END,
		d.id,d.name,d.manufacturer,d.model,d.soc,d.os,d.ram_mb,d.accelerators,d.notes,d.provenance
		FROM results r JOIN devices d ON d.id=r.device_id
		LEFT JOIN registry_excluded x ON r.source='auto' AND x.node=r.submitted_by AND x.owner_id=r.owner_id
		LEFT JOIN keys k ON k.id=r.key_id AND r.key_id>0
		LEFT JOIN owners o ON o.id=r.owner_id
		LEFT JOIN users u ON u.owner_id=r.owner_id
		WHERE `+strings.Join(where, " AND ")+` ORDER BY r.created_at DESC, r.id DESC LIMIT ?`,
		append(append(trust, args...), limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Result{}
	seen := map[string]bool{}
	for rows.Next() {
		var r Result
		var p50, p95 sql.NullFloat64
		var created int64
		var acc string
		if err := rows.Scan(&r.ID, &r.Model, &r.Version, &r.Backend, &r.Status, &p50, &p95, &r.Accuracy, &r.Tweaks, &r.Notes, &r.Source,
			&r.SubmittedBy, &created, &r.Owner, &r.Via, &r.Hidden, &r.NodeExcluded, &r.KeyID, &r.Trusted, &r.Device.ID, &r.Device.Name, &r.Device.Manufacturer, &r.Device.Model, &r.Device.SoC, &r.Device.OS,
			&r.Device.RAMMB, &acc, &r.Device.Notes, &r.Device.Provenance); err != nil {
			return nil, err
		}
		if p50.Valid {
			r.P50MS = &p50.Float64
		}
		if p95.Valid {
			r.P95MS = &p95.Float64
		}
		_ = json.Unmarshal([]byte(acc), &r.Device.Accelerators)
		r.Date = time.UnixMilli(created).UTC()
		if f.Latest {
			// Seeded results that differ only in notes (e.g. fails, then tweaks) are distinct rows: keep the
			// status in the key for manual results, collapse repeated automatic reports.
			k := fmt.Sprintf("%s\x00%s\x00%d\x00%s", r.Model, r.Version, r.Device.ID, r.Backend)
			if r.Source == "manual" {
				k += "\x00" + r.Status + "\x00" + r.Tweaks
			} else if f.PerNode {
				k += fmt.Sprintf("\x00%s\x00%d", r.SubmittedBy, r.Owner)
			}
			if seen[k] {
				continue
			}
			seen[k] = true
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Devices lists every device, by name (the admin's view; see DevicesFor).
func (s *Store) Devices() ([]Device, error) { return s.devices("1=1") }

// DevicesFor lists the device rows an owner's keys may see (docs/DEVICE_PROBE.md, "Public benchmark registry"):
// the rows the seed or the operator filed, and the rows referenced by a registry result or a recipe status of the
// operator or of that owner. Another owner's node rows are never listed. The operator's own keys (HomeOwner) also
// see unattributed rows (owner 0, filed before owners were recorded) and rows no result or status references, so a
// hub without accounts lists what it always did.
func (s *Store) DevicesFor(owner int64) ([]Device, error) {
	own, orphans := scopeOwners(owner)
	return s.devices(`d.provenance IN ('seed','operator')
		OR EXISTS (SELECT 1 FROM results r WHERE r.device_id=d.id AND r.owner_id IN (?,?))
		OR EXISTS (SELECT 1 FROM recipe_status t WHERE t.device_id=d.id AND t.owner_id IN (?,?))
		OR (? AND NOT EXISTS (SELECT 1 FROM results r WHERE r.device_id=d.id)
		      AND NOT EXISTS (SELECT 1 FROM recipe_status t WHERE t.device_id=d.id))`,
		HomeOwner, own, HomeOwner, own, orphans)
}

// scopeOwners is the second owner a scoped registry list admits next to HomeOwner, and whether unreferenced rows
// count: for HomeOwner the unattributed owner 0 and true, else the owner itself and false.
func scopeOwners(owner int64) (int64, bool) {
	if owner == HomeOwner {
		return 0, true
	}
	return owner, false
}

func (s *Store) devices(where string, args ...any) ([]Device, error) {
	rows, err := s.db.Query(`SELECT id,name,manufacturer,model,soc,os,ram_mb,accelerators,notes,provenance FROM devices d WHERE `+where+` ORDER BY name`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Device{}
	for rows.Next() {
		var d Device
		var acc string
		if err := rows.Scan(&d.ID, &d.Name, &d.Manufacturer, &d.Model, &d.SoC, &d.OS, &d.RAMMB, &acc, &d.Notes, &d.Provenance); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(acc), &d.Accelerators)
		out = append(out, d)
	}
	return out, rows.Err()
}

// Models lists every model version, by id (the admin's view; see ModelsFor).
func (s *Store) Models() ([]ModelEntry, error) { return s.models("1=1") }

// ModelsFor lists the model versions an owner's keys may see: the catalogue entries no result references (the
// seed's catalogue), and the versions a registry result of the operator or of that owner references. A version
// only other owners' results name is never listed. The operator's own keys (HomeOwner) also see versions only
// unattributed results (owner 0) name, so a hub without accounts lists what it always did.
func (s *Store) ModelsFor(owner int64) ([]ModelEntry, error) {
	own, _ := scopeOwners(owner)
	return s.models(`NOT EXISTS (SELECT 1 FROM results r WHERE r.model_id=m.id AND r.model_version=m.version)
		OR EXISTS (SELECT 1 FROM results r WHERE r.model_id=m.id AND r.model_version=m.version AND r.owner_id IN (?,?))`, HomeOwner, own)
}

// PublicModels lists the model versions anyone may see: the seed's catalogue and the versions the operator's own
// results (seed, admin key, the operator's nodes) name.
func (s *Store) PublicModels() ([]ModelEntry, error) {
	return s.models(`NOT EXISTS (SELECT 1 FROM results r WHERE r.model_id=m.id AND r.model_version=m.version)
		OR EXISTS (SELECT 1 FROM results r WHERE r.model_id=m.id AND r.model_version=m.version AND r.owner_id=?)`, HomeOwner)
}

func (s *Store) models(where string, args ...any) ([]ModelEntry, error) {
	rows, err := s.db.Query(`SELECT id,version,task,size_mb,source,license,memory_mb,runtime,accelerators,compute FROM models m WHERE `+where+` ORDER BY id, version`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ModelEntry{}
	for rows.Next() {
		var m ModelEntry
		var acc, comp string
		if err := rows.Scan(&m.ID, &m.Version, &m.Task, &m.SizeMB, &m.Source, &m.License, &m.MemoryMB, &m.Runtime, &acc, &comp); err != nil {
			return nil, err
		}
		if acc != "" {
			_ = json.Unmarshal([]byte(acc), &m.Accelerators)
		}
		if comp != "" {
			var c compute.Meta
			if json.Unmarshal([]byte(comp), &c) == nil {
				m.Compute = &c
			}
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SeedFile is the format of seed/registry.json.
type SeedFile struct {
	Version int          `json:"version"`
	Devices []Device     `json:"devices"`
	Models  []ModelEntry `json:"models"`
	Results []SeedResult `json:"results"`
}

// SeedResult names its device by Device.Name.
type SeedResult struct {
	Model    string   `json:"model"`
	Version  string   `json:"version"`
	Device   string   `json:"device"`
	Backend  string   `json:"backend"`
	Status   string   `json:"status"`
	P50MS    *float64 `json:"p50ms"`
	P95MS    *float64 `json:"p95ms"`
	Accuracy string   `json:"accuracy"`
	Tweaks   string   `json:"tweaks"`
	Notes    string   `json:"notes"`
	Date     string   `json:"date"`
}

// Seed loads a seed file once per seed version: a newer version replaces the previously seeded results (rows with
// submittedBy "seed"); results submitted later are never touched. It returns whether anything was applied.
func (s *Store) Seed(b []byte) (bool, error) {
	var f SeedFile
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return false, fmt.Errorf("seed: %w", err)
	}
	cur, _ := strconv.Atoi(s.meta("seed_version"))
	if f.Version <= cur {
		return false, nil
	}
	devs := map[string]Device{}
	for _, d := range f.Devices {
		devs[d.Name] = d
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.Exec(`DELETE FROM results WHERE submitted_by='seed'`); err != nil {
		return false, err
	}
	for _, m := range f.Models {
		if err := upsertModel(tx, m); err != nil {
			return false, fmt.Errorf("seed model %s: %w", m.ID, err)
		}
	}
	// Insert oldest first so ORDER BY created_at DESC keeps the file's order for equal dates.
	sorted := append([]SeedResult(nil), f.Results...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Date < sorted[j].Date })
	for i, sr := range sorted {
		d, ok := devs[sr.Device]
		if !ok {
			return false, fmt.Errorf("seed results[%d]: unknown device %q", i, sr.Device)
		}
		r := Result{Model: sr.Model, Version: sr.Version, Device: d, Backend: sr.Backend, Status: sr.Status, P50MS: sr.P50MS, P95MS: sr.P95MS,
			Accuracy: sr.Accuracy, Tweaks: sr.Tweaks, Notes: sr.Notes, Source: "manual", SubmittedBy: "seed", Owner: HomeOwner, Via: ViaSeed}
		if sr.Date != "" {
			if t, err := time.Parse("2006-01-02", sr.Date); err == nil {
				r.Date = t.Add(time.Duration(i) * time.Second)
			}
		}
		if err := ValidateResult(&r); err != nil {
			return false, fmt.Errorf("seed results[%d]: %w", i, err)
		}
		if _, err := addResult(tx, r); err != nil {
			return false, fmt.Errorf("seed results[%d]: %w", i, err)
		}
	}
	if err := s.setMeta(tx, "seed_version", strconv.Itoa(f.Version)); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
