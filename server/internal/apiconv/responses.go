// SPDX-License-Identifier: Apache-2.0

package apiconv

import (
	"encoding/json"
	"fmt"
	"strings"

	"kinherd.dev/hub/server/internal/jsonobj"
)

type responsesRequest struct {
	Model              string          `json:"model"`
	Input              json.RawMessage `json:"input"`
	Instructions       json.RawMessage `json:"instructions"`
	Tools              json.RawMessage `json:"tools"`
	ToolChoice         json.RawMessage `json:"tool_choice"`
	ParallelToolCalls  json.RawMessage `json:"parallel_tool_calls"`
	MaxOutputTokens    json.RawMessage `json:"max_output_tokens"`
	Temperature        json.RawMessage `json:"temperature"`
	TopP               json.RawMessage `json:"top_p"`
	Text               json.RawMessage `json:"text"`
	Stream             json.RawMessage `json:"stream"`
	Store              json.RawMessage `json:"store"`
	PreviousResponseID json.RawMessage `json:"previous_response_id"`
	Conversation       json.RawMessage `json:"conversation"`
	Background         json.RawMessage `json:"background"`
	Metadata           json.RawMessage `json:"metadata"`
	User               string          `json:"user"`
	SafetyIdentifier   string          `json:"safety_identifier"`
}

// echoFields are the request fields a Responses API response object repeats.
var echoFields = []string{"instructions", "tools", "tool_choice", "parallel_tool_calls", "max_output_tokens",
	"temperature", "top_p", "text", "metadata", "user"}

