// SPDX-License-Identifier: Apache-2.0

// Package export defines aigw-export-v1, the file that moves one account between hubs (docs/ACCOUNTS.md,
// "Export and import"; JSON Schema: docs/schema/aigw-export-v1.schema.json).
//
// The file holds what the account owns and nothing that signs anyone in or opens a payload: no key secrets or
// hashes (client keys are re-issued on import), no node tokens, no passkeys or credential ids, no recovery codes,
// sessions, the hub's pepper or ticket keys, no webhook secrets and no request content. Decode treats the file as
// untrusted input: size cap, unknown fields refused, bounded arrays and strings.
package export

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// Format is the value of "format" in every file of this version.
const Format = "aigw-export-v1"

// MaxBytes is the largest file Decode accepts.
const MaxBytes = 16 << 20

// Upper bounds of the arrays and strings of a file.
const (
	MaxKeys      = 1000
	MaxNodes     = 1000
	MaxPairings  = 10000
	MaxGroups    = 100
	MaxMembers   = 20
	MaxShares    = 1000
	MaxTeams     = 100
	MaxUsage     = 50000
	MaxEvents    = 20000
	MaxList      = 256 // scopes, models, thresholds
	MaxString    = 512
	MaxNameBytes = 128
)

// File is one exported account.
type File struct {
	Format     string    `json:"format"`
	ExportedAt time.Time `json:"exportedAt"`
	Hub        string    `json:"hub"` // the source hub's name
	Owner      Owner     `json:"owner"`
	Account    Account   `json:"account"`
	Keys       []Key     `json:"keys"`
	Nodes      []Node    `json:"nodes"`
	Pairings   []Pairing `json:"pairings"`
	Groups     []Group   `json:"groups"`
	Teams      []Team    `json:"teams"`
	Usage      []Usage   `json:"usage,omitempty"`  // optional: daily rows of the account's keys
	Events     []Event   `json:"events,omitempty"` // optional: the account events log (without IP addresses)
}

// Owner is the account's owner row on the source hub.
type Owner struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"createdAt"`
}

// Account is the sign-in identity, its limits and settings.
type Account struct {
	Handle      string    `json:"handle"`
	DisplayName string    `json:"displayName"`
	Status      string    `json:"status"` // active | disabled (on the source hub)
	CreatedAt   time.Time `json:"createdAt"`
	Limits      Limits    `json:"limits"`
	Settings    Settings  `json:"settings"`
}

// Limits are the account's limits (0 = none for the caps).
type Limits struct {
	MaxKeys      int   `json:"maxKeys"`
	MaxNodes     int   `json:"maxNodes"`
	RatePerMin   int   `json:"ratePerMin"`
	DailyQuota   int   `json:"dailyQuota"`
	MonthlyBytes int64 `json:"monthlyBytes"`
	MaxInFlight  int   `json:"maxInFlight"`
}

// Settings are the account's other settings.
type Settings struct {
	Alerts *Alerts `json:"alerts,omitempty"`
}

// Alerts are the budget alert settings. Only the webhook's origin is exported: a webhook URL often is its own
// secret (the path or query carries the token), so it is entered again on the new hub.
type Alerts struct {
	Thresholds    []int  `json:"thresholds"`
	Format        string `json:"format"`
	Enabled       bool   `json:"enabled"`
	WebhookOrigin string `json:"webhookOrigin,omitempty"`
}

// Key is a client key's metadata. The secret, its hash and its prefix are not exported.
type Key struct {
	Name          string     `json:"name"`
	Scopes        []string   `json:"scopes"`
	RatePerMinute int        `json:"ratePerMinute"`
	DailyQuota    int        `json:"dailyQuota"`
	Enabled       bool       `json:"enabled"`
	Routing       string     `json:"routing"`
	Local         bool       `json:"local"`
	Shared        bool       `json:"shared"`
	CreatedAt     time.Time  `json:"createdAt"`
	LastUsedAt    *time.Time `json:"lastUsedAt,omitempty"`
	Team          string     `json:"team,omitempty"`
	MaxBudget     *int64     `json:"maxBudget,omitempty"` // micro-credits
	BudgetPeriod  string     `json:"budgetPeriod,omitempty"`
	TPMLimit      int        `json:"tpmLimit,omitempty"`
}

// Node is a device of the account: its name, the public device key clients pin, the models it served. Node tokens
// are not exported; the device pairs again on the new hub and keeps its device key, so pins stay valid.
type Node struct {
	Name            string     `json:"name"`
	CreatedAt       time.Time  `json:"createdAt"`
	LastSeen        *time.Time `json:"lastSeen,omitempty"`
	Models          []string   `json:"models"`
	Device          *Device    `json:"device,omitempty"`
	AwaitingPairing bool       `json:"awaitingPairing,omitempty"` // imported earlier and not paired again yet
}

// Device is a node's public device key (docs/E2E.md §2): algorithm, base64 public key, SHA-256 fingerprint.
type Device struct {
	Alg         string    `json:"alg"`
	Pub         string    `json:"pub"`
	Fingerprint string    `json:"fingerprint"`
	Short       string    `json:"short"`
	SeenAt      time.Time `json:"seenAt"`
}

// Pairing is the history of a device approval (not imported).
type Pairing struct {
	Node      string     `json:"node"`
	Status    string     `json:"status"`
	Source    string     `json:"source"`
	CreatedAt time.Time  `json:"createdAt"`
	DecidedAt *time.Time `json:"decidedAt,omitempty"`
}

// Group is a trusted group the account owns (docs/GROUPS.md), members by handle.
type Group struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"createdAt"`
	Members   []Member  `json:"members"`
	Shares    []Share   `json:"shares"`
}

