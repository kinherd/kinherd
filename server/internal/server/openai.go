// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/jsonobj"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// MaxEmbeddingInputs bounds one /embeddings request.
const MaxEmbeddingInputs = 64

// embeddingsAtOnce is how many inputs of one request run at the same time.
const embeddingsAtOnce = 4

func (s *Server) openAI(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	path := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/openai/v1"), "/")
	switch {
	case path == "/models":
		if r.Method != http.MethodGet {
			notAllowed(w, "GET", true)
			return
		}
		writeJSON(w, 200, map[string]any{"object": "list", "data": s.openAIModels(p, "")})
	case strings.HasPrefix(path, "/models/"):
		if r.Method != http.MethodGet {
			notAllowed(w, "GET", true)
			return
		}
		id := strings.TrimPrefix(path, "/models/")
		if l := s.openAIModels(p, id); len(l) == 1 {
			writeJSON(w, 200, l[0])
			return
		}
		apierr.WriteOpenAI(w, apierr.ModelNotFound, fmt.Sprintf("the model %q does not exist or this key may not use it", trunc(id, 64)))
	case path == "/embeddings":
		if r.Method != http.MethodPost {
			notAllowed(w, "POST", true)
			return
		}
		s.embeddings(w, r, p)
	case path == "/chat/completions":
		if r.Method != http.MethodPost {
			notAllowed(w, "POST", true)
			return
		}
		s.chat(w, r, p)
	case path == "/responses":
		if r.Method != http.MethodPost {
			notAllowed(w, "POST", true)
			return
		}
		s.responses(w, r, p) // responses.go
	case strings.HasPrefix(path, "/responses/"):
		apierr.WriteOpenAI(w, apierr.NotFound, "responses are not stored on this hub (stateless: store is always false)")
	default:
		apierr.WriteOpenAI(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
	}
}

type openAIModel struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
	Task    string `json:"task,omitempty"` // extension: image-embedding, text-embedding, image-classification, chat
}

// openAIModels lists node models and configured chat aliases the key may use (only id when id != "").
func (s *Server) openAIModels(p *auth.Principal, only string) []openAIModel {
	out := []openAIModel{}
	created := s.started.Unix()
	for _, e := range s.nodes.Catalog() {
		if p.Allows(e.Model.ID) && (only == "" || only == e.Model.ID) && s.visibleTo(p, e.Model.ID) {
			out = append(out, openAIModel{ID: e.Model.ID, Object: "model", Created: created, OwnedBy: "aigateway", Task: e.Model.Task})
		}
	}
	for alias, a := range s.cfg.OpenAI.Models {
		if p.Allows(alias) && (only == "" || only == alias) && s.providerAllowed(p, s.cfg.Provider(a.Provider)) {
			out = append(out, openAIModel{ID: alias, Object: "model", Created: created, OwnedBy: a.Provider, Task: "chat"})
		}
	}
	return out
}

type embInput struct {
	text  string
	image []byte
	mime  string
}