// FromResponses translates an OpenAI Responses API request (POST /v1/responses) to a chat completion request.
// The hub keeps no state: store is treated as false whatever it says, and previous_response_id, conversation and
// background are refused (an *Error). Mapped: input (a string, or message, function_call and
// function_call_output items; reasoning items are dropped), instructions (a leading system message), tools of type
// function, tool_choice, parallel_tool_calls, max_output_tokens, temperature, top_p, text.format (json_object,
// json_schema), user / safety_identifier.
func FromResponses(body []byte) (Request, error) {
	var req responsesRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return Request{}, decodeErr(err)
	}
	all, err := jsonobj.Parse(body)
	if err != nil {
		return Request{}, errf("body must be a JSON object: %v", err)
	}
	if req.Model == "" {
		return Request{}, errf("model: required")
	}
	var id string
	if !isNull(req.PreviousResponseID) && (json.Unmarshal(req.PreviousResponseID, &id) != nil || id != "") {
		return Request{}, errf("previous_response_id: not supported; this hub stores no responses (store is always false), send the whole conversation in input")
	}
	if !isNull(req.Conversation) {
		return Request{}, errf("conversation: not supported; this hub stores no conversations, send the whole conversation in input")
	}
	var bg bool
	if !isNull(req.Background) && (json.Unmarshal(req.Background, &bg) != nil || bg) {
		return Request{}, errf("background: not supported; this hub stores no responses")
	}
	var stream bool
	if !isNull(req.Stream) && json.Unmarshal(req.Stream, &stream) != nil {
		return Request{}, errf("stream: true or false")
	}
	var store bool
	if !isNull(req.Store) && json.Unmarshal(req.Store, &store) != nil {
		return Request{}, errf("store: true or false")
	}
	out := map[string]any{"model": req.Model}
	var msgs []chatMsg
	if !isNull(req.Instructions) {
		var s string
		if json.Unmarshal(req.Instructions, &s) != nil {
			return Request{}, errf("instructions: a string")
		}
		if s != "" {
			msgs = append(msgs, chatMsg{Role: "system", Content: s})
		}
	}
	conv, err := responsesInput(req.Input)
	if err != nil {
		return Request{}, err
	}
	msgs = append(msgs, conv...)
	if len(msgs) > MaxMessages {
		return Request{}, errf("input: at most %d items", MaxMessages)
	}
	out["messages"] = msgs
	if !isNull(req.Tools) {
		tools, err := responsesTools(req.Tools)
		if err != nil {
			return Request{}, err
		}
		if len(tools) > 0 {
			out["tools"] = tools
		}
	}
	if !isNull(req.ToolChoice) {
		var s string
		if json.Unmarshal(req.ToolChoice, &s) == nil {
			if s != "auto" && s != "none" && s != "required" {
				return Request{}, errf("tool_choice: auto, none, required or {type: function, name}")
			}
			out["tool_choice"] = s
		} else {
			var tc struct{ Type, Name string }
			if json.Unmarshal(req.ToolChoice, &tc) != nil || tc.Type != "function" || tc.Name == "" {
				return Request{}, errf("tool_choice: auto, none, required or {type: function, name}")
			}
			out["tool_choice"] = map[string]any{"type": "function", "function": map[string]string{"name": tc.Name}}
		}
	}
	if !isNull(req.ParallelToolCalls) {
		var b bool
		if json.Unmarshal(req.ParallelToolCalls, &b) != nil {
			return Request{}, errf("parallel_tool_calls: true or false")
		}
		out["parallel_tool_calls"] = b
	}
	if !isNull(req.MaxOutputTokens) {
		var n int64
		if json.Unmarshal(req.MaxOutputTokens, &n) != nil || n < 1 {
			return Request{}, errf("max_output_tokens: a positive integer")
		}
		out["max_tokens"] = n
	}
	for k, v := range map[string]json.RawMessage{"temperature": req.Temperature, "top_p": req.TopP} {
		if isNull(v) {
			continue
		}
		var f float64
		if json.Unmarshal(v, &f) != nil {
			return Request{}, errf("%s: a number", k)
		}
		out[k] = f
	}
	if !isNull(req.Text) {
		rf, err := responsesFormat(req.Text)
		if err != nil {
			return Request{}, err
		}
		if rf != nil {
			out["response_format"] = rf
		}
	}
	if u := req.SafetyIdentifier; u != "" {
		out["user"] = u
	} else if req.User != "" {
		out["user"] = req.User
	}
	echo := map[string]json.RawMessage{}
	for _, k := range echoFields {
		if v := all.Raw(k); !isNull(v) {
			echo[k] = v
		}
	}
	return Request{Model: req.Model, Stream: stream, Chat: mustJSON(out), Echo: echo}, nil
}

type responsesItem struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Output    json.RawMessage `json:"output"`
}

func responsesInput(raw json.RawMessage) ([]chatMsg, error) {
	if isNull(raw) {
		return nil, errf("input: required, a string or an array of items")
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []chatMsg{{Role: "user", Content: s}}, nil
	}
	var items []responsesItem
	if json.Unmarshal(raw, &items) != nil {
		return nil, errf("input: a string or an array of items")
	}
	if len(items) == 0 {
		return nil, errf("input: must not be empty")
	}
	var out []chatMsg
	for i, it := range items {
		typ := it.Type
		if typ == "" && it.Role != "" {
			typ = "message"
		}
		switch typ {
		case "message":
			m, err := responsesMessage(it, i)
			if err != nil {
				return nil, err
			}
			out = append(out, m)
		case "function_call":
			if it.CallID == "" || it.Name == "" {
				return nil, errf("input[%d]: function_call needs call_id and name", i)
			}
			var tc toolCall
			tc.ID, tc.Type, tc.Function.Name, tc.Function.Arguments = it.CallID, "function", it.Name, it.Arguments
			if n := len(out); n > 0 && out[n-1].Role == "assistant" {
				out[n-1].ToolCalls = append(out[n-1].ToolCalls, tc)
				if out[n-1].Content == "" {
					out[n-1].Content = nil
				}
			} else {
				out = append(out, chatMsg{Role: "assistant", ToolCalls: []toolCall{tc}})
			}
		case "function_call_output":
			if it.CallID == "" {
				return nil, errf("input[%d]: function_call_output needs call_id", i)
			}
			text, err := responsesOutputText(it.Output)
			if err != nil {
				return nil, errf("input[%d].output: %v", i, err)
			}
			out = append(out, chatMsg{Role: "tool", ToolCallID: it.CallID, Content: text})
		case "reasoning": // the node's model keeps no reasoning state; dropped
		case "item_reference":
			return nil, errf("input[%d]: item_reference is not supported; this hub stores no items", i)
		default:
			return nil, errf("input[%d].type: %q is not supported (message, function_call, function_call_output)", i, trunc(typ))
		}
	}
	return out, nil
}

