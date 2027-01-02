// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
)

// MaxAnswer bounds a non-streamed answer read from llama-server.
const MaxAnswer = 16 << 20

// Usage is the token count of one chat request.
type Usage struct {
	Prompt, Completion int64
}

// Answer is one chat request's result, shaped like the node API's: Status and Body (an OpenAI chat.completion, or
// the error object), RetryAfter for 429/503, Usage when the server reported it.
type Answer struct {
	Status     int
	Body       json.RawMessage
	RetryAfter int
	Usage      *Usage
}

func errAnswer(status int, code, msg string, retry int) Answer {
	b, _ := json.Marshal(map[string]any{"error": map[string]string{"code": code, "message": msg}})
	return Answer{Status: status, Body: b, RetryAfter: retry}
}

// ErrStopped is returned by an emit function to stop a stream (the hub went away).
var ErrStopped = errors.New("stream stopped")

// Tool definitions are bounded (the hub checks the same, docs/LLM.md "Tool calls"): every tool is part of each
// prompt, so a huge list would only fill the context and the node's memory.
const (
	MaxTools      = 128
	MaxToolsBytes = 256 << 10
)

// CheckTools validates an OpenAI tools array: absent or null is fine; otherwise at most MaxTools function tools
// with a name, MaxToolsBytes of JSON together.
func CheckTools(raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if len(raw) > MaxToolsBytes {
		return fmt.Errorf("tools: at most %d KiB of tool definitions", MaxToolsBytes>>10)
	}
	var tools []struct {
		Type     string `json:"type"`
		Function *struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &tools) != nil {
		return errors.New("tools: an array of {type: \"function\", function: {name, description, parameters}}")
	}
	if len(tools) > MaxTools {
		return fmt.Errorf("tools: at most %d tools", MaxTools)
	}
	for i, t := range tools {
		if t.Type != "function" || t.Function == nil || t.Function.Name == "" {
			return fmt.Errorf("tools[%d]: {type: \"function\", function: {name, …}} required", i)
		}
	}
	return nil
}

// HasImages reports whether an OpenAI chat request has image_url content parts.
func HasImages(body []byte) bool {
	var req struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &req) != nil {
		return false
	}
	for _, m := range req.Messages {
		var parts []struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(m.Content, &parts) == nil {
			for _, p := range parts {
				if p.Type == "image_url" {
					return true
				}
			}
		}
	}
	return false
}

// Chat runs one OpenAI chat completion request on the model. With emit nil the answer is the whole completion;
// otherwise llama-server streams and every chat.completion.chunk with choices goes to emit (usage stripped), and
// the answer body is a summary {"object":"chat.completion","usage":…}. At most Parallel requests run at once and
// queue more wait; beyond that the answer is 429 busy.
func (s *Server) Chat(ctx context.Context, body []byte, queue int, emit func(chunk json.RawMessage) error) Answer {
	s.mu.Lock()
	state, why, base := s.state, s.err, s.base
	s.mu.Unlock()
	switch state { // the reason (llama-server's output) stays in the log and status.json, never in answers
	case StateLoaded:
	case StateLoading:
		return errAnswer(503, "unavailable", "model "+s.ID+" is loading", 10)
	default:
		s.Log.Debug("chat refused: model not running", "state", state, "why", why)
		return s.notAvailable()
	}
	var req map[string]json.RawMessage
	if err := json.Unmarshal(body, &req); err != nil || len(req["messages"]) == 0 {
		return errAnswer(400, "bad_request", "body must be an OpenAI chat completion request with messages", 0)
	}
	if err := CheckTools(req["tools"]); err != nil {
		return errAnswer(400, "bad_request", err.Error(), 0)
	}
	if !s.vision() && HasImages(body) {
		return errAnswer(400, "bad_request", "model "+s.ID+" does not take images (configure its mmproj, docs/LLM.md)", 0)
	}
	if s.Package && s.otherOwner(ctx) { // never waits, so the owner waits for one answer of theirs at most
		queue = 0
	}
	if int(s.queued.Load()) >= max(queue, 0) {
		select {
		case s.sem <- struct{}{}: // a free slot after all
			defer func() { <-s.sem }()
			return s.do(ctx, base, req, emit)
		default:
			return errAnswer(429, "busy", "model "+s.ID+" queue full, retry shortly", 1)
		}
	}
	s.queued.Add(1)
	select {
	case s.sem <- struct{}{}:
		s.queued.Add(-1)
	case <-ctx.Done():
		s.queued.Add(-1)
		return errAnswer(504, "timeout", "timed out waiting for the model", 0)
	}
	defer func() { <-s.sem }()
	return s.do(ctx, base, req, emit)
}

