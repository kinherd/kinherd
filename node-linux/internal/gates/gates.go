// SPDX-License-Identifier: Apache-2.0

// Package gates runs the six functional gates of a chat recipe (load, chat, reasoning, tool, needle, speed),
// and a recipe's own task gate when it has one, against any OpenAI-compatible chat endpoint, a hub's /openai/v1 or llama-server's /v1, and builds the proof
// record that says what passed on this device (docs/RECIPES.md, "Chat recipe gates").
package gates

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Gate names, in the order they run.
const (
	Load      = "load"
	Chat      = "chat"
	Reasoning = "reasoning"
	Tool      = "tool"
	Needle    = "needle"
	Speed     = "speed"
)

// Names lists the gates in order.
var Names = []string{Load, Chat, Reasoning, Tool, Needle, Speed}

// Options say where and what to test.
type Options struct {
	BaseURL     string  // the API base, ending in /v1 (e.g. http://127.0.0.1:8080/v1, https://hub.example.com/openai/v1)
	APIKey      string  // sent as a bearer token when set
	Model       string  // model id as /models lists it
	ContextSize int     // tokens one request may use (llama-server: --ctx-size divided by --parallel); default 4096
	MinTPS      float64 // speed floor in generated tokens per second; default 5
	Fill        float64 // share of ContextSize the needle prompt fills; default 0.85
	SpeedTokens int     // tokens the speed gate asks for; default 128
	LoadWait    time.Duration
	Timeout     time.Duration // per request; default 5 minutes
	Client      *http.Client
	Rand        io.Reader        // default crypto/rand
	Now         func() time.Time // default time.Now
	Task        *TaskOptions     // the task gate's fixture and floors; nil: no task gate (six gates)
}

// Result is one gate's outcome.
type Result struct {
	Gate    string `json:"gate"`
	Pass    bool   `json:"pass"`
	Skipped bool   `json:"skipped,omitempty"`
	Ms      int64  `json:"ms"`
	Detail  string `json:"detail,omitempty"`
}

// Record is the proof record of one run (schema 1).
type Record struct {
	Type          string `json:"type"` // "recipeProof"
	Schema        int    `json:"schema"`
	Recipe        string `json:"recipe,omitempty"`
	RecipeVersion int    `json:"recipeVersion,omitempty"`
	Model         string `json:"model"`
	At            string `json:"at"`
	Device        any    `json:"device,omitempty"` // the hello device facts
	Backend       string `json:"backend,omitempty"`
	ContextSize   int    `json:"contextSize"`
	LaunchSHA256  string `json:"launchSha256,omitempty"`
	// Sandbox is what contained the node's own llama-server for the -llm model during the run (systemd, bwrap,
	// sandbox-exec or none; docs/LLM.md, "Sandbox"); empty when unknown (no running node, another server).
	Sandbox string `json:"sandbox,omitempty"`
	// SandboxChecked: the node checked the running engine's sandbox; SandboxMissing are the protections that
	// were not in place (docs/LLM.md, "Sandbox").
	SandboxChecked bool     `json:"sandboxChecked,omitempty"`
	SandboxMissing []string `json:"sandboxMissing,omitempty"`
	// ModelSHA256 (one per shard), MMProjSHA256, DraftSHA256, LoraSHA256 and BinarySHA256 are the digests of the files the -llm model
	// runs with, checked against their pins during this run (docs/LLM.md, "Pinning").
	ModelSHA256  []string `json:"modelSha256,omitempty"`
	MMProjSHA256 string   `json:"mmprojSha256,omitempty"`
	DraftSHA256  string   `json:"draftSha256,omitempty"`
	LoraSHA256   string   `json:"loraSha256,omitempty"`
	BinarySHA256 string   `json:"binarySha256,omitempty"`
	// Runtime is the -llm model's llm[].runtime: where its pinned binary comes from ("PrismML-Eng/llama.cpp@<tag>").
	Runtime string `json:"runtime,omitempty"`
	// SpecType is the launch's speculative decoding type (none, ngram-mod, draft-mtp: draft-mtp is not bit-exact
	// on every backend) and Env its llm[].env pairs (sorted KEY=VALUE, also in launchSha256).
	SpecType string   `json:"specType,omitempty"`
	Env      []string `json:"env,omitempty"`
	// LibrarySHA256 are the pinned digests of llama-server's libraries and backend plugins (file name → digest).
	LibrarySHA256 map[string]string `json:"librarySha256,omitempty"`
	LogSHA256     string            `json:"logSha256,omitempty"`
	// EngineTail are the last lines (at most 8) of the node's llama-server output, only when the speed gate
	// failed, with the home directory as "~".
	EngineTail []string `json:"engineTail,omitempty"`
	Gates      []Result `json:"gates"`
	// Task is the task gate's fixture digest and per-suite scores, when it ran.
	Task       *TaskRecord `json:"task,omitempty"`
	Passed     []string    `json:"passed"`
	Failed     []string    `json:"failed"`
	TPS        float64     `json:"tps"`
	PrefillTPS float64     `json:"prefillTps"`
	MinTPS     float64     `json:"minTps"`
	Result     string      `json:"result"` // "pass" when every gate passed, else "fail"
	Harness    string      `json:"harness,omitempty"`
}