// parseEmbeddingInput accepts: a string; an array of strings; an array of {"type":"image_url","image_url":{"url":…}}
// or {"type":"image_url","image_url":"…"} or {"type":"text","text":…} objects. Strings that are data:image/… URLs
// are images. Token arrays are rejected (no tokenizer here).
func parseEmbeddingInput(raw json.RawMessage) ([]embInput, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil, fmt.Errorf("input: required")
	}
	var items []json.RawMessage
	if raw[0] == '[' {
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, fmt.Errorf("input: %v", err)
		}
	} else {
		items = []json.RawMessage{raw}
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("input: must not be empty")
	}
	if len(items) > MaxEmbeddingInputs {
		return nil, fmt.Errorf("input: at most %d items per request", MaxEmbeddingInputs)
	}
	out := make([]embInput, 0, len(items))
	for i, it := range items {
		it = bytes.TrimSpace(it)
		var in embInput
		var err error
		switch {
		case len(it) > 0 && it[0] == '"':
			var s string
			_ = json.Unmarshal(it, &s)
			if strings.HasPrefix(s, "data:") {
				in, err = parseDataURL(s)
			} else {
				in = embInput{text: s}
			}
		case len(it) > 0 && it[0] == '{':
			var o struct {
				Type     string          `json:"type"`
				Text     string          `json:"text"`
				ImageURL json.RawMessage `json:"image_url"`
			}
			if json.Unmarshal(it, &o) != nil {
				return nil, fmt.Errorf("input[%d]: bad object", i)
			}
			switch o.Type {
			case "text":
				in = embInput{text: o.Text}
			case "image_url", "":
				var url string
				var obj struct {
					URL string `json:"url"`
				}
				if json.Unmarshal(o.ImageURL, &url) != nil {
					if json.Unmarshal(o.ImageURL, &obj) != nil {
						return nil, fmt.Errorf("input[%d].image_url: a data URL string or {\"url\":…}", i)
					}
					url = obj.URL
				}
				in, err = parseDataURL(url)
			default:
				return nil, fmt.Errorf("input[%d].type: \"image_url\" or \"text\"", i)
			}
		default:
			return nil, fmt.Errorf("input[%d]: token arrays are not supported; send text or images", i)
		}
		if err != nil {
			return nil, fmt.Errorf("input[%d]: %v", i, err)
		}
		if in.image == nil && in.text == "" {
			return nil, fmt.Errorf("input[%d]: empty", i)
		}
		out = append(out, in)
	}
	return out, nil
}

func parseDataURL(u string) (embInput, error) {
	if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		return embInput{}, fmt.Errorf("remote image URLs are not fetched; send the image inline as a data:image/…;base64 URL")
	}
	if !strings.HasPrefix(u, "data:") {
		return embInput{}, fmt.Errorf("image_url must be a data: URL")
	}
	meta, data, ok := strings.Cut(u[5:], ",")
	if !ok || !strings.HasSuffix(meta, ";base64") {
		return embInput{}, fmt.Errorf("data URL must be base64 (data:image/jpeg;base64,…)")
	}
	b, ok := decodeBase64(data)
	if !ok {
		return embInput{}, fmt.Errorf("data URL: invalid base64")
	}
	mime, ok := imageType(b)
	if !ok {
		return embInput{}, fmt.Errorf("data URL does not contain a JPEG, PNG, WebP, GIF, BMP, HEIF or AVIF image")
	}
	return embInput{image: b, mime: mime}, nil
}

type embReq struct {
	Model          string          `json:"model"`
	Input          json.RawMessage `json:"input"`
	EncodingFormat string          `json:"encoding_format"`
	Dimensions     *int            `json:"dimensions"`
	User           string          `json:"user"`
}

