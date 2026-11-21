// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"net/http"
	"time"

	"kinherd.dev/hub/server/internal/apiconv"
	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/jsonobj"
)

// responses is POST /openai/v1/responses, the OpenAI Responses API for chat models on nodes, stateless: nothing is
// stored (store is treated as false), so previous_response_id and GET /responses/{id} are not served. The request
// is translated to a chat completion (apiconv) and run like /openai/v1/chat/completions (runNodeChat).
func (s *Server) responses(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	body, ok := readBody(w, r, s.maxBody(), apierr.WriteOpenAI)
	if !ok {
		return
	}
	req, err := apiconv.FromResponses(body)
	if err != nil {
		apierr.WriteOpenAI(w, apierr.BadRequest, err.Error())
		return
	}
	mo, ok := s.nodeChatModel(w, r, p, req.Model, "Responses API", apierr.WriteOpenAI)
	if !ok {
		return
	}
	o, err := jsonobj.Parse(req.Chat)
	if err != nil {
		apierr.WriteOpenAI(w, apierr.Internal, "translation failed")
		return
	}
	s.runNodeChat(w, r, p, o, req.Model, mo, req.Stream, &responsesChat{id: "resp_" + info(r).id, model: req.Model,
		created: time.Now().Unix(), echo: req.Echo})
}

// responsesChat answers a node chat run as the OpenAI Responses API.
type responsesChat struct {
	id, model string
	created   int64
	echo      map[string]json.RawMessage
	st        *apiconv.ResponsesStream
}

func (x *responsesChat) fail(w http.ResponseWriter, c apierr.Code, msg string) {
	apierr.WriteOpenAI(w, c, msg)
}

func (x *responsesChat) complete(w http.ResponseWriter, completion *jsonobj.Object, u apiconv.Usage) {
	cb, _ := completion.MarshalJSON()
	b, err := apiconv.ToResponse(cb, x.id, x.model, x.created, x.echo, u)
	if err != nil {
		apierr.WriteOpenAI(w, apierr.PeerUnavailable, "the node's answer could not be read")
		return
	}
	writeRawJSON(w, b)
}

func (x *responsesChat) stream(out *sse) *apiconv.ResponsesStream {
	if x.st == nil {
		x.st = apiconv.NewResponsesStream(x.id, x.model, x.created, x.echo, out.named)
	}
	return x.st
}

func (x *responsesChat) chunk(out *sse, b []byte) error { return x.stream(out).Chunk(b) }

func (x *responsesChat) end(out *sse, _ *jsonobj.Object, u apiconv.Usage) error {
	return x.stream(out).End(u)
}

func (x *responsesChat) streamFail(out *sse, c apierr.Code, msg string) {
	_ = x.stream(out).Fail(c.Name, msg)
}
