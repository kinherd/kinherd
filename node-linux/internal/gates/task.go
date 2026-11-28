// SPDX-License-Identifier: Apache-2.0

package gates

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Task is the optional seventh gate: a recipe's own held-out prompts (a fixture), scored strictly, with an
// accuracy floor per suite. It runs only when Options.Task is set (docs/RECIPES.md, "Task gate").
const Task = "task"

// TaskOptions are the task gate's fixture and floors.
type TaskOptions struct {
	Rows   []TaskRow          // the fixture, in order
	SHA256 string             // the fixture file's digest, for the record
	Min    map[string]float64 // suite → lowest passing strict accuracy (0..1); every suite of Rows needs one
	// TemplateKwargs go to every request as chat_template_kwargs ({"enable_thinking": false}); nil sends none.
	TemplateKwargs map[string]any
}

// TaskRow is one fixture line: the messages and tools sent, and what the answer must be.
type TaskRow struct {
	Suite     string           `json:"suite"`
	Messages  []map[string]any `json:"messages"`
	Tools     []any            `json:"tools,omitempty"`
	MaxTokens int              `json:"maxTokens,omitempty"` // default 400
	Expect    TaskExpect       `json:"expect"`
}

// TaskExpect is what a row's answer is scored against. Kinds:
//   - call: the first tool call has Name and every Args value (numbers equal, strings case-, space- and
//     leading "the"/"my"-insensitive; a Fuzzy argument passes when it has all of the expected key words);
//   - calls: every one of Calls matched by a distinct returned call, and no other call (none expected: no call);
//   - none: no tool call;
//   - chat: a non-empty answer, no tool call, and not containing Refusal (when set);
//   - followup: no tool call, and the answer contains every MustContain (case-insensitive);
//   - exact: no tool call, and the answer without punctuation equals Text (case-insensitive);
//   - reasoning: no tool call, and the last integer in the answer is Answer.
type TaskExpect struct {
	Kind        string         `json:"kind"`
	Name        string         `json:"name,omitempty"`
	Args        map[string]any `json:"args,omitempty"`
	Fuzzy       []string       `json:"fuzzy,omitempty"`
	Calls       []TaskCall     `json:"calls,omitempty"`
	Refusal     string         `json:"refusal,omitempty"`
	MustContain []string       `json:"mustContain,omitempty"`
	Text        string         `json:"text,omitempty"`
	Answer      *int64         `json:"answer,omitempty"`
}

// TaskCall is one expected call of a calls row.
type TaskCall struct {
	Name  string         `json:"name"`
	Args  map[string]any `json:"args"`
	Fuzzy []string       `json:"fuzzy,omitempty"`
}

// TaskSuite is one suite's score in the record.
type TaskSuite struct {
	Suite string  `json:"suite"`
	N     int     `json:"n"`
	Acc   float64 `json:"acc"` // strict accuracy, 3 decimals
	Min   float64 `json:"min"`
	Pass  bool    `json:"pass"`
}

// TaskRecord is the task gate's part of the proof record.
type TaskRecord struct {
	FixtureSHA256 string      `json:"fixtureSha256,omitempty"`
	Suites        []TaskSuite `json:"suites"`
}

var taskKinds = map[string]bool{"call": true, "calls": true, "none": true, "chat": true, "followup": true, "exact": true, "reasoning": true}

// ReadTaskRows reads a fixture (JSON Lines, one TaskRow each) and checks every row.
func ReadTaskRows(r io.Reader) ([]TaskRow, error) {
	var rows []TaskRow
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var row TaskRow
		d := json.NewDecoder(strings.NewReader(line))
		d.UseNumber()
		d.DisallowUnknownFields()
		if err := d.Decode(&row); err != nil {
			return nil, fmt.Errorf("task fixture line %d: %v", n, err)
		}
		if _, err := d.Token(); err != io.EOF {
			return nil, fmt.Errorf("task fixture line %d: more than one JSON value", n)
		}
		if err := row.check(); err != nil {
			return nil, fmt.Errorf("task fixture line %d: %v", n, err)
		}
		rows = append(rows, row)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("task fixture: no rows")
	}
	return rows, nil
}

func (row TaskRow) check() error {
	e := row.Expect
	switch {
	case row.Suite == "":
		return fmt.Errorf("no suite")
	case len(row.Messages) == 0:
		return fmt.Errorf("no messages")
	case !taskKinds[e.Kind]:
		return fmt.Errorf("unknown kind %q", e.Kind)
	case e.Kind == "call" && e.Name == "":
		return fmt.Errorf("call without a name")
	case e.Kind == "exact" && e.Text == "":
		return fmt.Errorf("exact without text")
	case e.Kind == "reasoning" && e.Answer == nil:
		return fmt.Errorf("reasoning without an answer")
	case e.Kind == "followup" && len(e.MustContain) == 0:
		return fmt.Errorf("followup without mustContain")
	}
	for _, c := range e.Calls {
		if c.Name == "" {
			return fmt.Errorf("calls entry without a name")
		}
	}
	return nil
}

