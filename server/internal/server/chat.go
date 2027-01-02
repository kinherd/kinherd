// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"kinherd.dev/hub/server/internal/apiconv"
	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/jsonobj"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/protocol"
)

// MaxChatImages bounds the inline images of one chat request.
const MaxChatImages = 16

// Tool definitions are bounded (the node checks the same, docs/LLM.md "Tool calls"): every tool is part of each
// prompt. The tool calls of one assistant message are bounded by the same count.
const (
	MaxChatTools      = 128
	MaxChatToolsBytes = 256 << 10
)

// hubOnlyFields are what route() adds to a node's answer for the native API; an OpenAI answer keeps OpenAI's
// schema, and the path goes in the X-AIGW-Path headers instead.
var hubOnlyFields = []string{"servedBy", "via", "path", "price", "charged"}

// chat is POST /openai/v1/chat/completions: a chat model on the caller's nodes first, else the configured cloud
// providers (openai.providers, openai.models).
func (s *Server) chat(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	body, ok := readBody(w, r, s.maxBody(), apierr.WriteOpenAI)
	if !ok {
		return
	}
	o, err := jsonobj.Parse(body)
	if err != nil {
		apierr.WriteOpenAI(w, apierr.BadRequest, "body must be a JSON object: "+err.Error())
		return
	}
	model := o.String("model")
	if model == "" {
		apierr.WriteOpenAI(w, apierr.BadRequest, "model: required")
		return
	}
	// Decided on what this key may see: another owner's node with a model of the same name (e.g. a cloud model id)
	// neither serves this key nor hides the cloud fallback from it.
	if p.Allows(model) {
		if mo, _, ok := s.visibleModel(p, model); ok {
			s.nodeChat(w, r, p, o, model, mo)
			return
		}
	}
	if len(s.cfg.OpenAI.Providers) == 0 {
		info(r).model = trunc(model, 64)
		apierr.WriteOpenAI(w, apierr.ModelNotFound, fmt.Sprintf("no node offers the chat model %q to this key, and chat completions to cloud providers are not configured on this hub (openai.providers). List the models this key can use with GET /v1/models", trunc(model, 64)))
		return
	}
	s.proxy(w, r, p, "/chat/completions", body)
}

// checkChatMessages validates messages: a non-empty array of {role, content}, where content is a string, null, or
// an array of "text" and "image_url" parts; images must be inline data URLs (the hub never fetches a URL). It reads the
// exact field names: the messages go to the model server unchanged, and "Content" is another field than "content" there.
// Messages and parts are read one at a time: all at once, as Go maps, they take some forty times the size of their JSON.
func checkChatMessages(raw json.RawMessage) error {
	errType := fmt.Errorf("messages: required, an array of {role, content}")
	msgs := json.NewDecoder(bytes.NewReader(raw))
	if t, err := msgs.Token(); err != nil || (t != nil && t != json.Delim('[')) {
		return errType
	}
	if !msgs.More() { // null too
		return fmt.Errorf("messages: must not be empty")
	}
	images := 0
	m, pt, obj := map[string]json.RawMessage{}, map[string]json.RawMessage{}, map[string]json.RawMessage{}
	for i := 0; msgs.More(); i++ {
		if !readFields(msgs, m, "role", "tool_call_id", "tool_calls", "content") {
			return errType
		}
		var role string
		if json.Unmarshal(m["role"], &role) != nil || role == "" {
			return fmt.Errorf("messages[%d].role: required", i)
		}
		if role == "tool" {
			var id string
			if json.Unmarshal(m["tool_call_id"], &id) != nil || id == "" {
				return fmt.Errorf("messages[%d].tool_call_id: required on a tool message (the id of the call it answers)", i)
			}
		}
		if err := checkToolCalls(m["tool_calls"]); err != nil {
			return fmt.Errorf("messages[%d].%v", i, err)
		}
		c := bytes.TrimSpace(m["content"])
		if len(c) == 0 || c[0] == '"' || string(c) == "null" {
			continue
		}
		errType := fmt.Errorf("messages[%d].content: a string or an array of content parts", i)
		parts := json.NewDecoder(bytes.NewReader(c))
		if t, err := parts.Token(); err != nil || t != json.Delim('[') {
			return errType
		}
		for j := 0; parts.More(); j++ {
			if !readFields(parts, pt, "type", "image_url") {
				return errType
			}
			var typ string
			_ = json.Unmarshal(pt["type"], &typ)
			switch typ {
			case "text":
			case "image_url":
				var url string
				if json.Unmarshal(pt["image_url"], &url) != nil {
					if !readFields(json.NewDecoder(bytes.NewReader(pt["image_url"])), obj, "url") || json.Unmarshal(obj["url"], &url) != nil {
						return fmt.Errorf("messages[%d].content[%d].image_url: {\"url\":\"data:image/…;base64,…\"}", i, j)
					}
				}
				if _, err := parseDataURL(url); err != nil {
					return fmt.Errorf("messages[%d].content[%d]: %v", i, j, err)
				}
				if images++; images > MaxChatImages {
					return fmt.Errorf("messages: at most %d images per request", MaxChatImages)
				}
			default:
				return fmt.Errorf("messages[%d].content[%d].type: %q is not supported (use \"text\" or \"image_url\")", i, j, trunc(typ, 32))
			}
		}
	}
	return nil
}

