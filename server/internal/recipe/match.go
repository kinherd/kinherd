// SPDX-License-Identifier: Apache-2.0

package recipe

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Device is the fingerprint a recipe is matched against: the hello's device object (docs/NODE_PROTOCOL.md).
type Device struct {
	Manufacturer string   `json:"manufacturer"`
	Model        string   `json:"model"`
	SoC          string   `json:"soc"`
	OS           string   `json:"os"`
	OSVersion    string   `json:"osVersion,omitempty"`
	SDKInt       int      `json:"sdkInt,omitempty"`
	ABI          []string `json:"abi,omitempty"`
	RAMMB        int      `json:"ramMB"`
	DiskReadMBps int      `json:"diskReadMBps,omitempty"`
}

var (
	apiRe      = regexp.MustCompile(`(?i)\bAPI\s*(\d+)`)
	androidRe  = regexp.MustCompile(`(?i)android\s*([0-9][0-9.]*)`)
	verRe      = regexp.MustCompile(`[0-9]+(\.[0-9]+)*`)
	plainVerRe = regexp.MustCompile(`^[0-9]+(\.[0-9]+){0,3}$`)
)

// family guesses the OS family ("android", "linux", "mac" or "") from the fingerprint.
func (d Device) family() string {
	o := strings.ToLower(d.OS)
	switch {
	case d.SDKInt > 0 || strings.Contains(o, "android") || strings.Contains(o, "google tv"):
		return "android"
	case strings.Contains(o, "mac") || strings.Contains(o, "darwin"):
		return "mac"
	case strings.Contains(o, "linux"):
		return "linux"
	}
	return ""
}

// osVersion is the device's OS version: osVersion, else the number after "Android" in os, else the first number.
func (d Device) osVersion() string {
	if d.OSVersion != "" {
		return d.OSVersion
	}
	if m := androidRe.FindStringSubmatch(d.OS); m != nil {
		return m[1]
	}
	return verRe.FindString(apiRe.ReplaceAllString(d.OS, ""))
}

func (d Device) sdk() int {
	if d.SDKInt > 0 {
		return d.SDKInt
	}
	if m := apiRe.FindStringSubmatch(d.OS); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return 0
}

// Constraint is a comma-separated list of comparisons, all of which must hold: ">=14", ">=14,<16", "=14", "14".
type Constraint []cmp

type cmp struct {
	op string
	v  []int
}

// ParseConstraint parses a version constraint.
func ParseConstraint(s string) (Constraint, error) {
	var c Constraint
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, errors.New("empty comparison")
		}
		op := "="
		for _, o := range []string{">=", "<=", "==", "!=", ">", "<", "=", "^", "~"} {
			if strings.HasPrefix(part, o) {
				op, part = o, strings.TrimSpace(part[len(o):])
				break
			}
		}
		if op == "==" {
			op = "="
		}
		v, err := parseVersion(strings.TrimPrefix(part, "v"))
		if err != nil {
			return nil, err
		}
		c = append(c, cmp{op, v})
	}
	return c, nil
}

func parseVersion(s string) ([]int, error) {
	if !plainVerRe.MatchString(s) {
		return nil, fmt.Errorf("%q is not a version such as 14 or 6.1.2", s)
	}
	var out []int
	for _, p := range strings.Split(s, ".") {
		n, _ := strconv.Atoi(p)
		out = append(out, n)
	}
	return out, nil
}