func (s *Server) do(ctx context.Context, base string, req map[string]json.RawMessage, emit func(json.RawMessage) error) Answer {
	// decided now that the slot is taken, for the engine that runs now (it may have restarted while the request
	// waited, also without its sandbox); the dialler refuses another engine than this one
	s.mu.Lock()
	state, active, gen, why, reach := s.state, s.active, s.gen, s.ownerOnlyLocked(), s.reach
	base = s.base
	s.mu.Unlock()
	if state != StateLoaded || !active { // also one told to stop while the request waited
		return s.notAvailable()
	}
	if why != "" && s.otherOwner(ctx) { // the same answer as a model that is not running: the reason stays in the log and status
		s.Log.Info("chat refused for another owner: the model serves only its owner", "why", why)
		return s.notAvailable()
	}
	ctx = context.WithValue(ctx, engineGen{}, gen)
	timeout := time.Duration(s.RequestTimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	defer context.AfterFunc(reach, cancel)()
	thinking := thinkingKwargs(req["chat_template_kwargs"])
	for k := range req { // only documented OpenAI fields reach llama-server (no slots, grammars, n_probs, …)
		if !allowedFields[k] {
			delete(req, k)
		}
	}
	if thinking != nil {
		req["chat_template_kwargs"] = thinking
	}
	req["model"], _ = json.Marshal(s.ID)
	limit := s.maxTokens()
	if s.Package && s.otherOwner(ctx) {
		limit = boundOther(req, limit)
	}
	n := limit
	for _, k := range []string{"max_tokens", "max_completion_tokens"} {
		var v int64
		if json.Unmarshal(req[k], &v) == nil && v > 0 {
			n = min(n, v)
		}
		delete(req, k)
	}
	req["max_tokens"], _ = json.Marshal(n)
	if emit != nil {
		req["stream"] = json.RawMessage("true")
		req["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	}
	b, _ := json.Marshal(req)
	hreq, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/chat/completions", bytes.NewReader(b))
	hreq.Header.Set("Content-Type", "application/json")
	s.mu.Lock()
	key := s.apiKey
	s.mu.Unlock()
	if key != "" {
		hreq.Header.Set("Authorization", "Bearer "+key)
	}
	if emit != nil {
		hreq.Header.Set("Accept", "text/event-stream")
	}
	res, err := s.client.Do(hreq)
	if err != nil {
		if reach.Err() != nil {
			return s.notAvailable()
		}
		if ctx.Err() != nil {
			return errAnswer(504, "timeout", "request timed out", 0)
		}
		s.Log.Warn("model server unreachable", "err", err)
		return errAnswer(503, "unavailable", "model "+s.ID+" is not available right now", 5)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return s.upstreamError(res)
	}
	if emit == nil {
		out, err := io.ReadAll(io.LimitReader(res.Body, MaxAnswer+1))
		if err != nil && reach.Err() != nil {
			return s.notAvailable()
		}
		if err != nil || len(out) > MaxAnswer {
			return errAnswer(502, "internal", "model server answer unreadable or too large", 0)
		}
		var c struct {
			Usage   *openAIUsage    `json:"usage"`
			Timings json.RawMessage `json:"timings"`
		}
		if json.Unmarshal(out, &c) != nil {
			return errAnswer(502, "internal", "model server answered without JSON", 0)
		}
		s.logSpeed(c.Timings)
		return Answer{Status: 200, Body: out, Usage: c.Usage.usage()}
	}
	a := s.relay(ctx, res.Body, emit)
	if a.Status == 504 && reach.Err() != nil {
		usage := a.Usage
		a = s.notAvailable()
		a.Usage = usage
	}
	return a
}

// MaxOtherOwnerTokens is the longest answer a package's model gives another owner (docs/LLM.md, "A chat model from a
// package").
const MaxOtherOwnerTokens = 400

// boundOther bounds what another owner's request costs: the length of its answer (the new limit), one answer, no
// probabilities (llama-server lists as many tokens per token as asked for, up to its whole vocabulary), and no use of the
// prompts read before, whose timing would tell about other people's chats.
func boundOther(req map[string]json.RawMessage, limit int64) int64 {
	for _, k := range []string{"n", "logprobs", "top_logprobs"} {
		delete(req, k)
	}
	req["cache_prompt"] = json.RawMessage("false")
	return min(limit, MaxOtherOwnerTokens)
}

type openAIUsage struct {
	Prompt     int64 `json:"prompt_tokens"`
	Completion int64 `json:"completion_tokens"`
}

func (u *openAIUsage) usage() *Usage {
	if u == nil {
		return nil
	}
	return &Usage{Prompt: u.Prompt, Completion: u.Completion}
}

// logSpeed logs how fast llama-server read the prompt and wrote the answer of one request, from the timings in its
// answer (other servers send none). The rate of a very short part says nothing: the prompt's counts from 64 tokens
// read (not taken from the cache), the answer's from 16.
func (s *Server) logSpeed(raw json.RawMessage) {
	var t struct {
		Cached      int     `json:"cache_n"`
		Prompt      int     `json:"prompt_n"`
		PromptSpeed float64 `json:"prompt_per_second"`
		Answer      int     `json:"predicted_n"`
		AnswerSpeed float64 `json:"predicted_per_second"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &t) != nil {
		return
	}
	var a []any
	if t.Prompt >= 64 {
		a = append(a, "promptTokens", t.Prompt, "cachedTokens", t.Cached, "promptTokensPerSec", math.Round(t.PromptSpeed*10)/10)
	}
	if t.Answer >= 16 {
		a = append(a, "answerTokens", t.Answer, "answerTokensPerSec", math.Round(t.AnswerSpeed*10)/10)
	}
	if len(a) > 0 {
		s.Log.Info("chat answered", a...)
	}
}

// relay reads llama-server's event stream and hands each chunk with choices to emit.
func (s *Server) relay(ctx context.Context, r io.Reader, emit func(json.RawMessage) error) Answer {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	var usage *Usage
	var id string
	done := false
	var timings json.RawMessage // on the last chunk
	chunks := int64(0)          // llama-server streams about one token per chunk
	for sc.Scan() {
		line := sc.Text()
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			done = true
			break
		}
		var c map[string]json.RawMessage
		if json.Unmarshal([]byte(data), &c) != nil {
			continue
		}
		if _, ok := c["error"]; ok { // its text can quote the chat: never logged
			s.Log.Warn("model server error mid-stream")
			a := errAnswer(500, "internal", "inference failed", 0)
			a.Usage = partial(usage, chunks)
			return a
		}
		if u, ok := c["usage"]; ok {
			var ou *openAIUsage
			if json.Unmarshal(u, &ou) == nil && ou != nil {
				usage = ou.usage()
			}
			delete(c, "usage")
		}
		if t, ok := c["timings"]; ok {
			timings = t
		}
		if id == "" {
			_ = json.Unmarshal(c["id"], &id)
		}
		var choices []json.RawMessage
		if json.Unmarshal(c["choices"], &choices) != nil || len(choices) == 0 {
			continue
		}
		out, _ := json.Marshal(c)
		if err := emit(out); err != nil {
			a := errAnswer(499, "canceled", "the hub stopped the stream", 0)
			a.Usage = partial(usage, chunks)
			return a
		}
		chunks++
	}
	if !done {
		a := errAnswer(504, "timeout", "request timed out", 0)
		if ctx.Err() == nil {
			s.Log.Warn("model server ended the stream early", "err", sc.Err())
			a = errAnswer(502, "internal", "inference failed", 0)
		}
		a.Usage = partial(usage, chunks)
		return a
	}
	s.logSpeed(timings)
	sum := map[string]any{"object": "chat.completion", "id": id, "model": s.ID, "created": time.Now().Unix()}
	if usage != nil {
		sum["usage"] = map[string]int64{"prompt_tokens": usage.Prompt, "completion_tokens": usage.Completion, "total_tokens": usage.Prompt + usage.Completion}
	}
	b, _ := json.Marshal(sum)
	return Answer{Status: 200, Body: b, Usage: usage}
}

// partial is the usage of a stream that ended early: what the server reported, else one token per chunk sent
// (the prompt is unknown then; the hub adds its own estimate).
func partial(u *Usage, chunks int64) *Usage {
	if u != nil {
		return u
	}
	return &Usage{Completion: chunks}
}

// allowedFields are the OpenAI chat request fields passed to llama-server.
var allowedFields = map[string]bool{
	"model": true, "messages": true, "max_tokens": true, "max_completion_tokens": true, "temperature": true, "top_p": true,
	"stop": true, "seed": true, "presence_penalty": true, "frequency_penalty": true, "logit_bias": true, "logprobs": true,
	"top_logprobs": true, "response_format": true, "tools": true, "tool_choice": true, "parallel_tool_calls": true,
	"user": true, "n": true,
}

// thinkingKwargs keeps one chat template variable of a request, enable_thinking (a boolean): a client may switch a
// model's thinking on or off per request, as on the Android engine. Every other template variable is dropped, so a
// request cannot change the rest of the prompt the template builds. Nil when there is nothing to pass.
func thinkingKwargs(raw json.RawMessage) json.RawMessage {
	var kw map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &kw) != nil {
		return nil
	}
	switch strings.TrimSpace(string(kw["enable_thinking"])) { // a JSON boolean only (null, strings, numbers: dropped)
	case "true":
		return json.RawMessage(`{"enable_thinking":true}`)
	case "false":
		return json.RawMessage(`{"enable_thinking":false}`)
	}
	return nil
}

// upstreamError maps llama-server's error answer to the node API's: a request error keeps llama-server's message
// (e.g. the context is too small), anything else is answered generically. The log gets the status only: the message can
// quote the chat.
func (s *Server) upstreamError(res *http.Response) Answer {
	b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	msg := strings.TrimSpace(string(b))
	if json.Unmarshal(b, &e) == nil && e.Error.Message != "" {
		msg = e.Error.Message
	}
	if len(msg) > 500 {
		msg = msg[:500]
	}
	switch res.StatusCode {
	case 400, 413:
		return errAnswer(res.StatusCode, map[int]string{400: "bad_request", 413: "payload_too_large"}[res.StatusCode], msg, 0)
	case 429:
		return errAnswer(429, "busy", msg, 1)
	case 503:
		return errAnswer(503, "unavailable", "model "+s.ID+" is busy or loading", 5)
	default:
		s.Log.Warn("model server error", "status", res.StatusCode)
		return errAnswer(500, "internal", "inference failed", 0)
	}
}

// notAvailable is the one answer for a model that may not serve this request now (not running, or owner-only).
func (s *Server) notAvailable() Answer {
	return errAnswer(503, "unavailable", "model "+s.ID+" is not available right now", 30)
}