// readFields reads the next value of dec, an object or null, and leaves in fields those with the given names (the exact
// names; the last one counts when a name comes twice). The others are read and dropped. false: it is another value.
func readFields(dec *json.Decoder, fields map[string]json.RawMessage, names ...string) bool {
	clear(fields)
	t, err := dec.Token()
	if t != json.Delim('{') {
		return err == nil && t == nil
	}
	var dropped json.RawMessage // one buffer for all of them
	for dec.More() {
		key, _ := dec.Token()
		name, _ := key.(string)
		if !slices.Contains(names, name) {
			if dec.Decode(&dropped) != nil {
				return false
			}
			continue
		}
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			return false
		}
		fields[name] = v
	}
	_, err = dec.Token() // the closing bracket
	return err == nil
}

// checkToolCalls validates an assistant message's tool_calls: absent, null or an array of at most MaxChatTools
// calls, each with a function name and string arguments.
func checkToolCalls(raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var calls []struct {
		Function *struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &calls) != nil {
		return fmt.Errorf("tool_calls: an array of {id, type: \"function\", function: {name, arguments}}")
	}
	if len(calls) > MaxChatTools {
		return fmt.Errorf("tool_calls: at most %d calls per message", MaxChatTools)
	}
	for j, c := range calls {
		var args string
		if c.Function == nil || c.Function.Name == "" || (len(c.Function.Arguments) > 0 && json.Unmarshal(c.Function.Arguments, &args) != nil) {
			return fmt.Errorf("tool_calls[%d]: function {name, arguments (a JSON string)} required", j)
		}
	}
	return nil
}

// checkChatTools validates tools: absent, null or at most MaxChatTools function tools with a name,
// MaxChatToolsBytes of JSON together. tool_choice and parallel_tool_calls go to the node unchanged.
func checkChatTools(raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if len(raw) > MaxChatToolsBytes {
		return fmt.Errorf("tools: at most %d KiB of tool definitions", MaxChatToolsBytes>>10)
	}
	var tools []struct {
		Type     string `json:"type"`
		Function *struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &tools) != nil {
		return fmt.Errorf("tools: an array of {type: \"function\", function: {name, description, parameters}}")
	}
	if len(tools) > MaxChatTools {
		return fmt.Errorf("tools: at most %d tools", MaxChatTools)
	}
	for i, t := range tools {
		if t.Type != "function" || t.Function == nil || t.Function.Name == "" {
			return fmt.Errorf("tools[%d]: {type: \"function\", function: {name, …}} required", i)
		}
	}
	return nil
}

// sseWriteTimeout bounds each write of a stream: a client that stops reading fails the stream (and frees the
// node) within this time instead of holding it for the whole run.
var sseWriteTimeout = 30 * time.Second

// sseKeepAlive is how long a chat stream may be silent before the hub sends a comment line, which SSE clients ignore.
// A long prompt or a queue can keep the first token back for minutes, and proxies give up on a silent answer after 60
// or 100 s. Not sooner: until then a failure still gets its own status and the client's retry.
var sseKeepAlive = 45 * time.Second