func compare(a, b []int) int {
	for i := 0; i < len(a) || i < len(b); i++ {
		var x, y int
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

// Allows reports whether version satisfies every comparison. "=14" matches 14, 14.0 and 14.1 (a shorter version
// on the right is a prefix); "^14" is ">=14,<15" on the first component; "~14.1" is ">=14.1,<14.2" (npm style).
func (c Constraint) Allows(version string) bool {
	v, err := parseVersion(verRe.FindString(version))
	if err != nil {
		return false
	}
	for _, x := range c {
		r := compare(v, x.v)
		ok := false
		switch x.op {
		case ">=":
			ok = r >= 0
		case "<=":
			ok = r <= 0 || compare(v[:min(len(v), len(x.v))], x.v) == 0
		case ">":
			ok = r > 0 && compare(v[:min(len(v), len(x.v))], x.v) != 0
		case "<":
			ok = r < 0
		case "=":
			ok = compare(v[:min(len(v), len(x.v))], x.v) == 0
		case "!=":
			ok = compare(v[:min(len(v), len(x.v))], x.v) != 0
		case "^":
			ok = r >= 0 && v[0] == x.v[0]
		case "~":
			n := min(len(x.v), 2)
			ok = r >= 0 && compare(v[:min(len(v), n)], x.v[:n]) == 0
		}
		if !ok {
			return false
		}
	}
	return true
}

// ParseExpect parses an expectation such as "<40", "<=2000" or ">0.9" into its operator and number.
func ParseExpect(s string) (string, error) {
	s = strings.TrimSpace(s)
	for _, o := range []string{"<=", ">=", "<", ">"} {
		if strings.HasPrefix(s, o) {
			if _, err := strconv.ParseFloat(strings.TrimSpace(s[len(o):]), 64); err != nil {
				return "", fmt.Errorf("%q: the number after %s is invalid", s, o)
			}
			return o, nil
		}
	}
	return "", fmt.Errorf("%q: want <N, <=N, >N or >=N", s)
}

func globMatch(pattern, s string) bool {
	p, v := strings.ToLower(strings.TrimSpace(pattern)), strings.ToLower(strings.TrimSpace(s))
	if !strings.ContainsAny(p, "*?[") {
		return p == v
	}
	ok, err := path.Match(p, v)
	return err == nil && ok
}

// Score is how specifically r matches d: -1 when it does not match, else the weighted count of matched fields
// (model 16, soc 8, manufacturer 4, os 2 per constraint, abi 2, minRamMB 1, minDiskReadMBps 1). Higher is more
// specific. A device that does not report diskReadMBps does not match a recipe with minDiskReadMBps.
func (r *Recipe) Score(d Device) int {
	m := r.Match
	score := 0
	if fam := d.family(); fam != "" && fam != r.Node.Adapter {
		return -1
	}
	if m.Manufacturer != "" {
		if !globMatch(m.Manufacturer, d.Manufacturer) {
			return -1
		}
		score += 4
	}
	if m.Model != "" {
		if !globMatch(m.Model, d.Model) {
			return -1
		}
		score += 16
	}
	if len(m.SoC) > 0 {
		soc := strings.ToLower(d.SoC)
		ok := false
		for _, s := range m.SoC {
			if s = strings.ToLower(strings.TrimSpace(s)); s != "" && soc != "" && (strings.Contains(soc, s) || globMatch(s, soc)) {
				ok = true
			}
		}
		if !ok {
			return -1
		}
		score += 8
	}
	osc := []struct {
		c      string
		family string
		v      string
	}{{m.OS.Android, "android", d.osVersion()}, {m.OS.SDK, "android", strconv.Itoa(d.sdk())}, {m.OS.Linux, "linux", d.osVersion()},
		{m.OS.Mac, "mac", d.osVersion()}}
	for _, x := range osc {
		if x.c == "" {
			continue
		}
		c, err := ParseConstraint(x.c)
		if err != nil || d.family() != x.family || !c.Allows(x.v) {
			return -1
		}
		score += 2
	}
	if len(m.ABI) > 0 {
		ok := false
		for _, want := range m.ABI {
			for _, have := range d.ABI {
				if strings.EqualFold(strings.TrimSpace(want), strings.TrimSpace(have)) {
					ok = true
				}
			}
		}
		if !ok {
			return -1
		}
		score += 2
	}
	if m.MinRAMMB > 0 {
		if d.RAMMB < m.MinRAMMB {
			return -1
		}
		score++
	}
	if m.MinDiskReadMBps > 0 {
		if d.DiskReadMBps < m.MinDiskReadMBps {
			return -1
		}
		score++
	}
	return score
}

// Ranked is one matching recipe and its score.
type Ranked struct {
	Recipe *Recipe
	Score  int
}

// Rank returns the recipes that match d, most specific first (ties: higher version, then id). Only the highest
// version of each recipe id is considered.
func Rank(all []*Recipe, d Device) []Ranked {
	latest := map[string]*Recipe{}
	for _, r := range all {
		if cur := latest[r.ID]; cur == nil || r.Version > cur.Version {
			latest[r.ID] = r
		}
	}
	var out []Ranked
	for _, r := range latest {
		if s := r.Score(d); s >= 0 {
			out = append(out, Ranked{r, s})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if a.Recipe.Version != b.Recipe.Version {
			return a.Recipe.Version > b.Recipe.Version
		}
		return a.Recipe.ID < b.Recipe.ID
	})
	return out
}