func responsesMessage(it responsesItem, i int) (chatMsg, error) {
	role := it.Role
	switch role {
	case "user", "assistant", "system":
	case "developer":
		role = "system"
	default:
		return chatMsg{}, errf("input[%d].role: user, assistant, system or developer", i)
	}
	var s string
	if json.Unmarshal(it.Content, &s) == nil {
		return chatMsg{Role: role, Content: s}, nil
	}
	var parts []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		Refusal  string          `json:"refusal"`
		ImageURL json.RawMessage `json:"image_url"`
	}
	if json.Unmarshal(it.Content, &parts) != nil {
		return chatMsg{}, errf("input[%d].content: a string or an array of content parts", i)
	}
	var out []chatPart
	for j, p := range parts {
		switch p.Type {
		case "input_text", "output_text", "text":
			out = append(out, chatPart{Type: "text", Text: p.Text})
		case "refusal":
			out = append(out, chatPart{Type: "text", Text: p.Refusal})
		case "input_image":
			var url string
			if json.Unmarshal(p.ImageURL, &url) != nil || url == "" {
				return chatMsg{}, errf("input[%d].content[%d]: input_image needs image_url (a data:image/…;base64 URL); file_id is not supported", i, j)
			}
			if role != "user" {
				return chatMsg{}, errf("input[%d].content[%d]: images only in user messages", i, j)
			}
			out = append(out, chatPart{Type: "image_url", ImageURL: &imageURL{URL: url}})
		default:
			return chatMsg{}, errf("input[%d].content[%d].type: %q is not supported (input_text, input_image, output_text)", i, j, trunc(p.Type))
		}
	}
	if role != "user" { // system and assistant content as one string
		var b strings.Builder
		for _, p := range out {
			b.WriteString(p.Text)
		}
		return chatMsg{Role: role, Content: b.String()}, nil
	}
	return chatMsg{Role: role, Content: userContent(out)}, nil
}

func responsesOutputText(raw json.RawMessage) (string, error) {
	if isNull(raw) {
		return "", nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil
	}
	var parts []struct{ Type, Text string }
	if json.Unmarshal(raw, &parts) != nil {
		return "", fmt.Errorf("a string or an array of input_text parts")
	}
	var b strings.Builder
	for k, p := range parts {
		if p.Type != "input_text" && p.Type != "output_text" && p.Type != "text" {
			return "", fmt.Errorf("[%d].type: only text parts in function_call_output", k)
		}
		b.WriteString(p.Text)
	}
	return b.String(), nil
}

func responsesTools(raw json.RawMessage) ([]chatTool, error) {
	var tools []struct {
		Type        string          `json:"type"`
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
		Strict      json.RawMessage `json:"strict"`
	}
	if json.Unmarshal(raw, &tools) != nil {
		return nil, errf("tools: an array of {type: \"function\", name, description, parameters}")
	}
	out := make([]chatTool, 0, len(tools))
	for i, t := range tools {
		if t.Type != "function" {
			return nil, errf("tools[%d].type: only \"function\" tools on node models (no built-in tools), got %q", i, trunc(t.Type))
		}
		if t.Name == "" {
			return nil, errf("tools[%d].name: required", i)
		}
		f := chatFunction{Name: t.Name, Description: t.Description, Parameters: t.Parameters}
		if !isNull(t.Strict) {
			f.Strict = t.Strict
		}
		out = append(out, chatTool{Type: "function", Function: f})
	}
	return out, nil
}