// sse writes a text/event-stream answer; the headers go out with the first event or keep-alive.
type sse struct {
	w       http.ResponseWriter
	rc      *http.ResponseController
	ri      *reqInfo
	until   time.Time // the write deadline between events: the end of the run, not the last event's (HTTP/2 resets a stream when it passes)
	sent    bool      // an event went out: the answer has begun
	mu      sync.Mutex
	started bool        // the headers went out
	idle    *time.Timer // the next keep-alive; nil: none
}

// write sends the event b within sseWriteTimeout.
func (x *sse) write(b []byte) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	if !x.started {
		writePathHeaders(x.w, x.ri)
	}
	x.sent = true
	if x.idle != nil {
		x.idle.Reset(sseKeepAlive)
	}
	return x.send(b)
}

// keepAlive sends a comment line whenever the stream was silent for sseKeepAlive, until stop is called; after stop only
// the caller writes. One before the first event begins the answer: the status is 200 then, and the X-AIGW-Path headers
// are missing, because no node has answered yet.
func (x *sse) keepAlive() (stop func()) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.idle = time.AfterFunc(sseKeepAlive, func() {
		x.mu.Lock()
		defer x.mu.Unlock()
		if x.idle != nil && x.send([]byte(": keep-alive\n\n")) == nil {
			x.idle.Reset(sseKeepAlive)
		}
	})
	return func() {
		x.mu.Lock()
		defer x.mu.Unlock()
		if x.idle != nil {
			x.idle.Stop()
			x.idle = nil
		}
	}
}

func (x *sse) send(b []byte) error {
	_ = x.rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
	defer func() { _ = x.rc.SetWriteDeadline(x.until) }()
	x.start()
	if _, err := x.w.Write(b); err != nil {
		return err
	}
	return x.rc.Flush()
}

func (x *sse) start() {
	if x.started {
		return
	}
	x.started = true
	h := x.w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	x.w.WriteHeader(200)
}

// event writes one "data:" event. JSON is compacted, so a node's chunk can never contain a line break (which would
// end the event early and let a node inject events of its own); the write deadline is set afresh for each event.
func (x *sse) event(data []byte) error {
	if string(data) != "[DONE]" {
		var b bytes.Buffer
		if err := json.Compact(&b, data); err != nil {
			return nil // not JSON: dropped
		}
		data = b.Bytes()
	}
	return x.write([]byte("data: " + string(data) + "\n\n"))
}

// named sends an event with an event name ("event: …"), as the Messages API and Responses streams do.
func (x *sse) named(event string, data []byte) error {
	return x.write([]byte("event: " + event + "\ndata: " + string(data) + "\n\n"))
}

// fail ends a stream with an OpenAI error event (the HTTP status is already 200); OpenAI SDKs raise it.
func (x *sse) fail(c apierr.Code, msg string) {
	_ = x.event(apierr.OpenAIJSON(c, msg))
}

// chatChunk rewrites one node chunk for the client: the requested model name, OpenAI's object type, and no usage
// (the hub sends its own usage chunk). nil = nothing to send.
func chatChunk(data json.RawMessage, model string) []byte {
	c, err := jsonobj.Parse(data)
	if err != nil {
		return nil
	}
	c.Delete("usage")
	var choices []json.RawMessage
	if !c.Get("choices", &choices) || len(choices) == 0 {
		return nil
	}
	c.Set("object", "chat.completion.chunk")
	c.Set("model", model)
	b, _ := c.MarshalJSON()
	return b
}

// nodeChat runs a chat completion on a node: the key's scopes and reach, local-only keys, budgets and token limits
// apply as for every relayed run (route). With "stream": true the answer is server-sent events; nodes that stream
// (protocol.FeatureChatStream) are relayed chunk by chunk, others answer in one piece that the hub sends as chunks.
func (s *Server) nodeChat(w http.ResponseWriter, r *http.Request, p *auth.Principal, o *jsonobj.Object, model string, mo protocol.Model) {
	var stream bool
	if o.Has("stream") && !o.Get("stream", &stream) {
		info(r).model = trunc(model, 64)
		apierr.WriteOpenAI(w, apierr.BadRequest, "stream: true or false")
		return
	}
	var so struct {
		IncludeUsage bool `json:"include_usage"`
	}
	o.Get("stream_options", &so)
	s.runNodeChat(w, r, p, o, model, mo, stream, openAIChat{includeUsage: so.IncludeUsage, model: model})
}