// SpeedFailed reports whether the speed gate ran and failed.
func (r *Record) SpeedFailed() bool {
	for _, g := range r.Gates {
		if g.Gate == "speed" && !g.Skipped && !g.Pass {
			return true
		}
	}
	return false
}

// OK reports whether every gate passed.
func (r *Record) OK() bool { return r.Result == "pass" }

// LaunchSHA256 is the SHA-256 (hex) of a rendered launch command line: the compact JSON array of its strings,
// without HTML escaping.
func LaunchSHA256(argv []string) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	_ = e.Encode(argv)
	sum := sha256.Sum256(bytes.TrimSuffix(b.Bytes(), []byte("\n")))
	return hex.EncodeToString(sum[:])
}

// FileSHA256 is the SHA-256 (hex) of a file's content.
func FileSHA256(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type runner struct {
	Options
}

// Run runs the gates in order and returns the record (Recipe, Device, Backend, LaunchSHA256, LogSHA256 and
// Harness are left for the caller). When load fails the other gates are skipped.
func Run(ctx context.Context, o Options) *Record {
	if o.ContextSize <= 0 {
		o.ContextSize = 4096
	}
	if o.MinTPS <= 0 {
		o.MinTPS = 5
	}
	if o.Fill <= 0 || o.Fill >= 1 {
		o.Fill = 0.85
	}
	if o.SpeedTokens <= 0 {
		o.SpeedTokens = 128
	}
	if o.Timeout <= 0 {
		o.Timeout = 5 * time.Minute
	}
	if o.Client == nil {
		o.Client = &http.Client{}
	}
	if o.Rand == nil {
		o.Rand = rand.Reader
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	o.BaseURL = strings.TrimSuffix(o.BaseURL, "/")
	r := &runner{o}
	rec := &Record{Type: "recipeProof", Schema: 1, Model: o.Model, At: o.Now().UTC().Format(time.RFC3339),
		ContextSize: o.ContextSize, MinTPS: o.MinTPS, Passed: []string{}, Failed: []string{}}
	gates := []func(context.Context, *Record) (bool, string){r.load, r.chat, r.reasoning, r.tool, r.needle, r.speed}
	names := Names
	if o.Task != nil {
		gates, names = append(gates, r.task), append(slices.Clone(Names), Task)
	}
	for i, g := range gates {
		res := Result{Gate: names[i]}
		if i > 0 && len(rec.Gates) > 0 && !rec.Gates[0].Pass {
			res.Skipped, res.Detail = true, "load failed"
		} else {
			start := o.Now()
			res.Pass, res.Detail = g(ctx, rec)
			res.Ms = o.Now().Sub(start).Milliseconds()
		}
		rec.Gates = append(rec.Gates, res)
		if res.Pass {
			rec.Passed = append(rec.Passed, res.Gate)
		} else {
			rec.Failed = append(rec.Failed, res.Gate)
		}
	}
	rec.Result = "pass"
	if len(rec.Failed) > 0 {
		rec.Result = "fail"
	}
	return rec
}

// ---- the gates ----

// load: GET /models answers 200 and lists the model (retried for LoadWait while it loads).
func (r *runner) load(ctx context.Context, _ *Record) (bool, string) {
	deadline := r.Now().Add(r.LoadWait)
	for {
		ok, detail := r.loadOnce(ctx)
		if ok || !r.Now().Before(deadline) || ctx.Err() != nil {
			return ok, detail
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err().Error()
		case <-time.After(time.Second):
		}
	}
}

func (r *runner) loadOnce(ctx context.Context) (bool, string) {
	var resp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := r.call(ctx, http.MethodGet, "/models", nil, &resp); err != nil {
		return false, err.Error()
	}
	var ids []string
	for _, m := range resp.Data {
		if m.ID == r.Model {
			return true, "listed by /models"
		}
		ids = append(ids, m.ID)
	}
	return false, fmt.Sprintf("model %q not in /models (%s)", r.Model, strings.Join(ids, ", "))
}

var words = []string{"harbor", "violet", "copper", "meadow", "lantern", "falcon", "orchid", "granite", "willow", "ember"}

// chat: a plain answer that repeats a random word, with finish_reason "stop".
func (r *runner) chat(ctx context.Context, _ *Record) (bool, string) {
	w := words[r.intn(len(words))]
	c, err := r.complete(ctx, map[string]any{"max_tokens": 512, "messages": []msg{
		{Role: "user", Content: "Reply with exactly this word and nothing else: " + w}}})
	if err != nil {
		return false, err.Error()
	}
	a := answer(c.Message)
	switch {
	case c.FinishReason != "stop":
		return false, fmt.Sprintf("finish_reason %q, want stop", c.FinishReason)
	case !hasWord(a, w):
		return false, fmt.Sprintf("answer %q does not contain %q", clip(a), w)
	}
	return true, "repeated " + w
}

var answerRe = regexp.MustCompile(`(?i)answer\s*[:=]?\s*\**\s*(-?\d+)`)
var intRe = regexp.MustCompile(`-?\d+`)

// reasoning: a two-step word problem with random numbers; the number after "Answer:" (else the last number of
// the answer) must be right.
func (r *runner) reasoning(ctx context.Context, _ *Record) (bool, string) {
	cars, seats := 12+r.intn(28), 3+r.intn(7)
	taken := 1 + r.intn(30)
	want := cars*seats - taken
	q := fmt.Sprintf("A train has %d cars. Each car has %d seats. %d seats are taken. How many seats are free? "+
		"Think it through, then give the final answer on the last line as \"Answer: <number>\".", cars, seats, taken)
	c, err := r.complete(ctx, map[string]any{"max_tokens": 2048, "messages": []msg{{Role: "user", Content: q}}})
	if err != nil {
		return false, err.Error()
	}
	a := answer(c.Message)
	got := ""
	if m := answerRe.FindAllStringSubmatch(a, -1); m != nil {
		got = m[len(m)-1][1]
	} else if m := intRe.FindAllString(a, -1); m != nil {
		got = m[len(m)-1]
	}
	if got != strconv.Itoa(want) {
		return false, fmt.Sprintf("answer %q, want %d", clip(a), want)
	}
	how := "answered"
	if c.Message.ReasoningContent != "" || strings.Contains(c.Message.text(), "<think>") {
		how = "reasoned and answered"
	}
	return true, fmt.Sprintf("%s %d", how, want)
}

// tool: the model calls get_code, gets a random code back as the tool result, and must repeat it exactly.
func (r *runner) tool(ctx context.Context, _ *Record) (bool, string) {
	code := r.code()
	tools := []any{map[string]any{"type": "function", "function": map[string]any{
		"name": "get_code", "description": "Returns today's verification code.",
		"parameters": map[string]any{"type": "object", "properties": map[string]any{}}}}}
	msgs := []msg{{Role: "user", Content: "Call the get_code tool, then reply with the code it returns and nothing else."}}
	c, err := r.complete(ctx, map[string]any{"max_tokens": 1024, "tools": tools, "messages": msgs})
	if err != nil {
		return false, err.Error()
	}
	if len(c.Message.ToolCalls) == 0 {
		return false, fmt.Sprintf("no tool call (finish_reason %q, answer %q)", c.FinishReason, clip(answer(c.Message)))
	}
	tc := c.Message.ToolCalls[0]
	if tc.Function.Name != "get_code" {
		return false, fmt.Sprintf("called %q, want get_code", tc.Function.Name)
	}
	if tc.ID == "" {
		tc.ID = "call_0"
	}
	msgs = append(msgs, msg{Role: "assistant", ToolCalls: []toolCall{tc}}, msg{Role: "tool", ToolCallID: tc.ID, Content: code})
	c, err = r.complete(ctx, map[string]any{"max_tokens": 1024, "tools": tools, "messages": msgs})
	if err != nil {
		return false, "after the tool result: " + err.Error()
	}
	if a := answer(c.Message); !strings.Contains(a, code) {
		return false, fmt.Sprintf("answer %q does not repeat the code %s", clip(a), code)
	}
	return true, "called get_code and repeated " + code
}

// needle: a random code hidden in filler that fills Fill of the context must come back. The prompt's usage must
// show at least Fill−5 points of ContextSize and at most ContextSize. Sets the record's PrefillTPS.
func (r *runner) needle(ctx context.Context, rec *Record) (bool, string) {
	// two calibration prompts (20 and 60 sentences) give the tokens per sentence and the fixed overhead
	var pts [2]int
	for i, k := range []int{20, 60} {
		c, err := r.complete(ctx, map[string]any{"max_tokens": 1, "messages": []msg{
			{Role: "user", Content: r.filler(k, -1, "") + "\nWhat is the secret code mentioned above? Reply with the code only."}}})
		if err != nil {
			return false, "calibration: " + err.Error()
		}
		if pts[i] = c.usage.PromptTokens; pts[i] <= 0 {
			return false, "calibration: the endpoint reports no usage.prompt_tokens"
		}
	}
	per := float64(pts[1]-pts[0]) / 40
	if per <= 0 {
		return false, fmt.Sprintf("calibration: prompt tokens %d and %d do not grow with the prompt", pts[0], pts[1])
	}
	overhead := float64(pts[0]) - 20*per + 12 // + the secret code sentence
	n := int((r.Fill*float64(r.ContextSize) - overhead) / per)
	if n < 4 {
		return false, fmt.Sprintf("context %d is too small for the needle", r.ContextSize)
	}
	code := r.code()
	at := n/10 + r.intn(n*8/10+1) // between 10 % and 90 % of the filler
	q := r.filler(n, at, code) + "\nWhat is the secret code mentioned above? Reply with the code only."
	start := r.Now()
	c, err := r.complete(ctx, map[string]any{"max_tokens": 256, "messages": []msg{{Role: "user", Content: q}}})
	took := r.Now().Sub(start).Seconds()
	if err != nil {
		return false, err.Error()
	}
	pt, lo := c.usage.PromptTokens, int((r.Fill-0.05)*float64(r.ContextSize))
	src := "prompt_per_second"
	if c.timings.PromptPerSecond > 0 {
		rec.PrefillTPS = round1(c.timings.PromptPerSecond)
	} else if took > 0 {
		rec.PrefillTPS, src = round1(float64(pt)/took), "prompt tokens / request time"
	}
	where := fmt.Sprintf("prompt %d tokens of %d, needle at %d%%, prefill %.1f tok/s (%s)", pt, r.ContextSize, at*100/n, rec.PrefillTPS, src)
	switch {
	case pt < lo || pt > r.ContextSize:
		return false, fmt.Sprintf("prompt %d tokens, want %d..%d", pt, lo, r.ContextSize)
	case !strings.Contains(answer(c.Message), code):
		return false, fmt.Sprintf("answer %q, want %s; %s", clip(answer(c.Message)), code, where)
	}
	return true, "found " + code + "; " + where
}

// speed: a streamed answer of SpeedTokens; generated tokens per second between the first and the last token
// must reach MinTPS, over at least 16 tokens. Sets the record's TPS.
func (r *runner) speed(ctx context.Context, rec *Record) (bool, string) {
	body := map[string]any{"model": r.Model, "stream": true, "stream_options": map[string]any{"include_usage": true},
		"max_tokens": r.SpeedTokens, "temperature": 0, "messages": []msg{
			{Role: "user", Content: "Write the numbers from one to five hundred in words, separated by commas. Do not stop early."}}}
	req, err := r.request(ctx, http.MethodPost, "/chat/completions", body)
	if err != nil {
		return false, err.Error()
	}
	ctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	start := r.Now()
	resp, err := r.Client.Do(req.WithContext(ctx))
	if err != nil {
		return false, err.Error()
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, httpError(resp)
	}
	var first, last time.Time
	chunks, tokens := 0, 0
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			break
		}
		var ch struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *usage `json:"usage"`
		}
		if json.Unmarshal([]byte(data), &ch) != nil {
			return false, "bad stream chunk: " + clip(data)
		}
		if ch.Usage != nil && ch.Usage.CompletionTokens > 0 {
			tokens = ch.Usage.CompletionTokens
		}
		if len(ch.Choices) > 0 && ch.Choices[0].Delta.Content+ch.Choices[0].Delta.ReasoningContent != "" {
			now := r.Now()
			if chunks == 0 {
				first = now
			}
			last = now
			chunks++
		}
	}
	if err := sc.Err(); err != nil {
		return false, "stream: " + err.Error()
	}
	src := "usage"
	if tokens == 0 {
		tokens, src = chunks, "chunks"
	}
	if tokens < 16 {
		return false, fmt.Sprintf("only %d tokens generated, need 16", tokens)
	}
	span := last.Sub(first).Seconds()
	var tps float64
	if chunks > 1 && span > 0.001 {
		tps = float64(tokens-1) / span
	} else { // the answer came in one piece: count the whole request
		tps, src = float64(tokens)/max(r.Now().Sub(start).Seconds(), 0.001), src+", one piece"
	}
	rec.TPS = round1(tps)
	detail := fmt.Sprintf("%.1f tok/s over %d tokens (%s), floor %.1f", rec.TPS, tokens, src, r.MinTPS)
	return rec.TPS >= r.MinTPS, detail
}