func responsesFormat(raw json.RawMessage) (any, error) {
	var t struct {
		Format *struct {
			Type        string          `json:"type"`
			Name        string          `json:"name"`
			Schema      json.RawMessage `json:"schema"`
			Strict      json.RawMessage `json:"strict"`
			Description string          `json:"description"`
		} `json:"format"`
	}
	if json.Unmarshal(raw, &t) != nil {
		return nil, errf("text: {format: {type: text | json_object | json_schema}}")
	}
	if t.Format == nil {
		return nil, nil
	}
	switch t.Format.Type {
	case "", "text":
		return nil, nil
	case "json_object":
		return map[string]string{"type": "json_object"}, nil
	case "json_schema":
		if isNull(t.Format.Schema) {
			return nil, errf("text.format.schema: required for json_schema")
		}
		js := map[string]any{"name": t.Format.Name, "schema": t.Format.Schema}
		if !isNull(t.Format.Strict) {
			js["strict"] = t.Format.Strict
		}
		if t.Format.Description != "" {
			js["description"] = t.Format.Description
		}
		return map[string]any{"type": "json_schema", "json_schema": js}, nil
	default:
		return nil, errf("text.format.type: text, json_object or json_schema")
	}
}

// responseObject is a Responses API response object.
func responseObject(id, model string, created int64, status string, output []any, u *Usage, echo map[string]json.RawMessage, extra map[string]any) map[string]any {
	r := map[string]any{"id": id, "object": "response", "created_at": created, "status": status, "model": model,
		"output": output, "error": nil, "incomplete_details": nil, "store": false, "previous_response_id": nil,
		"instructions": nil, "max_output_tokens": nil, "metadata": map[string]any{}, "parallel_tool_calls": true,
		"temperature": nil, "top_p": nil, "tool_choice": "auto", "tools": []any{}, "truncation": "disabled",
		"text": map[string]any{"format": map[string]string{"type": "text"}}, "user": nil,
		"reasoning": map[string]any{"effort": nil, "summary": nil}, "usage": nil}
	for k, v := range echo {
		r[k] = v
	}
	if u != nil {
		m := u.counts()
		m["total_tokens"] = u.Input + u.Output
		m["input_tokens_details"], m["output_tokens_details"] = map[string]int64{"cached_tokens": 0}, map[string]int64{"reasoning_tokens": 0}
		r["usage"] = m
	}
	for k, v := range extra {
		r[k] = v
	}
	return r
}

// finishStatus maps a chat finish_reason to a response status and incomplete_details.
func finishStatus(finish string) (string, any) {
	switch finish {
	case "length":
		return "incomplete", map[string]string{"reason": "max_output_tokens"}
	case "content_filter":
		return "incomplete", map[string]string{"reason": "content_filter"}
	}
	return "completed", nil
}