// chatFormat is how a node chat run answers its client: OpenAI chat completions (openAIChat), the
// Anthropic-compatible Messages API (messages.go) or the OpenAI Responses API (responses.go). The run itself, its checks, limits,
// routing and accounting are the same for all of them (runNodeChat).
type chatFormat interface {
	// fail answers an error before anything was sent.
	fail(w http.ResponseWriter, c apierr.Code, msg string)
	// complete answers the whole completion (the node's chat.completion, chatCompletion); u is its usage.
	complete(w http.ResponseWriter, completion *jsonobj.Object, u apiconv.Usage)
	// chunk sends one OpenAI chat.completion.chunk of a stream.
	chunk(out *sse, b []byte) error
	// end closes a stream after its last chunk.
	end(out *sse, completion *jsonobj.Object, u apiconv.Usage) error
	// streamFail ends a stream that already began with an error.
	streamFail(out *sse, c apierr.Code, msg string)
}

// openAIChat answers as /openai/v1/chat/completions.
type openAIChat struct {
	includeUsage bool
	model        string
}

func (openAIChat) fail(w http.ResponseWriter, c apierr.Code, msg string) {
	apierr.WriteOpenAI(w, c, msg)
}

func (openAIChat) complete(w http.ResponseWriter, completion *jsonobj.Object, _ apiconv.Usage) {
	writeJSON(w, 200, completion)
}

func (openAIChat) chunk(out *sse, b []byte) error { return out.event(b) }

func (f openAIChat) end(out *sse, completion *jsonobj.Object, _ apiconv.Usage) error {
	if f.includeUsage {
		b, _ := json.Marshal(map[string]any{"id": completion.String("id"), "object": "chat.completion.chunk", "created": completion.Raw("created"),
			"model": f.model, "choices": []any{}, "usage": completion.Raw("usage")})
		if err := out.event(b); err != nil {
			return err
		}
	}
	return out.event([]byte("[DONE]"))
}

func (openAIChat) streamFail(out *sse, c apierr.Code, msg string) { out.fail(c, msg) }