func (s *Server) embeddings(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	ri := info(r)
	body, ok := readBody(w, r, s.maxBody(), apierr.WriteOpenAI)
	if !ok {
		return
	}
	var req embReq
	if err := json.Unmarshal(body, &req); err != nil {
		apierr.WriteOpenAI(w, apierr.BadRequest, "body must be a JSON object: "+err.Error())
		return
	}
	if req.Model == "" {
		apierr.WriteOpenAI(w, apierr.BadRequest, "model: required")
		return
	}
	ri.model = trunc(req.Model, 64)
	if !p.Allows(req.Model) {
		apierr.WriteOpenAI(w, apierr.ModelNotFound, fmt.Sprintf("the model %q does not exist or this key may not use it", trunc(req.Model, 64)))
		return
	}
	if _, isAlias := s.cfg.OpenAI.Models[req.Model]; isAlias && !s.nodes.Has(req.Model) {
		s.proxy(w, r, p, "/embeddings", body)
		return
	}
	if req.EncodingFormat != "" && req.EncodingFormat != "float" && req.EncodingFormat != "base64" {
		apierr.WriteOpenAI(w, apierr.BadRequest, `encoding_format: "float" or "base64"`)
		return
	}
	mo, _, ok := s.visibleModel(p, req.Model)
	if !ok {
		apierr.WriteOpenAI(w, apierr.ModelNotFound, fmt.Sprintf("the model %q does not exist or this key may not use it", trunc(req.Model, 64)))
		return
	}
	if mo.Task != "image-embedding" && mo.Task != "text-embedding" {
		apierr.WriteOpenAI(w, apierr.BadRequest, fmt.Sprintf("model %s is a %s model, not an embedding model", mo.ID, mo.Task))
		return
	}
	inputs, err := parseEmbeddingInput(req.Input)
	if err != nil {
		apierr.WriteOpenAI(w, apierr.BadRequest, err.Error())
		return
	}
	for i, in := range inputs {
		if in.image == nil && mo.Task != "text-embedding" {
			hint := "no node offers a text-embedding model"
			for _, e := range s.nodes.Catalog() {
				if e.Model.Task == "text-embedding" && p.Allows(e.Model.ID) && s.visibleTo(p, e.Model.ID) {
					hint = "use a text-embedding model such as " + e.Model.ID
					break
				}
			}
			apierr.WriteOpenAI(w, apierr.BadRequest, fmt.Sprintf("input[%d] is text, but %s embeds images: send images as "+
				`{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,…"}} or a data URL string (%s)`, i, mo.ID, hint))
			return
		}
		if in.image != nil && mo.Task == "text-embedding" {
			apierr.WriteOpenAI(w, apierr.BadRequest, fmt.Sprintf("input[%d] is an image, but %s embeds text", i, mo.ID))
			return
		}
	}
	type one struct {
		vec   []float64
		f     *apierr.Failure
		in    int64 // tokens the node reported (limits.go)
		total int64
	}
	res := make([]one, len(inputs))
	rounds := (len(inputs) + embeddingsAtOnce - 1) / embeddingsAtOnce
	answerAfter(w, time.Duration(rounds)*s.requestTime())
	var wg sync.WaitGroup
	sem := make(chan struct{}, embeddingsAtOnce)
	var mu sync.Mutex
	for i, in := range inputs {
		wg.Add(1)
		go func(i int, in embInput) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			sub := &reqInfo{principal: ri.principal, id: fmt.Sprintf("%s.%d", ri.id, i), pref: ri.pref, maxPrice: ri.maxPrice, lan: ri.lan}
			data, ct := in.image, in.mime
			if data == nil {
				data, ct = []byte(in.text), "text/plain; charset=utf-8"
			}
			out, f := s.route(r.Context(), sub, req.Model, ct, data)
			if f == nil {
				f = out.failure()
			}
			mu.Lock()
			if sub.node != "" {
				ri.node = sub.node
			}
			ri.path = worsePath(ri.path, sub.path)
			for _, m := range sub.missing {
				if !slices.Contains(ri.missing, m) {
					ri.missing = append(ri.missing, m)
				}
			}
			mu.Unlock()
			res[i] = one{f: f}
			if f == nil {
				var o struct {
					Embedding []float64 `json:"embedding"`
				}
				if !out.obj.Get("output", &o) || len(o.Embedding) == 0 {
					res[i].f = apierr.Fail(apierr.PeerUnavailable, "node answered without output.embedding")
					return
				}
				res[i].vec = o.Embedding
				var u struct{ Input_tokens, Total_tokens int64 }
				if out.obj.Get("usage", &u) {
					res[i].in, res[i].total = u.Input_tokens, u.Total_tokens
				}
			}
		}(i, in)
	}
	wg.Wait()
	ri.inference = true
	ri.bytesIn = int64(len(body))
	writePathHeaders(w, ri) // OpenAI answers carry the path as headers only (the body keeps OpenAI's schema)
	for i, x := range res {
		if x.f != nil {
			x.f.Message = fmt.Sprintf("input[%d]: %s", i, x.f.Message)
			fail(w, ri, x.f, apierr.WriteOpenAI)
			return
		}
		if req.Dimensions != nil && *req.Dimensions != len(x.vec) {
			apierr.WriteOpenAI(w, apierr.BadRequest, fmt.Sprintf("dimensions: %s returns %d-dimensional vectors and cannot be shortened", mo.ID, len(x.vec)))
			return
		}
	}
	data := make([]map[string]any, len(res))
	for i, x := range res {
		var emb any = x.vec
		if req.EncodingFormat == "base64" {
			buf := make([]byte, 4*len(x.vec))
			for j, f := range x.vec {
				binary.LittleEndian.PutUint32(buf[4*j:], math.Float32bits(float32(f)))
			}
			emb = base64.StdEncoding.EncodeToString(buf)
		}
		data[i] = map[string]any{"object": "embedding", "index": i, "embedding": emb}
	}
	var promptTokens, totalTokens int64 // 0 for vision models, whose nodes report no usage
	for _, x := range res {
		promptTokens, totalTokens = promptTokens+x.in, totalTokens+x.total
	}
	writeJSON(w, 200, map[string]any{"object": "list", "data": data, "model": req.Model,
		"usage": map[string]int64{"prompt_tokens": promptTokens, "total_tokens": totalTokens}})
}