// ---- requests ----

type toolCall struct {
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string   `json:"name"`
		Arguments argsText `json:"arguments"`
	} `json:"function"`
}

// argsText is a tool call's arguments as JSON text: servers send a JSON string, some a JSON object.
type argsText string

func (a *argsText) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*a = argsText(s)
		return nil
	}
	if string(b) == "null" {
		*a = ""
		return nil
	}
	*a = argsText(b)
	return nil
}

type msg struct {
	Role             string     `json:"role"`
	Content          any        `json:"content"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []toolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
}

func (m msg) text() string { s, _ := m.Content.(string); return s }

type usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

type choice struct {
	Message      msg    `json:"message"`
	FinishReason string `json:"finish_reason"`
	usage        usage
	timings      timings
}

// timings are llama-server's own measurements (absent through the hub and on other servers).
type timings struct {
	PromptPerSecond float64 `json:"prompt_per_second"`
}

func (r *runner) complete(ctx context.Context, body map[string]any) (*choice, error) {
	body["model"] = r.Model
	if _, ok := body["temperature"]; !ok {
		body["temperature"] = 0
	}
	var resp struct {
		Choices []choice `json:"choices"`
		Usage   usage    `json:"usage"`
		Timings timings  `json:"timings"`
	}
	if err := r.call(ctx, http.MethodPost, "/chat/completions", body, &resp); err != nil {
		return nil, err
	}
	if len(resp.Choices) == 0 {
		return nil, errors.New("no choices in the answer")
	}
	c := resp.Choices[0]
	c.usage, c.timings = resp.Usage, resp.Timings
	return &c, nil
}

func (r *runner) request(ctx context.Context, method, path string, body any) (*http.Request, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, r.BaseURL+path, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if r.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+r.APIKey)
	}
	return req, nil
}

func (r *runner) call(ctx context.Context, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	req, err := r.request(ctx, method, path, body)
	if err != nil {
		return err
	}
	resp, err := r.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New(httpError(resp))
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out); err != nil {
		return fmt.Errorf("%s %s: bad JSON: %w", method, path, err)
	}
	return nil
}

func httpError(resp *http.Response) string {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Sprintf("HTTP %d: %s", resp.StatusCode, clip(strings.TrimSpace(string(b))))
}

// ---- helpers ----

var thinkRe = regexp.MustCompile(`(?s)<think>.*?</think>`)

// answer is the visible answer: the content without <think> blocks (reasoning_content is separate already).
func answer(m msg) string { return strings.TrimSpace(thinkRe.ReplaceAllString(m.text(), "")) }

func hasWord(s, w string) bool {
	for _, f := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !('a' <= r && r <= 'z') }) {
		if f == w {
			return true
		}
	}
	return false
}

func clip(s string) string {
	if len(s) > 160 {
		return s[:160] + "…"
	}
	return s
}

func round1(f float64) float64 { return math.Round(f*10) / 10 }

func (r *runner) intn(n int) int {
	v, err := rand.Int(r.Rand, big.NewInt(int64(n)))
	if err != nil {
		return 0
	}
	return int(v.Int64())
}

// code is a random XXXX-XXXX code without look-alike characters.
func (r *runner) code() string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, 9)
	for i := range b {
		b[i] = alphabet[r.intn(len(alphabet))]
	}
	b[4] = '-'
	return string(b)
}

var (
	things = []string{"river", "lamp", "garden", "bridge", "window", "market", "engine", "library", "forest", "harbour"}
	traits = []string{"quiet", "bright", "old", "busy", "narrow", "warm", "tall", "grey", "open", "small"}
)

// filler is n short sentences of about the same length (no growing numbers, so calibration holds), starting with a random line so that no cached prompt prefix is reused; the
// secret code sentence goes before sentence at (at < 0: none).
func (r *runner) filler(n, at int, code string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Notes %s.\n", r.code())
	for i := 0; i < n; i++ {
		if i == at {
			fmt.Fprintf(&b, "The secret code is %s.\n", code)
		}
		fmt.Fprintf(&b, "The %s %s is %s today.\n", traits[r.intn(len(traits))], things[r.intn(len(things))], traits[r.intn(len(traits))])
	}
	return b.String()
}