// runNodeChat runs an OpenAI chat completion request o (without stream and stream_options) on a node chat model
// and answers in the format f.
func (s *Server) runNodeChat(w http.ResponseWriter, r *http.Request, p *auth.Principal, o *jsonobj.Object, model string, mo protocol.Model, stream bool, f chatFormat) {
	ri := info(r)
	ri.model = trunc(model, 64)
	if mo.Task != protocol.TaskChat {
		f.fail(w, apierr.BadRequest, fmt.Sprintf("model %s is a %s model, not a chat model", mo.ID, mo.Task))
		return
	}
	if err := checkChatMessages(o.Raw("messages")); err != nil {
		f.fail(w, apierr.BadRequest, err.Error())
		return
	}
	if err := checkChatTools(o.Raw("tools")); err != nil {
		f.fail(w, apierr.BadRequest, err.Error())
		return
	}
	if o.Has("n") && string(o.Raw("n")) != "null" { // one choice per request: n > 1 would multiply the node's work
		var n int64
		if !o.Get("n", &n) || n != 1 {
			f.fail(w, apierr.BadRequest, "n: only 1 is supported for chat models on nodes")
			return
		}
	}
	if err := s.clampMaxTokens(o); err != nil {
		f.fail(w, apierr.BadRequest, err.Error())
		return
	}
	o.Delete("stream")
	o.Delete("stream_options")
	nodeBody, _ := o.MarshalJSON()

	timeout := time.Duration(s.cfg.OpenAI.ChatTimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 300 * time.Second
	}
	ri.timeout = timeout
	until := answerAfter(w, timeout)
	est := newChatEstimate(o, s.cfg.OpenAI.MinChatTokens)
	ri.estimate = est.usage
	out := &sse{w: w, rc: http.NewResponseController(w), ri: ri, until: until}
	defer func() {
		if p := recover(); p != nil { // wrapWith answers it and records it, but not in a stream that has begun
			if out.started && p != http.ErrAbortHandler {
				f.streamFail(out, apierr.Internal, "internal error")
			}
			panic(p)
		}
	}()
	ctx := r.Context()
	stop := func() {}
	if stream {
		stop = out.keepAlive()
		defer stop()
		ctx = nodes.WithStream(ctx, func(c nodes.StreamChunk) error {
			if !out.sent {
				ri.node, ri.path = c.Node, c.Path
			}
			if b := chatChunk(c.Data, model); b != nil {
				est.delivered(b)
				ri.begun = est.chars > 0
				return f.chunk(out, b)
			}
			return nil
		})
	}
	res, rf := s.route(ctx, ri, model, protocol.ContentTypeChat, nodeBody)
	stop()
	if rf == nil {
		rf = res.failure()
	}
	if rf != nil {
		if out.started {
			ri.failed = rf.Status
			f.streamFail(out, rf.Code, rf.Message)
			return
		}
		fail(w, ri, rf, f.fail)
		return
	}
	completion := chatCompletion(res.obj, model, ri.id)
	var cu struct {
		P         int64 `json:"prompt_tokens"`
		C         int64 `json:"completion_tokens"`
		Estimated bool  `json:"estimated"`
	}
	completion.Get("usage", &cu)
	u := apiconv.Usage{Input: cu.P, Output: cu.C, Estimated: cu.Estimated}
	if !stream {
		writePathHeaders(w, ri)
		f.complete(w, completion, u)
		return
	}
	id, created := completion.String("id"), completion.Raw("created")
	if !out.sent { // the node answered in one piece: send it as chunks
		var choices []struct {
			Index        int             `json:"index"`
			Message      json.RawMessage `json:"message"`
			FinishReason json.RawMessage `json:"finish_reason"`
		}
		completion.Get("choices", &choices)
		for _, ch := range choices {
			delta := jsonobj.New()
			if m, err := jsonobj.Parse(ch.Message); err == nil {
				delta = m
			}
			if !delta.Has("role") {
				delta.Set("role", "assistant")
			}
			indexToolCalls(delta)
			for _, d := range []struct {
				delta  any
				finish json.RawMessage
			}{{delta, json.RawMessage("null")}, {map[string]any{}, ch.FinishReason}} {
				if len(d.finish) == 0 {
					d.finish = json.RawMessage(`"stop"`)
				}
				b, _ := json.Marshal(map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
					"choices": []map[string]any{{"index": ch.Index, "delta": d.delta, "finish_reason": d.finish}}})
				if f.chunk(out, b) != nil {
					ri.failed = apierr.ClientClosed.Status
					return
				}
			}
		}
	}
	if f.end(out, completion, u) != nil {
		ri.failed = apierr.ClientClosed.Status
	}
}

func indexToolCalls(delta *jsonobj.Object) {
	var calls []map[string]json.RawMessage
	if !delta.Get("tool_calls", &calls) || len(calls) == 0 {
		return
	}
	for i, c := range calls {
		if _, ok := c["index"]; !ok && c != nil { // nil: the node sent null
			c["index"], _ = json.Marshal(i)
		}
	}
	delta.Set("tool_calls", calls)
}

// chatCompletion is the node's answer as an OpenAI chat.completion: hub-only fields removed, the requested model
// name, and usage in OpenAI's shape from what the hub counted (route → countUsage), with "estimated": true when that is
// the hub's estimate.
func chatCompletion(obj *jsonobj.Object, model, reqID string) *jsonobj.Object {
	c := obj.Clone()
	for _, k := range hubOnlyFields {
		c.Delete(k)
	}
	c.Set("object", "chat.completion")
	c.Set("model", model)
	if c.String("id") == "" {
		c.Set("id", "chatcmpl-"+reqID)
	}
	if !c.Has("created") {
		c.Set("created", time.Now().Unix())
	}
	if !c.Has("choices") {
		c.Set("choices", []any{})
	}
	var u struct {
		In  int64 `json:"input_tokens"`
		Out int64 `json:"output_tokens"`
		P   int64 `json:"prompt_tokens"`
		C   int64 `json:"completion_tokens"`
		Est bool  `json:"estimated"`
	}
	c.Get("usage", &u)
	in, out := max(u.In, u.P), max(u.Out, u.C)
	usage := map[string]any{"prompt_tokens": in, "completion_tokens": out, "total_tokens": in + out}
	if u.Est {
		usage["estimated"] = true
	}
	c.Set("usage", usage)
	return c
}