// resolveAlias maps a client model name to a provider and its upstream model: a configured alias, or
// "<provider>/<model>".
func (s *Server) resolveAlias(model string) (*config.Provider, string) {
	if a, ok := s.cfg.OpenAI.Models[model]; ok {
		return s.cfg.Provider(a.Provider), a.Model
	}
	if prov, m, ok := strings.Cut(model, "/"); ok && m != "" {
		if pr := s.cfg.Provider(prov); pr != nil {
			return pr, m
		}
	}
	return nil, ""
}

var passHeaders = []string{"Content-Type", "Retry-After", "X-Request-Id", "Openai-Processing-Ms", "Openai-Model", "Openai-Version"}

// proxy forwards body to the provider behind its "model" (rewritten to the upstream name) and streams the answer
// back unchanged, including server-sent events.
func (s *Server) proxy(w http.ResponseWriter, r *http.Request, p *auth.Principal, endpoint string, body []byte) {
	ri := info(r)
	if s.cfg.Hosted { // hosted.go: an upstream provider would read the payload (the API is refused earlier too)
		refuseUnsealed(w, apierr.WriteOpenAI, "upstream providers are off")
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
	ri.model = trunc(model, 64)
	prov, upstreamModel := s.resolveAlias(model)
	if prov == nil || !p.Allows(model) || !s.providerAllowed(p, prov) {
		apierr.WriteOpenAI(w, apierr.ModelNotFound, fmt.Sprintf("the model %q does not exist or this key may not use it", trunc(model, 64)))
		return
	}
	if p.Local { // a cloud provider is never local (local.go)
		fail(w, ri, notLocal(ri, "model "+trunc(model, 64)+" is served by the cloud provider "+prov.Name+", which is never local", missingNoCloud), apierr.WriteOpenAI)
		return
	}
	ri.node = "provider:" + prov.Name
	ri.path = protocol.PathCloudProvider
	writePathHeaders(w, ri)
	o.Set("model", upstreamModel)
	var wantStream bool
	o.Get("stream", &wantStream)
	var so struct {
		IncludeUsage bool `json:"include_usage"`
	}
	o.Get("stream_options", &so)
	if wantStream { // ask for the usage chunk, to count the tokens; it is dropped again unless the client asked too
		o.Set("stream_options", map[string]bool{"include_usage": true})
	}
	out, _ := o.MarshalJSON()
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(prov.TimeoutSec)*time.Second)
	defer cancel()
	var sent atomic.Bool // the provider has the whole request
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(i httptrace.WroteRequestInfo) {
		if i.Err == nil {
			sent.Store(true)
		}
	}})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, prov.BaseURL+endpoint, bytes.NewReader(out))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", r.Header.Get("Accept"))
	if prov.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+prov.APIKey)
	}
	for k, v := range prov.Headers {
		req.Header.Set(k, v)
	}
	rc := http.NewResponseController(w)
	until := time.Now().Add(time.Duration(prov.TimeoutSec+10) * time.Second)
	_ = rc.SetWriteDeadline(until) // the listener's writeSec must not cut an answer the provider has time for
	// What the request counts against the token limits, once, whether it is streamed or not, when the provider had the
	// work, also when the caller left or the answer ends midway: the provider's last report (some send the total so far
	// with every chunk of a stream), else the hub's estimate of the prompt and of the text that came. An answer in one piece
	// has text only when it is whole: one that breaks off counts the prompt alone.
	var reported *protocol.Usage
	var answer *jsonobj.Object // in one piece
	estimate := sync.OnceValue(func() *chatEstimate { return s.providerEstimate(endpoint, o) })
	counted := false
	count := func() {
		if counted {
			return
		}
		counted = true
		if reported != nil {
			s.countProviderUsage(p, prov, reported, false)
		} else {
			s.countProviderUsage(p, prov, estimate().usage(answer), true)
		}
	}
	resp, err := s.upstream[prov.Name].Do(req)
	if err != nil {
		c := providerFault(r.Context(), ctx)
		if sent.Load() && c != apierr.PeerUnavailable { // the provider had the request and may have begun
			count()
		}
		apierr.WriteOpenAI(w, c, "provider "+prov.Name+" unreachable")
		return
	}
	defer resp.Body.Close()
	for _, h := range passHeaders {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	for k, v := range resp.Header {
		if strings.HasPrefix(strings.ToLower(k), "x-ratelimit-") {
			w.Header()[k] = v
		}
	}
	stream := strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
	if stream {
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
	}
	if !stream {
		b, err := io.ReadAll(io.LimitReader(resp.Body, MaxProviderAnswer+1))
		if resp.StatusCode == 200 { // also what did not come whole
			var a struct {
				Usage *providerUsage `json:"usage"`
			}
			if json.Unmarshal(b, &a) == nil && saysTokens(a.Usage.usage()) {
				reported = a.Usage.usage()
			} else {
				answer, _ = jsonobj.Parse(b)
			}
			count()
		}
		if err != nil {
			apierr.WriteOpenAI(w, providerFault(r.Context(), ctx), "provider "+prov.Name+" did not send its whole answer")
			return
		}
		if len(b) > MaxProviderAnswer {
			apierr.WriteOpenAI(w, apierr.PeerUnavailable, "provider "+prov.Name+" answer too large")
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(b)))
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(b)
		return
	}
	if resp.StatusCode == 200 {
		defer count()
	}
	w.WriteHeader(resp.StatusCode)
	br := bufio.NewReaderSize(resp.Body, 64<<10)
	x := &sse{w: w, rc: rc, ri: ri, until: until, started: true}
	skip := false              // the blank line after a dropped event
	open, done := false, false // inside an event; [DONE] relayed
	for {
		line, rerr := br.ReadBytes('\n')
		data, isData := bytes.CutPrefix(line, []byte("data:"))
		done = done || isData && string(bytes.TrimSpace(data)) == "[DONE]"
		cut := rerr != nil && !done && (rerr != io.EOF || len(line) > 0)
		if cut {
			line = nil // half a line
		}
		if len(line) > 0 {
			keep := true
			if isData && bytes.Contains(data, []byte(`"usage"`)) {
				var ev struct {
					Choices []json.RawMessage `json:"choices"`
					Usage   *providerUsage    `json:"usage"`
				}
				if json.Unmarshal(bytes.TrimSpace(data), &ev) == nil && ev.Usage != nil {
					if u := ev.Usage.usage(); saysTokens(u) {
						reported = u
					}
					if !so.IncludeUsage && len(ev.Choices) == 0 {
						keep, skip = false, true
					}
				}
			} else if skip && len(bytes.TrimSpace(line)) == 0 {
				keep, skip = false, false
			}
			if keep {
				if isData && reported == nil {
					estimate().delivered(data)
				}
				if done && resp.StatusCode == 200 { // before the client can send its next request
					count()
				}
				if x.write(line) != nil {
					ri.failed = apierr.ClientClosed.Status
					return
				}
				open = len(bytes.TrimSpace(line)) > 0
			}
		}
		if rerr == nil {
			continue
		}
		switch {
		case done || !cut && !open: // complete; a provider may leave out [DONE]
		case r.Context().Err() != nil:
			ri.failed = apierr.ClientClosed.Status
		default: // without an error event the answer would look complete
			c := providerFault(r.Context(), ctx)
			ri.failed = c.Status
			if open { // end the event that was cut, so the error is an event of its own
				_ = x.write([]byte("\n"))
			}
			x.fail(c, "provider "+prov.Name+" ended the stream early; the answer is incomplete, send the request again")
		}
		return
	}
}

