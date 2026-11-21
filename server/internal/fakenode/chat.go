// SPDX-License-Identifier: Apache-2.0

package fakenode

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/protocol"
)

// ChatModel is a stub chat model (task "chat").
func ChatModel(id string) protocol.Model {
	return protocol.Model{ID: id, Version: "1", Task: protocol.TaskChat, Backend: "stub-llm", State: "loaded"}
}

// ChatReply is what the stub chat model answers to a request whose last user message has text and the given
// number of images: "echo: <text>" plus " [image <mime>]" per image.
func ChatReply(text string, images []string) string {
	r := "echo: " + text
	for _, m := range images {
		r += " [image " + m + "]"
	}
	return r
}

// chatRequest is the part of an OpenAI chat completion request the stub reads.
type chatRequest struct {
	Model    string `json:"model"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	Tools []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tools"`
}

// ToolArgs are the arguments of the stub's tool call: a request with tools whose last message is the user's
// calls the first tool with {"q": <that text>} (finish_reason "tool_calls"), like llama-server with --jinja.
func ToolArgs(text string) string {
	b, _ := json.Marshal(map[string]string{"q": text})
	return string(b)
}

// words counts whitespace-separated words: the stub's "tokens".
func words(s string) int64 { return int64(len(strings.Fields(s))) }

// chat answers one chat run: chunks first when the hub asked for a stream (and this node announced
// protocol.FeatureChatStream), then the result with an OpenAI chat.completion body and the token usage.
func (o *Options) chat(run protocol.Run, model *protocol.Model, send func(any) error) (protocol.Result, bool) {
	body, err := base64.StdEncoding.DecodeString(run.BodyB64)
	if err != nil || len(body) == 0 {
		return protocol.Result{Status: 400, Body: errorBody("bad_request", "body is not valid base64")}, true
	}
	var req chatRequest
	if !strings.HasPrefix(run.ContentType, "application/json") || json.Unmarshal(body, &req) != nil || len(req.Messages) == 0 {
		return protocol.Result{Status: 400, Body: errorBody("bad_request", "a chat run needs an OpenAI chat request with messages")}, true
	}
	var prompt int64
	var last string
	var images []string
	for _, m := range req.Messages {
		text, imgs := messageContent(m.Content)
		prompt += words(text) + int64(len(imgs))*10 // an image "costs" 10 tokens
		if m.Role == "user" || m.Role == "tool" {
			last, images = text, imgs
		}
	}
	reply := ChatReply(last, images)
	parts := strings.Fields(reply)
	usage := &protocol.Usage{InputTokens: prompt, OutputTokens: int64(len(parts))}
	id := "chatcmpl-" + run.ID
	created := time.Now().Unix()
	if len(req.Tools) > 0 && req.Messages[len(req.Messages)-1].Role == "user" {
		return o.toolCall(run, model, send, req.Tools[0].Function.Name, ToolArgs(last), id, created, prompt), true
	}
	if run.Stream && o.hasFeature(protocol.FeatureChatStream) {
		for i, w := range parts {
			if _, stop := o.canceled.Load(run.ID); stop && o.hasFeature(protocol.FeatureCancel) {
				// stopped: report the tokens spent so far, as a real node would
				return protocol.Result{Status: 499, Body: errorBody("canceled", "stopped by the hub"),
					Usage: &protocol.Usage{InputTokens: prompt, OutputTokens: int64(i)}}, true
			}
			if o.ChatDropAfter > 0 && i == o.ChatDropAfter {
				o.drop() // simulate the node going away mid-stream
				return protocol.Result{}, false
			}
			if i > 0 {
				w = " " + w
			}
			delta := map[string]any{"content": w}
			if i == 0 {
				delta["role"] = "assistant"
			}
			c, _ := json.Marshal(map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": model.ID,
				"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": nil}}})
			if send(protocol.Chunk{Type: protocol.TypeChunk, ID: run.ID, Data: c}) != nil {
				return protocol.Result{}, false
			}
			if o.ChatChunkDelay > 0 {
				time.Sleep(o.ChatChunkDelay)
			}
		}
		c, _ := json.Marshal(map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": model.ID,
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}})
		if send(protocol.Chunk{Type: protocol.TypeChunk, ID: run.ID, Data: c}) != nil {
			return protocol.Result{}, false
		}
	} else if o.Latency > 0 {
		time.Sleep(o.Latency)
	}
	b, _ := json.Marshal(map[string]any{"id": id, "object": "chat.completion", "created": created, "model": model.ID,
		"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": reply}, "finish_reason": "stop"}},
		"usage":   map[string]int64{"prompt_tokens": usage.InputTokens, "completion_tokens": usage.OutputTokens, "total_tokens": usage.Total()}})
	return protocol.Result{Status: 200, Body: b, Usage: usage}, true
}

// messageContent is the text of an OpenAI message content (a string or an array of parts) and the MIME types of
// its inline images.
func (o *Options) toolCall(run protocol.Run, model *protocol.Model, send func(any) error, name, args, id string, created, prompt int64) protocol.Result {
	usage := &protocol.Usage{InputTokens: prompt, OutputTokens: 5}
	if run.Stream && o.hasFeature(protocol.FeatureChatStream) {
		half := len(args) / 2
		for _, d := range []map[string]any{
			{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"index": 0, "id": "call_1", "type": "function", "function": map[string]string{"name": name, "arguments": ""}}}},
			{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]string{"arguments": args[:half]}}}},
			{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]string{"arguments": args[half:]}}}},
		} {
			c, _ := json.Marshal(map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": model.ID,
				"choices": []map[string]any{{"index": 0, "delta": d, "finish_reason": nil}}})
			_ = send(protocol.Chunk{Type: protocol.TypeChunk, ID: run.ID, Data: c})
		}
		c, _ := json.Marshal(map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": model.ID,
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}})
		_ = send(protocol.Chunk{Type: protocol.TypeChunk, ID: run.ID, Data: c})
	}
	b, _ := json.Marshal(map[string]any{"id": id, "object": "chat.completion", "created": created, "model": model.ID,
		"choices": []map[string]any{{"index": 0, "finish_reason": "tool_calls", "message": map[string]any{"role": "assistant", "content": nil,
			"tool_calls": []any{map[string]any{"id": "call_1", "type": "function", "function": map[string]string{"name": name, "arguments": args}}}}}},
		"usage": map[string]int64{"prompt_tokens": usage.InputTokens, "completion_tokens": usage.OutputTokens, "total_tokens": usage.Total()}})
	return protocol.Result{Status: 200, Body: b, Usage: usage}
}

func messageContent(raw json.RawMessage) (string, []string) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil
	}
	var parts []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return "", nil
	}
	var text []string
	var images []string
	for _, p := range parts {
		switch p.Type {
		case "text":
			text = append(text, p.Text)
		case "image_url":
			mime, _, _ := strings.Cut(strings.TrimPrefix(p.ImageURL.URL, "data:"), ";")
			images = append(images, mime)
		}
	}
	return strings.Join(text, " "), images
}

func (o *Options) hasFeature(f string) bool {
	for _, x := range o.Features {
		if x == f {
			return true
		}
	}
	return false
}