// clampMaxTokens caps max_tokens / max_completion_tokens at openai.maxTokens and sets max_tokens when the request
// has neither, so the node never generates more than the hub allows.
func (s *Server) clampMaxTokens(o *jsonobj.Object) error {
	limit := int64(s.cfg.OpenAI.MaxTokens)
	if limit <= 0 {
		limit = 4096
	}
	set := false
	for _, k := range []string{"max_tokens", "max_completion_tokens"} {
		if !o.Has(k) || string(o.Raw(k)) == "null" {
			o.Delete(k)
			continue
		}
		var n int64
		if !o.Get(k, &n) || n < 1 {
			return fmt.Errorf("%s: a positive integer", k)
		}
		o.Set(k, min(n, limit))
		set = true
	}
	if !set {
		o.Set("max_tokens", limit)
	}
	return nil
}

// chatEstimate estimates a chat request's tokens for when the node does not say (no usage, or the run was
// cancelled or lost midway): about 4 characters per token of the messages' text, 256 per image, sound or film,
// and the text of the chunks the client already got; never less than the floor (openai.minChatTokens).
type chatEstimate struct {
	mu     sync.Mutex
	prompt int64
	chars  int64 // completion text delivered so far
	floor  int64
}

func newChatEstimate(o *jsonobj.Object, floor int) *chatEstimate {
	e := &chatEstimate{floor: int64(max(floor, 0))}
	chars := messageChars(o.Raw("messages"))
	for _, k := range []string{"tools", "functions", "response_format"} { // part of the prompt
		if t := o.Raw(k); string(t) != "null" {
			chars += int64(len(t))
		}
	}
	e.prompt = (chars + 3) / 4
	return e
}

// mediaChars is what a picture, a sound or a film counts: 256 tokens. Its base64 says little about tokens (a second of
// sound is some 40,000 characters and about ten tokens).
const mediaChars = 256 * 4

// messageChars counts the text of messages: all strings in content, tool_calls and function_call (the exact names, as in
// checkChatMessages), whatever their fields are called, except the type of a content part or call. It reads token by
// token: as Go values a body of many small objects takes some fifty times its size.
func messageChars(messages json.RawMessage) (n int64) {
	dec := json.NewDecoder(bytes.NewReader(messages))
	dec.UseNumber() // a number too large for a float is no error
	// each calls f for every value in the array or object that t opens, with its key, and reads the closing bracket.
	each := func(t json.Token, f func(key string, v json.Token)) {
		open, _ := t.(json.Delim)
		for open != 0 && dec.More() {
			key := ""
			if open == '{' {
				k, _ := dec.Token()
				key, _ = k.(string)
			}
			v, err := dec.Token()
			if err != nil {
				return
			}
			f(key, v)
		}
		if open != 0 {
			_, _ = dec.Token()
		}
	}
	// count adds the strings in v, the value of key in the object that parent names.
	var count func(parent, key string, v json.Token)
	count = func(parent, key string, v json.Token) {
		if s, ok := v.(string); ok && (parent != "" || key != "type") {
			n += stringChars(parent, key, s)
		}
		each(v, func(k string, x json.Token) {
			if v == json.Delim('[') {
				count(parent, key, x)
			} else {
				count(key, k, x)
			}
		})
	}
	var skip func(string, json.Token)
	skip = func(_ string, v json.Token) { each(v, skip) }
	list, _ := dec.Token()
	each(list, func(_ string, message json.Token) {
		n += 4 // role and framing
		each(message, func(field string, v json.Token) {
			switch field {
			case "content", "tool_calls", "function_call":
				count("", "", v)
			default:
				skip("", v)
			}
		})
	})
	return n
}

