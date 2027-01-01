// SPDX-License-Identifier: Apache-2.0

package apiconv

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Request is a client request translated to an OpenAI chat completion request for a node.
type Request struct {
	Model  string
	Stream bool
	Chat   []byte // the chat completion request, without stream
	// Echo holds Responses API request fields the response object repeats (instructions, tools, …).
	Echo map[string]json.RawMessage
}

type anthropicRequest struct {
	Model         string          `json:"model"`
	MaxTokens     json.RawMessage `json:"max_tokens"`
	System        json.RawMessage `json:"system"`
	Messages      json.RawMessage `json:"messages"`
	Tools         json.RawMessage `json:"tools"`
	ToolChoice    json.RawMessage `json:"tool_choice"`
	StopSequences json.RawMessage `json:"stop_sequences"`
	Temperature   json.RawMessage `json:"temperature"`
	TopP          json.RawMessage `json:"top_p"`
	Metadata      *struct {
		UserID string `json:"user_id"`
	} `json:"metadata"`
	Stream json.RawMessage `json:"stream"`
}

type anthropicBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Source    *anthropicImage `json:"source"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

type anthropicImage struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
	URL       string `json:"url"`
}

// FromAnthropic translates an Anthropic Messages API request (POST /v1/messages) to a chat completion request.
// requireMaxTokens is true for /v1/messages (Anthropic requires max_tokens) and false for count_tokens.
//
// Mapped: system (a string or text blocks), messages with text, image (base64 source), tool_use and tool_result
// blocks, tools (custom tools with input_schema), tool_choice (auto, any, tool, none; disable_parallel_tool_use),
// stop_sequences, max_tokens, temperature, top_p, metadata.user_id (as user). Dropped: top_k (the node does not pass
// it to llama.cpp), thinking, cache_control, service_tier and other unknown fields; thinking and redacted_thinking
// blocks in the history. Refused (an *Error): image URL / file sources, document and server tool blocks, server
// tools (web search, bash, …).
func FromAnthropic(body []byte, requireMaxTokens bool) (Request, error) {
	var req anthropicRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return Request{}, decodeErr(err)
	}
	if req.Model == "" {
		return Request{}, errf("model: required")
	}
	out := map[string]any{"model": req.Model}
	var stream bool
	if !isNull(req.Stream) && json.Unmarshal(req.Stream, &stream) != nil {
		return Request{}, errf("stream: true or false")
	}
	if isNull(req.MaxTokens) {
		if requireMaxTokens {
			return Request{}, errf("max_tokens: required")
		}
	} else {
		var n int64
		if json.Unmarshal(req.MaxTokens, &n) != nil || n < 1 {
			return Request{}, errf("max_tokens: a positive integer")
		}
		out["max_tokens"] = n
	}
	var msgs []chatMsg
	if !isNull(req.System) {
		sys, err := anthropicSystem(req.System)
		if err != nil {
			return Request{}, err
		}
		if sys != "" {
			msgs = append(msgs, chatMsg{Role: "system", Content: sys})
		}
	}
	conv, err := anthropicMessages(req.Messages)
	if err != nil {
		return Request{}, err
	}
	msgs = append(msgs, conv...)
	out["messages"] = msgs
	if !isNull(req.Tools) {
		tools, err := anthropicTools(req.Tools)
		if err != nil {
			return Request{}, err
		}
		if len(tools) > 0 {
			out["tools"] = tools
		}
	}
	if !isNull(req.ToolChoice) {
		if err := anthropicToolChoice(req.ToolChoice, out); err != nil {
			return Request{}, err
		}
	}
	if !isNull(req.StopSequences) {
		var stops []string
		if json.Unmarshal(req.StopSequences, &stops) != nil {
			return Request{}, errf("stop_sequences: an array of strings")
		}
		if len(stops) > MaxStops {
			return Request{}, errf("stop_sequences: at most %d", MaxStops)
		}
		if len(stops) > 0 {
			out["stop"] = stops
		}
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
	if req.Metadata != nil && req.Metadata.UserID != "" {
		out["user"] = req.Metadata.UserID
	}
	return Request{Model: req.Model, Stream: stream, Chat: mustJSON(out)}, nil
}

func anthropicSystem(raw json.RawMessage) (string, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil
	}
	var blocks []anthropicBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return "", errf("system: a string or an array of text blocks")
	}
	var texts []string
	for i, b := range blocks {
		if b.Type != "text" {
			return "", errf("system[%d].type: only \"text\" blocks", i)
		}
		texts = append(texts, b.Text)
	}
	return strings.Join(texts, "\n\n"), nil
}

func anthropicMessages(raw json.RawMessage) ([]chatMsg, error) {
	var in []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if isNull(raw) || json.Unmarshal(raw, &in) != nil {
		return nil, errf("messages: required, an array of {role, content}")
	}
	if len(in) == 0 {
		return nil, errf("messages: must not be empty")
	}
	if len(in) > MaxMessages {
		return nil, errf("messages: at most %d", MaxMessages)
	}
	var out []chatMsg
	for i, m := range in {
		if m.Role != "user" && m.Role != "assistant" {
			return nil, errf("messages[%d].role: \"user\" or \"assistant\"", i)
		}
		var s string
		if json.Unmarshal(m.Content, &s) == nil {
			out = append(out, chatMsg{Role: m.Role, Content: s})
			continue
		}
		var blocks []anthropicBlock
		if json.Unmarshal(m.Content, &blocks) != nil {
			return nil, errf("messages[%d].content: a string or an array of content blocks", i)
		}
		var err error
		if m.Role == "assistant" {
			out, err = anthropicAssistant(out, blocks, i)
		} else {
			out, err = anthropicUser(out, blocks, i)
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func anthropicAssistant(out []chatMsg, blocks []anthropicBlock, i int) ([]chatMsg, error) {
	var text strings.Builder
	msg := chatMsg{Role: "assistant"}
	for j, b := range blocks {
		switch b.Type {
		case "text":
			text.WriteString(b.Text)
		case "tool_use":
			if b.ID == "" || b.Name == "" {
				return nil, errf("messages[%d].content[%d]: tool_use needs id and name", i, j)
			}
			input := b.Input
			if isNull(input) {
				input = json.RawMessage("{}")
			}
			var tc toolCall
			tc.ID, tc.Type, tc.Function.Name, tc.Function.Arguments = b.ID, "function", b.Name, string(input)
			msg.ToolCalls = append(msg.ToolCalls, tc)
		case "thinking", "redacted_thinking": // the node's model did not produce them; dropped
		default:
			return nil, errf("messages[%d].content[%d].type: %q is not supported in assistant messages (text, tool_use)", i, j, trunc(b.Type))
		}
	}
	if text.Len() > 0 || len(msg.ToolCalls) == 0 {
		msg.Content = text.String()
	} // else content null: an assistant turn of tool calls only
	return append(out, msg), nil
}

// anthropicUser turns a user turn into chat messages: first one "tool" message per tool_result (they answer the
// previous assistant turn's tool calls), then a user message with the text and images, including the images of
// tool results (OpenAI tool messages carry text only).
func anthropicUser(out []chatMsg, blocks []anthropicBlock, i int) ([]chatMsg, error) {
	var parts []chatPart
	for j, b := range blocks {
		switch b.Type {
		case "text":
			parts = append(parts, chatPart{Type: "text", Text: b.Text})
		case "image":
			p, err := anthropicImagePart(b.Source)
			if err != nil {
				return nil, errf("messages[%d].content[%d]: %v", i, j, err)
			}
			parts = append(parts, p)
		case "tool_result":
			if b.ToolUseID == "" {
				return nil, errf("messages[%d].content[%d]: tool_result needs tool_use_id", i, j)
			}
			text, imgs, err := toolResultContent(b.Content)
			if err != nil {
				return nil, errf("messages[%d].content[%d].content: %v", i, j, err)
			}
			if b.IsError {
				text = "Error: " + text
			}
			out = append(out, chatMsg{Role: "tool", ToolCallID: b.ToolUseID, Content: text})
			if len(imgs) > 0 {
				parts = append(parts, chatPart{Type: "text", Text: "Images returned by tool call " + b.ToolUseID + ":"})
				parts = append(parts, imgs...)
			}
		default:
			return nil, errf("messages[%d].content[%d].type: %q is not supported (text, image, tool_result)", i, j, trunc(b.Type))
		}
	}
	if len(parts) > 0 || len(blocks) == 0 {
		out = append(out, chatMsg{Role: "user", Content: userContent(parts)})
	}
	return out, nil
}

func toolResultContent(raw json.RawMessage) (string, []chatPart, error) {
	if isNull(raw) {
		return "", nil, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil, nil
	}
	var blocks []anthropicBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return "", nil, fmt.Errorf("a string or an array of text and image blocks")
	}
	var texts []string
	var imgs []chatPart
	for k, b := range blocks {
		switch b.Type {
		case "text":
			texts = append(texts, b.Text)
		case "image":
			p, err := anthropicImagePart(b.Source)
			if err != nil {
				return "", nil, fmt.Errorf("[%d]: %v", k, err)
			}
			imgs = append(imgs, p)
		default:
			return "", nil, fmt.Errorf("[%d].type: %q is not supported (text, image)", k, trunc(b.Type))
		}
	}
	return strings.Join(texts, "\n"), imgs, nil
}

func anthropicImagePart(src *anthropicImage) (chatPart, error) {
	if src == nil {
		return chatPart{}, fmt.Errorf("image needs a source")
	}
	switch src.Type {
	case "base64":
		if !strings.HasPrefix(src.MediaType, "image/") || src.Data == "" {
			return chatPart{}, fmt.Errorf("image source needs media_type image/… and base64 data")
		}
		return chatPart{Type: "image_url", ImageURL: &imageURL{URL: "data:" + src.MediaType + ";base64," + src.Data}}, nil
	case "url":
		return chatPart{}, fmt.Errorf("remote image URLs are not fetched; send the image as a base64 source")
	default:
		return chatPart{}, fmt.Errorf("image source type %q is not supported (base64)", trunc(src.Type))
	}
}

func anthropicTools(raw json.RawMessage) ([]chatTool, error) {
	var tools []struct {
		Type        string          `json:"type"`
		Name        string          `json:"name"`
		Description string          `json:"description"`
		InputSchema json.RawMessage `json:"input_schema"`
	}
	if json.Unmarshal(raw, &tools) != nil {
		return nil, errf("tools: an array of {name, description, input_schema}")
	}
	out := make([]chatTool, 0, len(tools))
	for i, t := range tools {
		if t.Type != "" && t.Type != "custom" {
			return nil, errf("tools[%d]: server tool %q is not supported on node models; only custom tools (name, input_schema)", i, trunc(t.Type))
		}
		if t.Name == "" {
			return nil, errf("tools[%d].name: required", i)
		}
		schema := t.InputSchema
		if isNull(schema) {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out = append(out, chatTool{Type: "function", Function: chatFunction{Name: t.Name, Description: t.Description, Parameters: schema}})
	}
	return out, nil
}

func anthropicToolChoice(raw json.RawMessage, out map[string]any) error {
	var tc struct {
		Type                   string `json:"type"`
		Name                   string `json:"name"`
		DisableParallelToolUse bool   `json:"disable_parallel_tool_use"`
	}
	if json.Unmarshal(raw, &tc) != nil {
		return errf("tool_choice: {type: auto | any | tool | none}")
	}
	switch tc.Type {
	case "auto":
		out["tool_choice"] = "auto"
	case "any":
		out["tool_choice"] = "required"
	case "none":
		out["tool_choice"] = "none"
	case "tool":
		if tc.Name == "" {
			return errf("tool_choice.name: required for type tool")
		}
		out["tool_choice"] = map[string]any{"type": "function", "function": map[string]string{"name": tc.Name}}
	default:
		return errf("tool_choice.type: auto, any, tool or none")
	}
	if tc.DisableParallelToolUse {
		out["parallel_tool_calls"] = false
	}
	return nil
}

func trunc(s string) string {
	if len(s) > 32 {
		return s[:32] + "…"
	}
	return s
}

// StopReason maps a chat finish_reason to Anthropic's stop_reason; stopSeq is the matched stop word when the node
// said which (llama.cpp's OpenAI answers do not, so "stop" is end_turn).
func StopReason(finish, stopSeq string) string {
	switch finish {
	case "length":
		return "max_tokens"
	case "tool_calls", "function_call":
		return "tool_use"
	case "content_filter":
		return "refusal"
	}
	if stopSeq != "" {
		return "stop_sequence"
	}
	return "end_turn"
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ToAnthropic turns a node's chat.completion into an Anthropic message object. id is the message id ("msg_…"),
// u the usage to report.
func ToAnthropic(chatCompletion []byte, id, model string, u Usage) ([]byte, error) {
	c, err := parseCompletion(chatCompletion)
	if err != nil {
		return nil, err
	}
	content := []any{}
	finish, stopSeq := "", ""
	if len(c.Choices) > 0 {
		ch := c.Choices[0]
		finish, stopSeq = ch.FinishReason, ch.StopSequence
		text := contentText(ch.Message.Content)
		if text == "" {
			text = ch.Message.Refusal
		}
		if text != "" {
			content = append(content, map[string]any{"type": "text", "text": text})
		}
		for k, tc := range ch.Message.ToolCalls {
			content = append(content, map[string]any{"type": "tool_use", "id": toolUseID(tc.ID, id, k),
				"name": tc.Function.Name, "input": argsObject(tc.Function.Arguments)})
		}
		if len(ch.Message.ToolCalls) > 0 && (finish == "stop" || finish == "") {
			finish = "tool_calls"
		}
	}
	return mustJSON(map[string]any{"id": id, "type": "message", "role": "assistant", "model": model, "content": content,
		"stop_reason": StopReason(finish, stopSeq), "stop_sequence": nullable(stopSeq),
		"usage": map[string]int64{"input_tokens": u.Input, "output_tokens": u.Output}}), nil
}

func toolUseID(given, msgID string, k int) string {
	if given != "" {
		return given
	}
	return fmt.Sprintf("toolu_%s_%d", strings.TrimPrefix(msgID, "msg_"), k)
}

// AnthropicStream turns chat.completion.chunk events into Anthropic Messages streaming events: message_start and
// ping, then per content block content_block_start, content_block_delta (text_delta, or input_json_delta for a
// tool_use) and content_block_stop, and at the end message_delta (stop_reason, usage) and message_stop.
type AnthropicStream struct {
	id, model string
	input     int64 // the prompt estimate for message_start (the real count comes in message_delta)
	emit      Emit
	started   bool
	open      bool   // a content block is open
	kind      string // "text" or "tool_use"
	tools     bool   // a tool_use block was opened, perhaps with text after it
	tool      int    // the open tool_use block's chat tool_calls index
	blocks    int    // content blocks started so far
	finish    string
	stopSeq   string
	ended     bool
}

// NewAnthropicStream starts a translator; inputEstimate is the prompt size reported in message_start.
func NewAnthropicStream(id, model string, inputEstimate int64, emit Emit) *AnthropicStream {
	return &AnthropicStream{id: id, model: model, input: inputEstimate, emit: emit}
}

func (s *AnthropicStream) send(event string, v map[string]any) error {
	v["type"] = event
	return s.emit(event, mustJSON(v))
}

func (s *AnthropicStream) start() error {
	if s.started {
		return nil
	}
	s.started = true
	msg := map[string]any{"id": s.id, "type": "message", "role": "assistant", "model": s.model, "content": []any{},
		"stop_reason": nil, "stop_sequence": nil, "usage": map[string]int64{"input_tokens": s.input, "output_tokens": 0}}
	if err := s.send("message_start", map[string]any{"message": msg}); err != nil {
		return err
	}
	return s.send("ping", map[string]any{})
}

func (s *AnthropicStream) closeBlock() error {
	if !s.open {
		return nil
	}
	s.open = false
	return s.send("content_block_stop", map[string]any{"index": s.blocks - 1})
}

func (s *AnthropicStream) openBlock(kind string, block map[string]any) error {
	if err := s.closeBlock(); err != nil {
		return err
	}
	s.open, s.kind, s.tools = true, kind, s.tools || kind == "tool_use"
	s.blocks++
	return s.send("content_block_start", map[string]any{"index": s.blocks - 1, "content_block": block})
}

// Chunk translates one chat.completion.chunk (JSON). Chunks that are not JSON are ignored.
func (s *AnthropicStream) Chunk(b []byte) error {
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
			if !s.open || s.kind != "text" {
				if err := s.openBlock("text", map[string]any{"type": "text", "text": ""}); err != nil {
					return err
				}
			}
			if err := s.send("content_block_delta", map[string]any{"index": s.blocks - 1,
				"delta": map[string]any{"type": "text_delta", "text": text}}); err != nil {
				return err
			}
		}
		for k, tc := range ch.Delta.ToolCalls {
			idx := k
			if tc.Index != nil {
				idx = *tc.Index
			}
			if !s.open || s.kind != "tool_use" || s.tool != idx {
				if err := s.openBlock("tool_use", map[string]any{"type": "tool_use", "id": toolUseID(tc.ID, s.id, idx),
					"name": tc.Function.Name, "input": map[string]any{}}); err != nil {
					return err
				}
				s.tool = idx
			}
			if tc.Function.Arguments != "" {
				if err := s.send("content_block_delta", map[string]any{"index": s.blocks - 1,
					"delta": map[string]any{"type": "input_json_delta", "partial_json": tc.Function.Arguments}}); err != nil {
					return err
				}
			}
		}
		if ch.FinishReason != nil && *ch.FinishReason != "" {
			s.finish = *ch.FinishReason
		}
		if ch.StopSequence != "" {
			s.stopSeq = ch.StopSequence
		}
	}
	return nil
}

// End closes the stream after the last chunk: message_delta with the stop reason and usage, then message_stop.
func (s *AnthropicStream) End(u Usage) error {
	if s.ended {
		return nil
	}
	s.ended = true
	if err := s.start(); err != nil {
		return err
	}
	if s.tools && (s.finish == "stop" || s.finish == "") {
		s.finish = "tool_calls"
	}
	if err := s.closeBlock(); err != nil {
		return err
	}
	if err := s.send("message_delta", map[string]any{"delta": map[string]any{"stop_reason": StopReason(s.finish, s.stopSeq),
		"stop_sequence": nullable(s.stopSeq)}, "usage": map[string]int64{"input_tokens": u.Input, "output_tokens": u.Output}}); err != nil {
		return err
	}
	return s.send("message_stop", map[string]any{})
}

// Fail ends the stream with an error event; errJSON is the Anthropic error object
// ({"type":"error","error":{…}}).
func (s *AnthropicStream) Fail(errJSON []byte) error {
	if s.ended {
		return nil
	}
	s.ended = true
	return s.emit("error", errJSON)
}