// Member is one invited or joined account of a group.
type Member struct {
	Handle string `json:"handle"`
	Status string `json:"status"`
}

// Share is one of the account's devices shared in a group, with the model globs members may run.
type Share struct {
	Node   string   `json:"node"`
	Models []string `json:"models"`
}

// Team groups keys under shared caps.
type Team struct {
	Name          string   `json:"name"`
	MaxBudget     *int64   `json:"maxBudget,omitempty"` // micro-credits
	BudgetPeriod  string   `json:"budgetPeriod"`
	RatePerMinute int      `json:"ratePerMinute"`
	TPMLimit      int      `json:"tpmLimit"`
	Models        []string `json:"models"`
}

// Usage is one day × key × model row.
type Usage struct {
	Day            string `json:"day"`
	Key            string `json:"key"`
	Model          string `json:"model"`
	Requests       int64  `json:"requests"`
	Errors         int64  `json:"errors"`
	BytesIn        int64  `json:"bytesIn"`
	BytesOut       int64  `json:"bytesOut"`
	MSTotal        int64  `json:"msTotal"`
	Routes         int64  `json:"routes"`
	Tickets        int64  `json:"tickets"`
	Direct         int64  `json:"direct"`
	DirectErrors   int64  `json:"directErrors"`
	DirectBytesIn  int64  `json:"directBytesIn"`
	DirectBytesOut int64  `json:"directBytesOut"`
}

// Event is one entry of the account events log.
type Event struct {
	TS     time.Time `json:"ts"`
	Actor  string    `json:"actor"`
	Event  string    `json:"event"`
	Detail string    `json:"detail"`
}

// Decode errors.
var (
	ErrTooLarge = fmt.Errorf("the file is larger than %d MiB", MaxBytes>>20)
	ErrVersion  = errors.New(`unknown format: this hub reads "` + Format + `" files`)
)