// LoadTask reads the fixture at path (its digest must be wantSHA256 when that is set), the floors min
// ("suite=0.93,suite2=0.7") and the template kwargs (a JSON object, or "").
func LoadTask(path, wantSHA256, min, kwargs string) (*TaskOptions, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	o := &TaskOptions{SHA256: hex.EncodeToString(sum[:]), Min: map[string]float64{}}
	if wantSHA256 != "" && o.SHA256 != wantSHA256 {
		return nil, fmt.Errorf("task fixture %s: SHA-256 %s, pinned %s", path, o.SHA256, wantSHA256)
	}
	if o.Rows, err = ReadTaskRows(bytes.NewReader(b)); err != nil {
		return nil, err
	}
	for _, kv := range strings.Split(min, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(kv), "=")
		f, err := strconv.ParseFloat(v, 64)
		if !ok || k == "" || err != nil {
			return nil, fmt.Errorf("task floor %q: want suite=fraction (0.93)", kv)
		}
		if _, dup := o.Min[k]; dup {
			return nil, fmt.Errorf("task floor for %q twice", k)
		}
		o.Min[k] = f
	}
	if kwargs != "" {
		if err := json.Unmarshal([]byte(kwargs), &o.TemplateKwargs); err != nil || o.TemplateKwargs == nil {
			return nil, fmt.Errorf("task template kwargs: a JSON object (%v)", err)
		}
	}
	return o, CheckTask(o)
}

// CheckTask checks that every suite of o.Rows has a floor in (0, 1] and every floor a suite.
func CheckTask(o *TaskOptions) error {
	have := map[string]bool{}
	for _, r := range o.Rows {
		have[r.Suite] = true
	}
	for s := range have {
		m, ok := o.Min[s]
		if !ok {
			return fmt.Errorf("task suite %q has no floor", s)
		}
		if !(m > 0 && m <= 1) {
			return fmt.Errorf("task suite %q: floor %v is not in (0, 1]", s, m)
		}
	}
	for s := range o.Min {
		if !have[s] {
			return fmt.Errorf("task floor for %q, which has no rows", s)
		}
	}
	return nil
}

// task: every fixture row once, temperature 0; passes when each suite's strict accuracy reaches its floor.
func (r *runner) task(ctx context.Context, rec *Record) (bool, string) {
	t := r.Task
	if err := CheckTask(t); err != nil {
		return false, err.Error()
	}
	n, ok := map[string]int{}, map[string]int{}
	for _, row := range t.Rows {
		n[row.Suite]++
		body := map[string]any{"model": r.Model, "messages": row.Messages, "temperature": 0, "max_tokens": 400}
		if row.MaxTokens > 0 {
			body["max_tokens"] = row.MaxTokens
		}
		if len(row.Tools) > 0 {
			body["tools"] = row.Tools
		}
		if t.TemplateKwargs != nil {
			body["chat_template_kwargs"] = t.TemplateKwargs
		}
		c, err := r.complete(ctx, body)
		if err != nil {
			if ctx.Err() != nil {
				return false, err.Error()
			}
			continue // a failed request is a wrong answer
		}
		if scoreTask(row.Expect, c.Message) {
			ok[row.Suite]++
		}
	}
	suites := make([]string, 0, len(n))
	for s := range n {
		suites = append(suites, s)
	}
	sort.Strings(suites)
	tr := &TaskRecord{FixtureSHA256: t.SHA256}
	pass := true
	var parts []string
	for _, s := range suites {
		acc := float64(ok[s]) / float64(n[s])
		p := acc >= t.Min[s]
		pass = pass && p
		tr.Suites = append(tr.Suites, TaskSuite{Suite: s, N: n[s], Acc: math.Round(acc*1000) / 1000, Min: t.Min[s], Pass: p})
		parts = append(parts, fmt.Sprintf("%s %d/%d = %.1f%% (min %.1f%%)", s, ok[s], n[s], acc*100, t.Min[s]*100))
	}
	rec.Task = tr
	return pass, strings.Join(parts, ", ")
}