// stringChars is the length of s. Only the fields made for files differ: a picture, a sound or a film there counts
// mediaChars, another file its decoded size.
func stringChars(parent, key, s string) int64 {
	size := int64(len(s))
	label, data, _ := strings.Cut(s, ",")
	isURL := strings.HasPrefix(label, "data:") && strings.HasSuffix(label, ";base64")
	sound := parent == "input_audio" && key == "data" // base64, with some providers as a data URL
	media := key == "url" && (parent == "audio_url" || parent == "video_url")
	image := key == "url" && parent == "image_url" || key == "image_url"
	switch {
	case (media || image) && (strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://")): // the provider fetches it
		return mediaChars
	case sound && !isURL:
		data = s
	case isURL && (sound || media || image || key == "file_data"):
	default:
		return size
	}
	b, ok := decodeBase64(data)
	if !ok {
		return size
	}
	if sound || media {
		return mediaChars
	}
	switch kind, _, _ := strings.Cut(label[len("data:"):], "/"); strings.ToLower(kind) {
	case "image", "audio", "video":
		return mediaChars
	}
	if image { // the label may be missing or wrong: parseDataURL looks at the bytes too
		if _, ok := imageType(b); ok {
			return mediaChars
		}
	}
	return int64(len(b))
}

// decodeBase64 is s decoded, with or without padding; false: s is no base64.
func decodeBase64(s string) ([]byte, bool) {
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding} {
		if b, err := enc.DecodeString(s); err == nil {
			return b, true
		}
	}
	return nil, false
}

// textLen is the length of a JSON string, 0 for anything else.
func textLen(raw json.RawMessage) int64 {
	var t string
	_ = json.Unmarshal(raw, &t)
	return int64(len(t))
}

// callText is the tool calls of a stream delta or of an answer's message; function_call is their older form.
type callText struct {
	ToolCalls    json.RawMessage `json:"tool_calls"`
	FunctionCall json.RawMessage `json:"function_call"`
}

// chars counts the arguments.
func (c callText) chars() int64 {
	type function struct {
		Arguments json.RawMessage `json:"arguments"`
	}
	var calls []struct {
		Function function `json:"function"`
	}
	_ = json.Unmarshal(c.ToolCalls, &calls)
	var f function
	_ = json.Unmarshal(c.FunctionCall, &f)
	n := textLen(f.Arguments)
	for _, t := range calls {
		n += textLen(t.Function.Arguments)
	}
	return n
}

// answerText is the text of a stream delta or of an answer's message. Providers name the reasoning either way, and some
// send the same text under both names.
type answerText struct {
	Content          json.RawMessage `json:"content"`
	ReasoningContent json.RawMessage `json:"reasoning_content"`
	Reasoning        json.RawMessage `json:"reasoning"`
	Refusal          json.RawMessage `json:"refusal"`
	callText
}

func (a answerText) chars() int64 {
	return textLen(a.Content) + max(textLen(a.ReasoningContent), textLen(a.Reasoning)) + textLen(a.Refusal) + a.callText.chars()
}

// delivered adds the text of one chunk sent to the client.
func (e *chatEstimate) delivered(chunk []byte) {
	var c struct {
		Choices []struct {
			Delta answerText `json:"delta"`
		} `json:"choices"`
	}
	if json.Unmarshal(chunk, &c) != nil {
		return
	}
	e.mu.Lock()
	for _, ch := range c.Choices {
		e.chars += ch.Delta.chars()
	}
	e.mu.Unlock()
}

// usage is the estimate; obj is the node's completion when it answered (its message text counts when nothing
// was streamed).
func (e *chatEstimate) usage(obj *jsonobj.Object) *protocol.Usage {
	e.mu.Lock()
	chars := e.chars
	e.mu.Unlock()
	if chars == 0 && obj != nil {
		var choices []struct {
			Message answerText `json:"message"`
		}
		obj.Get("choices", &choices)
		for _, ch := range choices {
			chars += ch.Message.chars()
		}
	}
	u := &protocol.Usage{InputTokens: e.prompt, OutputTokens: (chars + 3) / 4}
	if u.Total() < e.floor {
		u.InputTokens += e.floor - u.Total()
	}
	return u
}