// providerEstimate estimates the tokens of a request to a provider for when it does not say: a chat as on a node, an
// embeddings request by its text in the same way or, when it sends tokens, by their number.
func (s *Server) providerEstimate(endpoint string, o *jsonobj.Object) *chatEstimate {
	if endpoint != "/embeddings" {
		return newChatEstimate(o, s.cfg.OpenAI.MinChatTokens)
	}
	input := o.Raw("input")
	chars := messageChars(slices.Concat([]byte(`[{"content":`), input, []byte(`}]`))) - messageChars([]byte(`[{}]`))
	if chars == 0 {
		return &chatEstimate{prompt: int64(bytes.Count(input, []byte(","))) + 1}
	}
	return &chatEstimate{prompt: (chars + 3) / 4}
}

// providerFault is why a provider's answer is missing or cut: the caller left, the provider's timeoutSec (call) passed,
// or the provider failed.
func providerFault(caller, call context.Context) apierr.Code {
	switch {
	case caller.Err() != nil:
		return apierr.ClientClosed
	case call.Err() != nil:
		return apierr.Timeout
	}
	return apierr.PeerUnavailable
}

// MaxProviderAnswer bounds a non-streamed provider answer.
const MaxProviderAnswer = 32 << 20

type providerUsage struct {
	Prompt     int64 `json:"prompt_tokens"`
	Completion int64 `json:"completion_tokens"`
}

