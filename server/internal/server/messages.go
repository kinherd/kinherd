// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/apiconv"
	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/jsonobj"
	"kinherd.dev/hub/server/internal/protocol"
)

// messagesAPI serves the Anthropic-compatible Messages API (/anthropic/v1/…) for chat models on nodes: Anthropic
// SDKs and other Messages API clients with ANTHROPIC_BASE_URL=<hub>/anthropic. Requests are translated to OpenAI chat completions
// (apiconv) and run exactly like /openai/v1/chat/completions (runNodeChat): same checks, limits and accounting.
func (s *Server) messagesAPI(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	path := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/anthropic/v1"), "/")
	switch {
	case path == "/messages" || path == "/messages/count_tokens":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			apierr.WriteAnthropic(w, apierr.MethodNotAllowed, "use POST")
			return
		}
		s.messages(w, r, p, path == "/messages/count_tokens")
	case path == "/models" || strings.HasPrefix(path, "/models/"):
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			apierr.WriteAnthropic(w, apierr.MethodNotAllowed, "use GET")
			return
		}
		id := strings.TrimPrefix(strings.TrimPrefix(path, "/models"), "/")
		l := s.anthropicModels(p, id)
		if id == "" {
			first, last := any(nil), any(nil)
			if len(l) > 0 {
				first, last = l[0]["id"], l[len(l)-1]["id"]
			}
			writeJSON(w, 200, map[string]any{"data": l, "has_more": false, "first_id": first, "last_id": last})
			return
		}
		if len(l) == 1 {
			writeJSON(w, 200, l[0])
			return
		}
		apierr.WriteAnthropic(w, apierr.ModelNotFound, fmt.Sprintf("the model %q does not exist or this key may not use it", trunc(id, 64)))
	default:
		apierr.WriteAnthropic(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
	}
}

// anthropicModels lists the node chat models the key may use, in the Messages API models list shape.
func (s *Server) anthropicModels(p *auth.Principal, only string) []map[string]any {
	out := []map[string]any{}
	created := s.started.UTC().Format(time.RFC3339)
	for _, e := range s.nodes.Catalog() {
		id := e.Model.ID
		if e.Model.Task == protocol.TaskChat && p.Allows(id) && (only == "" || only == id) && s.visibleTo(p, id) {
			out = append(out, map[string]any{"type": "model", "id": id, "display_name": id, "created_at": created})
		}
	}
	return out
}

// nodeChatModel finds the node chat model a translated request names, or answers the error itself.
func (s *Server) nodeChatModel(w http.ResponseWriter, r *http.Request, p *auth.Principal, model, api string,
	fail func(http.ResponseWriter, apierr.Code, string)) (protocol.Model, bool) {
	info(r).model = trunc(model, 64)
	if p.Allows(model) {
		if mo, _, ok := s.visibleModel(p, model); ok {
			return mo, true
		}
	}
	fail(w, apierr.ModelNotFound, fmt.Sprintf("no node offers the chat model %q to this key (the %s serves chat models on this hub's nodes; cloud provider aliases only on /openai/v1/chat/completions)", trunc(model, 64), api))
	return protocol.Model{}, false
}

// messages is POST /anthropic/v1/messages and, with count, /anthropic/v1/messages/count_tokens (an estimate: about
// 4 characters per token and 256 per image, as the hub's own chat estimate; nothing runs on a node).
func (s *Server) messages(w http.ResponseWriter, r *http.Request, p *auth.Principal, count bool) {
	body, ok := readBody(w, r, s.maxBody(), apierr.WriteAnthropic)
	if !ok {
		return
	}
	req, err := apiconv.FromAnthropic(body, !count)
	if err != nil {
		apierr.WriteAnthropic(w, apierr.BadRequest, err.Error())
		return
	}
	mo, ok := s.nodeChatModel(w, r, p, req.Model, "Anthropic API", apierr.WriteAnthropic)
	if !ok {
		return
	}
	o, err := jsonobj.Parse(req.Chat)
	if err != nil {
		apierr.WriteAnthropic(w, apierr.Internal, "translation failed")
		return
	}
	prompt := newChatEstimate(o, 0).prompt
	if count {
		if mo.Task != protocol.TaskChat {
			apierr.WriteAnthropic(w, apierr.BadRequest, fmt.Sprintf("model %s is a %s model, not a chat model", mo.ID, mo.Task))
			return
		}
		if err := checkChatMessages(o.Raw("messages")); err != nil {
			apierr.WriteAnthropic(w, apierr.BadRequest, err.Error())
			return
		}
		if err := checkChatTools(o.Raw("tools")); err != nil {
			apierr.WriteAnthropic(w, apierr.BadRequest, err.Error())
			return
		}
		if ri := info(r); p.Local && !ri.lan { // a local key is never served through the public URL, estimates included
			code, msg := notLocal(ri, clientNotLANMsg, missingClientLAN)
			writePathHeaders(w, ri)
			apierr.WriteAnthropic(w, *code, msg)
			return
		}
		writeJSON(w, 200, map[string]int64{"input_tokens": prompt})
		return
	}
	s.runNodeChat(w, r, p, o, req.Model, mo, req.Stream, &anthropicChat{id: "msg_" + info(r).id, model: req.Model, prompt: prompt})
}

// anthropicChat answers a node chat run as the Anthropic Messages API.
type anthropicChat struct {
	id, model string
	prompt    int64 // the estimate message_start reports
	st        *apiconv.AnthropicStream
}

func (a *anthropicChat) fail(w http.ResponseWriter, c apierr.Code, msg string) {
	apierr.WriteAnthropic(w, c, msg)
}

func (a *anthropicChat) complete(w http.ResponseWriter, completion *jsonobj.Object, u apiconv.Usage) {
	cb, _ := completion.MarshalJSON()
	b, err := apiconv.ToAnthropic(cb, a.id, a.model, u)
	if err != nil {
		apierr.WriteAnthropic(w, apierr.PeerUnavailable, "the node's answer could not be read")
		return
	}
	writeRawJSON(w, b)
}

func (a *anthropicChat) stream(out *sse) *apiconv.AnthropicStream {
	if a.st == nil {
		a.st = apiconv.NewAnthropicStream(a.id, a.model, a.prompt, out.named)
	}
	return a.st
}

func (a *anthropicChat) chunk(out *sse, b []byte) error { return a.stream(out).Chunk(b) }

func (a *anthropicChat) end(out *sse, _ *jsonobj.Object, u apiconv.Usage) error {
	return a.stream(out).End(u)
}

func (a *anthropicChat) streamFail(out *sse, c apierr.Code, msg string) {
	_ = a.stream(out).Fail(apierr.AnthropicJSON(c, msg))
}

func writeRawJSON(w http.ResponseWriter, b []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", fmt.Sprint(len(b)))
	w.WriteHeader(200)
	_, _ = w.Write(b)
}