func messageItem(id, text, status string) map[string]any {
	return map[string]any{"type": "message", "id": id, "status": status, "role": "assistant",
		"content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}}
}

func callItem(id, callID, name, args, status string) map[string]any {
	return map[string]any{"type": "function_call", "id": id, "call_id": callID, "name": name, "arguments": args, "status": status}
}

// ToResponse turns a node's chat.completion into a Responses API response object. id is the response id
// ("resp_…"); echo holds the request fields to repeat (Request.Echo).
func ToResponse(chatCompletion []byte, id, model string, created int64, echo map[string]json.RawMessage, u Usage) ([]byte, error) {
	c, err := parseCompletion(chatCompletion)
	if err != nil {
		return nil, err
	}
	output := []any{}
	finish := ""
	if len(c.Choices) > 0 {
		ch := c.Choices[0]
		finish = ch.FinishReason
		text := contentText(ch.Message.Content)
		if text == "" {
			text = ch.Message.Refusal
		}
		if text != "" {
			output = append(output, messageItem(itemID("msg", id, len(output)), text, "completed"))
		}
		for k, tc := range ch.Message.ToolCalls {
			callID := tc.ID
			if callID == "" {
				callID = fmt.Sprintf("call_%s_%d", strings.TrimPrefix(id, "resp_"), k)
			}
			output = append(output, callItem(itemID("fc", id, len(output)), callID, tc.Function.Name, tc.Function.Arguments, "completed"))
		}
	}
	status, inc := finishStatus(finish)
	return mustJSON(responseObject(id, model, created, status, output, &u, echo, map[string]any{"incomplete_details": inc})), nil
}

func itemID(prefix, respID string, n int) string {
	return fmt.Sprintf("%s_%s_%d", prefix, strings.TrimPrefix(respID, "resp_"), n)
}

// ResponsesStream turns chat.completion.chunk events into Responses API streaming events: response.created and
// response.in_progress; per output item response.output_item.added, then for a message response.content_part.added,
// response.output_text.delta… response.output_text.done, response.content_part.done, or for a function call
// response.function_call_arguments.delta… response.function_call_arguments.done; response.output_item.done; and
// at the end response.completed (or response.incomplete, or response.failed). Every event has a sequence_number.
type ResponsesStream struct {
	id, model string
	created   int64
	echo      map[string]json.RawMessage
	emit      Emit
	seq       int
	started   bool
	ended     bool
	output    []any
	open      bool
	kind      string // "message" or "function_call"
	itemID    string
	callID    string
	name      string
	tool      int
	text      strings.Builder
	finish    string
}

// NewResponsesStream starts a translator.
func NewResponsesStream(id, model string, created int64, echo map[string]json.RawMessage, emit Emit) *ResponsesStream {
	return &ResponsesStream{id: id, model: model, created: created, echo: echo, emit: emit}
}

func (s *ResponsesStream) send(event string, v map[string]any) error {
	v["type"] = event
	v["sequence_number"] = s.seq
	s.seq++
	return s.emit(event, mustJSON(v))
}

func (s *ResponsesStream) start() error {
	if s.started {
		return nil
	}
	s.started = true
	r := responseObject(s.id, s.model, s.created, "in_progress", []any{}, nil, s.echo, nil)
	if err := s.send("response.created", map[string]any{"response": r}); err != nil {
		return err
	}
	return s.send("response.in_progress", map[string]any{"response": r})
}

func (s *ResponsesStream) closeItem() error {
	if !s.open {
		return nil
	}
	s.open = false
	idx := len(s.output)
	var item map[string]any
	if s.kind == "message" {
		text := s.text.String()
		part := map[string]any{"type": "output_text", "text": text, "annotations": []any{}}
		if err := s.send("response.output_text.done", map[string]any{"item_id": s.itemID, "output_index": idx, "content_index": 0,
			"text": text, "logprobs": []any{}}); err != nil {
			return err
		}
		if err := s.send("response.content_part.done", map[string]any{"item_id": s.itemID, "output_index": idx, "content_index": 0,
			"part": part}); err != nil {
			return err
		}
		item = messageItem(s.itemID, text, "completed")
	} else {
		args := s.text.String()
		if err := s.send("response.function_call_arguments.done", map[string]any{"item_id": s.itemID, "output_index": idx,
			"name": s.name, "arguments": args}); err != nil {
			return err
		}
		item = callItem(s.itemID, s.callID, s.name, args, "completed")
	}
	s.output = append(s.output, item)
	return s.send("response.output_item.done", map[string]any{"output_index": idx, "item": item})
}

func (s *ResponsesStream) openItem(kind, callID, name string) error {
	if err := s.closeItem(); err != nil {
		return err
	}
	idx := len(s.output)
	s.open, s.kind, s.callID, s.name = true, kind, callID, name
	s.text.Reset()
	if kind == "message" {
		s.itemID = itemID("msg", s.id, idx)
		item := map[string]any{"type": "message", "id": s.itemID, "status": "in_progress", "role": "assistant", "content": []any{}}
		if err := s.send("response.output_item.added", map[string]any{"output_index": idx, "item": item}); err != nil {
			return err
		}
		return s.send("response.content_part.added", map[string]any{"item_id": s.itemID, "output_index": idx, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}})
	}
	s.itemID = itemID("fc", s.id, idx)
	return s.send("response.output_item.added", map[string]any{"output_index": idx, "item": callItem(s.itemID, callID, name, "", "in_progress")})
}

