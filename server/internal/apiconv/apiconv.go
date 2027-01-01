// SPDX-License-Identifier: Apache-2.0

// Package apiconv translates the Anthropic Messages API and the OpenAI Responses API to and from OpenAI chat
// completions, the one format node chat models speak (docs/LLM.md, docs/NODE_PROTOCOL.md). It is pure: no I/O, no
// hub state. The hub turns a client request into a chat completion request (FromAnthropic, FromResponses), runs it
// on a node like any /openai/v1/chat/completions request, and turns the answer back: a whole chat.completion
// (ToAnthropic, ToResponse) or, for a stream, every chat.completion.chunk as it arrives (AnthropicStream,
// ResponsesStream).
package apiconv

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Error is a request the translator refuses; the hub answers it with 400 and this message.
type Error struct{ msg string }

func (e *Error) Error() string { return e.msg }

func errf(format string, a ...any) error { return &Error{fmt.Sprintf(format, a...)} }

// decodeErr turns a json.Unmarshal failure on a client body into an *Error that names at most the JSON field with
// the wrong type: encoding/json's own text names Go packages, structs and types, which must not reach a client.
func decodeErr(err error) error {
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) && te.Field != "" {
		return errf("%s: wrong type", te.Field)
	}
	return errf("body must be a JSON object")
}

// Usage is a run's token count. Estimated: the hub's estimate, because the node reported none.
type Usage struct {
	Input, Output int64
	Estimated     bool
}

// counts is the usage object both APIs begin with; an estimate says so ("estimated": true, an extension).
func (u Usage) counts() map[string]any {
	m := map[string]any{"input_tokens": u.Input, "output_tokens": u.Output}
	if u.Estimated {
		m["estimated"] = true
	}
	return m
}

// Emit sends one server-sent event: its name and its JSON data.
type Emit func(event string, data []byte) error

// Limits on what a translated request may hold (the hub checks the translated chat request again: images, tools).
const (
	MaxMessages = 4096
	MaxStops    = 16
)

// chat message, as sent to the node
type chatMsg struct {
	Role       string     `json:"role"`
	Content    any        `json:"content"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type toolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type chatPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
}

type imageURL struct {
	URL string `json:"url"`
}

type chatTool struct {
	Type     string       `json:"type"`
	Function chatFunction `json:"function"`
}

type chatFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      json.RawMessage `json:"strict,omitempty"`
}

// userContent is a user message's content: a plain string when it is text only, else content parts.
func userContent(parts []chatPart) any {
	if len(parts) == 1 && parts[0].Type == "text" {
		return parts[0].Text
	}
	if len(parts) == 0 {
		return ""
	}
	return parts
}

// completion is the part of a node's chat.completion the translators read.
type completion struct {
	ID      string `json:"id"`
	Created int64  `json:"created"`
	Choices []struct {
		Message struct {
			Content   json.RawMessage `json:"content"`
			Refusal   string          `json:"refusal"`
			ToolCalls []toolCall      `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
		StopSequence string `json:"stop_sequence"` // not OpenAI: a node that knows which stop word matched
	} `json:"choices"`
}

func parseCompletion(b []byte) (completion, error) {
	var c completion
	if err := json.Unmarshal(b, &c); err != nil {
		return c, err
	}
	return c, nil
}

// contentText is a chat message's content as text: a string, or the text of its parts.
func contentText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &parts)
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(p.Text)
	}
	return b.String()
}

// chunk is the part of a chat.completion.chunk the stream translators read.
type chunk struct {
	Choices []struct {
		Delta struct {
			Content   *string `json:"content"`
			Refusal   *string `json:"refusal"`
			ToolCalls []struct {
				Index    *int   `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
		StopSequence string  `json:"stop_sequence"`
	} `json:"choices"`
}

// isNull reports whether raw is absent or JSON null.
func isNull(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) == 0 || string(t) == "null"
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// argsObject is a tool call's arguments as a JSON object (Anthropic's tool_use input must be one).
func argsObject(args string) json.RawMessage {
	t := strings.TrimSpace(args)
	if t == "" {
		return json.RawMessage("{}")
	}
	if t[0] == '{' && json.Valid([]byte(t)) {
		var b bytes.Buffer
		if json.Compact(&b, []byte(t)) == nil {
			return b.Bytes()
		}
	}
	return mustJSON(map[string]string{"raw": args}) // not an object: kept, so nothing the model produced is lost
}
