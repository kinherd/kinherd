// SPDX-License-Identifier: Apache-2.0

package export

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

func sample() *File {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	mb := int64(5_000_000)
	return &File{Format: Format, ExportedAt: now, Hub: "hub-a", Owner: Owner{ID: 2, Name: "alice", CreatedAt: now},
		Account: Account{Handle: "alice", DisplayName: "Alice", Status: "active", CreatedAt: now,
			Limits:   Limits{MaxKeys: 5, MaxNodes: 5, RatePerMin: 60, DailyQuota: 1000, MonthlyBytes: 1 << 30, MaxInFlight: 4},
			Settings: Settings{Alerts: &Alerts{Thresholds: []int{50, 100}, Format: "json", Enabled: true, WebhookOrigin: "https://hooks.example.com"}}},
		Keys:     []Key{{Name: "alice.laptop", Scopes: []string{"*"}, Enabled: true, Routing: "balanced", CreatedAt: now, Team: "home", MaxBudget: &mb, BudgetPeriod: "monthly"}},
		Nodes:    []Node{{Name: "alice.tv", CreatedAt: now, Models: []string{"clip"}, Device: &Device{Alg: "ed25519", Pub: "AAAA", Fingerprint: strings.Repeat("ab", 32), Short: "abab abab abab abab abab", SeenAt: now}}},
		Pairings: []Pairing{{Node: "alice.tv", Status: "approved", Source: "device", CreatedAt: now}},
		Groups:   []Group{{Name: "family", CreatedAt: now, Members: []Member{{Handle: "bob", Status: "active"}}, Shares: []Share{{Node: "alice.tv", Models: []string{"*"}}}}},
		Teams:    []Team{{Name: "home", BudgetPeriod: "none", Models: []string{}}},
		Usage:    []Usage{{Day: "2026-11-20", Key: "alice.laptop", Model: "clip", Requests: 3}},
		Events:   []Event{{TS: now, Actor: "account", Event: "sign-in", Detail: "passkey"}},
	}
}

func encode(t testing.TB, f *File) []byte {
	b, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDecodeRoundTrip(t *testing.T) {
	f := sample()
	got, err := Decode(bytes.NewReader(encode(t, f)))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, f) {
		t.Fatalf("round trip:\n%+v\n%+v", got, f)
	}
}

func TestDecodeRefusals(t *testing.T) {
	good := string(encode(t, sample()))
	for name, tc := range map[string]struct {
		in   string
		want error
		text string
	}{
		"other version":  {in: strings.Replace(good, `"aigw-export-v1"`, `"aigw-export-v2"`, 1), want: ErrVersion},
		"no version":     {in: `{"hub":"x"}`, want: ErrVersion},
		"unknown field":  {in: strings.Replace(good, `"hub":"hub-a"`, `"hub":"hub-a","passkeys":[]`, 1), text: "unknown field"},
		"nested unknown": {in: strings.Replace(good, `"name":"alice.laptop"`, `"name":"alice.laptop","secret":"x"`, 1), text: "unknown field"},
		"two objects":    {in: good + good},
		"not json":       {in: "nope", text: "not an export file"},
		"negative":       {in: strings.Replace(good, `"maxKeys":5`, `"maxKeys":-1`, 1), text: "negative"},
		"long name":      {in: strings.Replace(good, `"handle":"alice"`, `"handle":"`+strings.Repeat("a", 200)+`"`, 1), text: "account.handle"},
	} {
		_, err := Decode(strings.NewReader(tc.in))
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if tc.want != nil && !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
		if tc.text != "" && !strings.Contains(err.Error(), tc.text) {
			t.Errorf("%s: %v, want %q", name, err, tc.text)
		}
	}
	// size cap, before any parsing
	big := `{"format":"aigw-export-v1","hub":"` + strings.Repeat("x", MaxBytes) + `"}`
	if _, err := Decode(strings.NewReader(big)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("too large: %v", err)
	}
	// bounded arrays
	f := sample()
	for range MaxGroups {
		f.Groups = append(f.Groups, f.Groups[0])
	}
	if _, err := Decode(bytes.NewReader(encode(t, f))); err == nil || !strings.Contains(err.Error(), "groups: at most") {
		t.Fatalf("too many groups: %v", err)
	}
	f = sample()
	for range MaxMembers {
		f.Groups[0].Members = append(f.Groups[0].Members, Member{Handle: "x", Status: "invited"})
	}
	if _, err := Decode(bytes.NewReader(encode(t, f))); err == nil || !strings.Contains(err.Error(), "members: at most") {
		t.Fatalf("too many members: %v", err)
	}
}

// The JSON Schema in docs/ names exactly the fields of the Go types, at every level.
func TestSchemaMatchesTypes(t *testing.T) {
	raw, err := os.ReadFile("../../../docs/schema/aigw-export-v1.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	compare(t, "file", schema, reflect.TypeOf(File{}))
}

func compare(t *testing.T, at string, s map[string]any, typ reflect.Type) {
	for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice {
		typ = typ.Elem()
		if items, ok := s["items"].(map[string]any); ok {
			s = items
		}
	}
	if typ.Kind() != reflect.Struct || typ == reflect.TypeOf(time.Time{}) {
		return
	}
	props, _ := s["properties"].(map[string]any)
	if s["additionalProperties"] != false {
		t.Errorf("%s: additionalProperties must be false", at)
	}
	var want, got []string
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		name := strings.Split(f.Tag.Get("json"), ",")[0]
		want = append(want, name)
		sub, ok := props[name].(map[string]any)
		if !ok {
			continue
		}
		compare(t, at+"."+name, sub, f.Type)
	}
	for k := range props {
		got = append(got, k)
	}
	sort.Strings(want)
	sort.Strings(got)
	if !reflect.DeepEqual(want, got) {
		t.Errorf("%s: schema properties %v, Go fields %v", at, got, want)
	}
}

func FuzzDecode(f *testing.F) {
	f.Add(encode(f, sample()))
	f.Add([]byte(`{"format":"aigw-export-v1"}`))
	f.Add([]byte(`{"format":"aigw-export-v1","keys":[{"name":"` + strings.Repeat("a", 300) + `"}]}`))
	f.Add([]byte(`{"format":"aigw-export-v1","nodes":null,"groups":[{"members":[{}]}]}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		got, err := Decode(bytes.NewReader(b))
		if err != nil {
			return
		}
		if got.Format != Format || got.Validate() != nil || len(got.Keys) > MaxKeys || len(got.Groups) > MaxGroups {
			t.Fatalf("Decode accepted an invalid file")
		}
		// what Decode accepts encodes and decodes to the same file
		again, err := Decode(bytes.NewReader(encode(t, got)))
		if err != nil {
			t.Fatalf("re-decode: %v", err)
		}
		if len(again.Keys) != len(got.Keys) || len(again.Nodes) != len(got.Nodes) {
			t.Fatal("re-decode changed the file")
		}
	})
}