// Decode reads one file from r: at most MaxBytes, one JSON object, no unknown fields, then Validate.
func Decode(r io.Reader) (*File, error) {
	b, err := io.ReadAll(io.LimitReader(r, MaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > MaxBytes {
		return nil, ErrTooLarge
	}
	var probe struct {
		Format string `json:"format"`
	}
	if err := json.Unmarshal(b, &probe); err != nil {
		return nil, fmt.Errorf("not an export file: %w", err)
	}
	if probe.Format != Format {
		return nil, ErrVersion
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var f File
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("export file: %w", err)
	}
	if dec.More() {
		return nil, errors.New("export file: one JSON object only")
	}
	if err := f.Validate(); err != nil {
		return nil, err
	}
	return &f, nil
}

// Validate checks the bounds of every array and string. Names, scopes, limits and the handle are checked again
// by the importer with the hub's own rules.
func (f *File) Validate() error {
	if f.Format != Format {
		return ErrVersion
	}
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	count := func(field string, n, max int) {
		if n > max {
			bad("%s: at most %d", field, max)
		}
	}
	str := func(field, s string, max int) {
		if len(s) > max {
			bad("%s: at most %d bytes", field, max)
		}
	}
	list := func(field string, l []string) {
		count(field, len(l), MaxList)
		for i, s := range l {
			str(fmt.Sprintf("%s[%d]", field, i), s, MaxNameBytes)
		}
	}
	nonNeg := func(field string, v ...int64) {
		for _, x := range v {
			if x < 0 {
				bad("%s: no negative numbers", field)
				return
			}
		}
	}
	str("hub", f.Hub, MaxNameBytes)
	str("owner.name", f.Owner.Name, MaxNameBytes)
	a := f.Account
	str("account.handle", a.Handle, MaxNameBytes)
	str("account.displayName", a.DisplayName, MaxNameBytes)
	str("account.status", a.Status, 16)
	l := a.Limits
	nonNeg("account.limits", int64(l.MaxKeys), int64(l.MaxNodes), int64(l.RatePerMin), int64(l.DailyQuota), l.MonthlyBytes, int64(l.MaxInFlight))
	if al := a.Settings.Alerts; al != nil {
		count("account.settings.alerts.thresholds", len(al.Thresholds), MaxList)
		str("account.settings.alerts.format", al.Format, 16)
		str("account.settings.alerts.webhookOrigin", al.WebhookOrigin, MaxString)
	}
	count("keys", len(f.Keys), MaxKeys)
	for i, k := range f.Keys {
		p := fmt.Sprintf("keys[%d]", i)
		str(p+".name", k.Name, MaxNameBytes)
		list(p+".scopes", k.Scopes)
		str(p+".routing", k.Routing, 16)
		str(p+".team", k.Team, MaxNameBytes)
		str(p+".budgetPeriod", k.BudgetPeriod, 16)
		nonNeg(p, int64(k.RatePerMinute), int64(k.DailyQuota), int64(k.TPMLimit))
		if k.MaxBudget != nil {
			nonNeg(p+".maxBudget", *k.MaxBudget)
		}
	}
	count("nodes", len(f.Nodes), MaxNodes)
	for i, n := range f.Nodes {
		p := fmt.Sprintf("nodes[%d]", i)
		str(p+".name", n.Name, MaxNameBytes)
		list(p+".models", n.Models)
		if d := n.Device; d != nil {
			str(p+".device.alg", d.Alg, 16)
			str(p+".device.pub", d.Pub, MaxString)
			str(p+".device.fingerprint", d.Fingerprint, 64)
			str(p+".device.short", d.Short, 32)
		}
	}
	count("pairings", len(f.Pairings), MaxPairings)
	for i, pg := range f.Pairings {
		p := fmt.Sprintf("pairings[%d]", i)
		str(p+".node", pg.Node, MaxNameBytes)
		str(p+".status", pg.Status, 16)
		str(p+".source", pg.Source, 16)
	}
	count("groups", len(f.Groups), MaxGroups)
	for i, g := range f.Groups {
		p := fmt.Sprintf("groups[%d]", i)
		str(p+".name", g.Name, MaxNameBytes)
		count(p+".members", len(g.Members), MaxMembers)
		for j, m := range g.Members {
			str(fmt.Sprintf("%s.members[%d].handle", p, j), m.Handle, MaxNameBytes)
			str(fmt.Sprintf("%s.members[%d].status", p, j), m.Status, 16)
		}
		count(p+".shares", len(g.Shares), MaxShares)
		for j, s := range g.Shares {
			str(fmt.Sprintf("%s.shares[%d].node", p, j), s.Node, MaxNameBytes)
			list(fmt.Sprintf("%s.shares[%d].models", p, j), s.Models)
		}
	}
	count("teams", len(f.Teams), MaxTeams)
	for i, t := range f.Teams {
		p := fmt.Sprintf("teams[%d]", i)
		str(p+".name", t.Name, MaxNameBytes)
		str(p+".budgetPeriod", t.BudgetPeriod, 16)
		list(p+".models", t.Models)
		nonNeg(p, int64(t.RatePerMinute), int64(t.TPMLimit))
		if t.MaxBudget != nil {
			nonNeg(p+".maxBudget", *t.MaxBudget)
		}
	}
	count("usage", len(f.Usage), MaxUsage)
	for i, u := range f.Usage {
		p := fmt.Sprintf("usage[%d]", i)
		str(p+".day", u.Day, 10)
		str(p+".key", u.Key, MaxNameBytes)
		str(p+".model", u.Model, MaxNameBytes)
		nonNeg(p, u.Requests, u.Errors, u.BytesIn, u.BytesOut, u.MSTotal, u.Routes, u.Tickets, u.Direct, u.DirectErrors, u.DirectBytesIn, u.DirectBytesOut)
	}
	count("events", len(f.Events), MaxEvents)
	for i, e := range f.Events {
		p := fmt.Sprintf("events[%d]", i)
		str(p+".actor", e.Actor, 16)
		str(p+".event", e.Event, MaxNameBytes)
		str(p+".detail", e.Detail, MaxString)
	}
	if len(errs) > 10 {
		errs = append(errs[:10], fmt.Errorf("and %d more", len(errs)-10))
	}
	return errors.Join(errs...)
}