// scoreTask scores one answer strictly (the kinds are TaskExpect's).
func scoreTask(e TaskExpect, m msg) bool {
	calls := m.ToolCalls
	txt := strings.TrimSpace(m.text())
	switch e.Kind {
	case "call":
		return len(calls) > 0 && callMatches(TaskCall{Name: e.Name, Args: e.Args, Fuzzy: e.Fuzzy}, calls[0])
	case "calls":
		left := append([]toolCall(nil), calls...)
		for _, want := range e.Calls {
			i := -1
			for j, c := range left {
				if callMatches(want, c) {
					i = j
					break
				}
			}
			if i < 0 {
				return false
			}
			left = append(left[:i], left[i+1:]...)
		}
		return len(left) == 0
	case "none":
		return len(calls) == 0
	case "chat":
		return txt != "" && len(calls) == 0 && (e.Refusal == "" || !strings.Contains(strings.ToLower(txt), strings.ToLower(e.Refusal)))
	case "followup":
		if len(calls) > 0 {
			return false
		}
		for _, s := range e.MustContain {
			if !strings.Contains(strings.ToLower(txt), strings.ToLower(s)) {
				return false
			}
		}
		return true
	case "exact":
		return len(calls) == 0 && strings.EqualFold(strings.TrimSpace(punctRe.ReplaceAllString(txt, "")), e.Text)
	case "reasoning":
		v, found := lastInt(txt)
		return len(calls) == 0 && found && e.Answer != nil && v == *e.Answer
	}
	return false
}

var punctRe = regexp.MustCompile(`[^\p{L}\p{N}_ ]`)

// callMatches: the call has want's name, and each expected argument (fuzzy ones by key words).
func callMatches(want TaskCall, c toolCall) bool {
	if c.Function.Name != want.Name {
		return false
	}
	args := map[string]any{}
	if a := strings.TrimSpace(string(c.Function.Arguments)); a != "" {
		d := json.NewDecoder(strings.NewReader(a))
		d.UseNumber()
		if err := d.Decode(&args); err != nil {
			return false
		}
	}
	for k, v := range want.Args {
		got := args[k] // absent: nil
		if contains(want.Fuzzy, k) {
			if !subset(keyWords(v), keyWords(got)) {
				return false
			}
			continue
		}
		if !sameNorm(norm(got), norm(v)) {
			return false
		}
	}
	return true
}

// sameNorm compares two norm results (nil, bool, float64 or string); a boolean equals 1 or 0, as in Python.
func sameNorm(a, b any) bool {
	if x, ok := a.(bool); ok {
		if f, ok := b.(float64); ok {
			return (x && f == 1) || (!x && f == 0)
		}
	}
	if x, ok := b.(bool); ok {
		if f, ok := a.(float64); ok {
			return (x && f == 1) || (!x && f == 0)
		}
	}
	return a == b
}

func contains(xs []string, x string) bool {
	for _, s := range xs {
		if s == x {
			return true
		}
	}
	return false
}

var (
	leadRe    = regexp.MustCompile(`^(the|my)[\s\p{Z}]+`)
	spaceRe   = regexp.MustCompile(`[\s\p{Z}]+`) // also Unicode spaces (no-break space)
	keyWordRe = regexp.MustCompile(`[a-z]+`)
	lastIntRe = regexp.MustCompile(`-?\d[\d,]*`)
)

// stopWords are left out of a fuzzy argument's key words.
var stopWords = map[string]bool{"the": true, "a": true, "an": true, "is": true, "in": true, "of": true, "my": true,
	"right": true, "now": true, "some": true, "about": true, "on": true}

// norm makes an argument comparable: numbers (also in strings) as float64, "true"/"false" as bool, other strings
// trimmed, lower case, without a leading "the"/"my" and with single spaces.
func norm(v any) any {
	switch x := v.(type) {
	case nil, bool:
		return x
	case json.Number:
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x.String()
	case float64:
		return x
	case int:
		return float64(x)
	case string:
		s := strings.ToLower(strings.TrimFunc(x, unicode.IsSpace))
		if s == "true" || s == "false" {
			return s == "true"
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && !strings.ContainsAny(s, "xX_") {
			return f
		}
		return spaceRe.ReplaceAllString(leadRe.ReplaceAllString(s, ""), " ")
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func keyWords(v any) map[string]bool {
	s := ""
	switch x := v.(type) {
	case nil:
	case string:
		s = x
	default:
		b, _ := json.Marshal(x)
		s = string(b)
	}
	out := map[string]bool{}
	for _, w := range keyWordRe.FindAllString(strings.ToLower(s), -1) {
		if !stopWords[w] {
			out[w] = true
		}
	}
	return out
}

func subset(a, b map[string]bool) bool {
	for w := range a {
		if !b[w] {
			return false
		}
	}
	return true
}

// lastInt is the last integer in s ("1,234" counts as 1234).
func lastInt(s string) (int64, bool) {
	m := lastIntRe.FindAllString(s, -1)
	if len(m) == 0 {
		return 0, false
	}
	v, err := strconv.ParseInt(strings.ReplaceAll(m[len(m)-1], ",", ""), 10, 64)
	return v, err == nil
}