// Chunk translates one chat.completion.chunk (JSON). Chunks that are not JSON are ignored.
func (s *ResponsesStream) Chunk(b []byte) error {
	var c chunk
	if json.Unmarshal(b, &c) != nil {
		return nil
	}
	if err := s.start(); err != nil {
		return err
	}
	for _, ch := range c.Choices {
		text := ""
		if ch.Delta.Content != nil {
			text = *ch.Delta.Content
		} else if ch.Delta.Refusal != nil {
			text = *ch.Delta.Refusal
		}
		if text != "" {
			if !s.open || s.kind != "message" {
				if err := s.openItem("message", "", ""); err != nil {
					return err
				}
			}
			s.text.WriteString(text)
			if err := s.send("response.output_text.delta", map[string]any{"item_id": s.itemID, "output_index": len(s.output),
				"content_index": 0, "delta": text, "logprobs": []any{}}); err != nil {
				return err
			}
		}
		for k, tc := range ch.Delta.ToolCalls {
			idx := k
			if tc.Index != nil {
				idx = *tc.Index
			}
			if !s.open || s.kind != "function_call" || s.tool != idx {
				callID := tc.ID
				if callID == "" {
					callID = fmt.Sprintf("call_%s_%d", strings.TrimPrefix(s.id, "resp_"), idx)
				}
				if err := s.openItem("function_call", callID, tc.Function.Name); err != nil {
					return err
				}
				s.tool = idx
			} else if tc.Function.Name != "" && s.name == "" {
				s.name = tc.Function.Name
			}
			if a := tc.Function.Arguments; a != "" {
				s.text.WriteString(a)
				if err := s.send("response.function_call_arguments.delta", map[string]any{"item_id": s.itemID,
					"output_index": len(s.output), "delta": a}); err != nil {
					return err
				}
			}
		}
		if ch.FinishReason != nil && *ch.FinishReason != "" {
			s.finish = *ch.FinishReason
		}
	}
	return nil
}

// End closes the stream after the last chunk: response.completed (response.incomplete when the output was cut at
// max_output_tokens) with the whole response and its usage.
func (s *ResponsesStream) End(u Usage) error {
	if s.ended {
		return nil
	}
	s.ended = true
	if err := s.start(); err != nil {
		return err
	}
	if err := s.closeItem(); err != nil {
		return err
	}
	status, inc := finishStatus(s.finish)
	r := responseObject(s.id, s.model, s.created, status, s.output, &u, s.echo, map[string]any{"incomplete_details": inc})
	event := "response.completed"
	if status == "incomplete" {
		event = "response.incomplete"
	}
	return s.send(event, map[string]any{"response": r})
}

// Fail ends the stream with response.failed carrying the error code and message.
func (s *ResponsesStream) Fail(code, msg string) error {
	if s.ended {
		return nil
	}
	s.ended = true
	if err := s.start(); err != nil {
		return err
	}
	out := s.output
	if out == nil {
		out = []any{}
	}
	r := responseObject(s.id, s.model, s.created, "failed", out, nil, s.echo, map[string]any{"error": map[string]string{"code": code, "message": msg}})
	return s.send("response.failed", map[string]any{"response": r})
}