// providerAllowed reports whether p may use the operator's provider: the admin key and the operator's own keys
// always, keys of user accounts only where the provider says allowAccounts (the operator pays for it).
func (s *Server) providerAllowed(p *auth.Principal, prov *config.Provider) bool {
	if prov == nil {
		return false
	}
	return p.Kind == auth.KindAdmin || p.Owner == store.HomeOwner || prov.AllowAccounts
}

func (u *providerUsage) usage() *protocol.Usage {
	if u == nil {
		return nil
	}
	return &protocol.Usage{InputTokens: u.Prompt, OutputTokens: u.Completion}
}

// countProviderUsage counts a provider's reported usage, or the hub's estimate of it, against the key's and team's token
// limits (the provider's report is trusted like the owner's own node, capped by tokens.maxPerRequest).
func (s *Server) countProviderUsage(p *auth.Principal, prov *config.Provider, u *protocol.Usage, estimated bool) {
	if !saysTokens(u) {
		return
	}
	s.auth.RecordTokens(p, s.tokensToCount(p, p.Owner, u))
	s.metrics.Tokens("provider:"+prov.Name, u, estimated)
}

// saysTokens reports whether u is a usable report: none and 0/0 are not.
func saysTokens(u *protocol.Usage) bool { return u.Valid() && u.Total() > 0 }

func upstreamClient(p config.Provider) *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
	}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
