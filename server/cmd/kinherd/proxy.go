// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/jsonobj"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/sealing"
)

// Limits of the proxy (docs/PROXY.md).
const (
	proxyRun     = 10 * time.Minute // one request of an app, all its runs together; the hub ends a run earlier by its own limits
	proxyMaxBody = sealing.MaxEnvelope - 4096
	proxyInputs  = 64 // inputs of one /embeddings request, as on the hub
	proxyAtOnce  = 4  // of them at the same time, as on the hub
	proxyRetries = 10 // one second apart, while the hub takes no more sealed requests
)

// proxy is the OpenAI-compatible API on this computer: it seals each request to a device and relays it through the
// hub, which cannot read it. It never logs a request.
type proxy struct {
	http   *http.Client    // what is asked before a request: the models and their tasks
	client *sealing.Client // the requests
	hosts  []string        // the Host headers it answers to
	start  time.Time
	out    io.Writer

	mu    sync.Mutex
	shown map[string]bool   // devices trusted on first use that were printed
	tasks map[string]string // what each model did last
}

func proxyCmd(args []string, stdout, stderr io.Writer) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runProxy(ctx, args, stdout, stderr)
}

func runProxy(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flags("proxy", stderr)
	def := os.Getenv("AIGW_HUB")
	if def == "" {
		def = "http://localhost:8080"
	}
	hub := fs.String("hub", def, "hub base URL (env KINHERD_HUB)")
	keyFile := fs.String("key-file", os.Getenv("AIGW_KEY_FILE"), "file with your client key (env KINHERD_KEY_FILE; or KINHERD_KEY)")
	port := fs.Int("port", 8090, "port on 127.0.0.1")
	pins := pinFlag{}
	fs.Var(pins, "pin", "`NAME=FINGERPRINT` of a device your requests may run on (repeat for more); its owner could read them")
	tofu := fs.Bool("trust-first-use", false, "instead of -pin: trust devices as the hub names them, until the proxy ends")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("proxy: unexpected argument %q", fs.Arg(0))
	}
	if *tofu && len(pins) > 0 {
		return errors.New("proxy: give -pin or -trust-first-use, not both: a hub could hide the pinned devices and name another")
	}
	if u, err := url.Parse(*hub); err != nil || u.Host == "" || u.Scheme != "https" && (u.Scheme != "http" || !isLoopbackHost(u.Hostname())) {
		return fmt.Errorf("proxy: hub URL %q must be https://… (http only for localhost): your key would travel in clear text", *hub)
	}
	key := os.Getenv("AIGW_KEY")
	if *keyFile != "" {
		b, err := os.ReadFile(*keyFile)
		if err != nil {
			return err
		}
		key = strings.TrimSpace(string(b))
	}
	if key == "" {
		return errors.New("proxy: no client key: set KINHERD_KEY or -key-file")
	}
	base := strings.TrimRight(*hub, "/")
	p := &proxy{
		http:   &http.Client{CheckRedirect: noRedirect, Timeout: 30 * time.Second},
		client: &sealing.Client{Hub: base, Key: key, Pins: pins, TrustOnFirstUse: *tofu},
		start:  time.Now(), out: stdout, shown: map[string]bool{}, tasks: map[string]string{},
	}
	if len(pins) == 0 && !*tofu {
		return p.noPin(ctx)
	}
	ln, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(*port)))
	if err != nil {
		return err
	}
	_, lnPort, _ := net.SplitHostPort(ln.Addr().String())
	p.hosts = []string{"127.0.0.1:" + lnPort, "localhost:" + lnPort}
	fmt.Fprintf(stdout, "sealing for %s\nbase URL    http://%s/openai/v1   (any API key: the proxy uses its own)\n", base, p.hosts[0])
	for _, name := range slices.Sorted(maps.Keys(pins)) {
		fmt.Fprintf(stdout, "pinned      %q %s\n", name, pins[name])
	}
	if *tofu {
		fmt.Fprintln(stdout, "no pin      devices are trusted as the hub names them; a hub that names a key of its own could read your requests")
	}
	srv := &http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: time.Minute,
		WriteTimeout: proxyRun + 2*time.Minute, IdleTimeout: 2 * time.Minute}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	end, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if srv.Shutdown(end) != nil { // requests still running end with the connection
		return srv.Close()
	}
	return nil
}

// pinFlag is -pin NAME=FINGERPRINT, as in the SDKs' pins.
type pinFlag map[string]string

func (pinFlag) String() string { return "" }

func (p pinFlag) Set(v string) error {
	name, fp, _ := strings.Cut(v, "=")
	hex := strings.NewReplacer(" ", "", ":", "").Replace(fp)
	if name == "" || len(hex) < 20 || len(hex) > 64 || strings.Trim(hex, "0123456789abcdefABCDEF") != "" {
		return errors.New(`want NAME=FINGERPRINT with at least 20 hex digits, like "my-phone=7c1e 0a59 d3b2 6f84 91ac"`)
	}
	if p[name] != "" {
		return fmt.Errorf("%q is pinned twice", name)
	}
	p[name] = fp
	return nil
}

// pinArg is the -pin that keeps a device, to paste into a shell; "" for a name with characters that no hub gives to a
// device: in a shell it could be a command.
func pinArg(name, fingerprint string) string {
	if !plainName(name) {
		return ""
	}
	return fmt.Sprintf("-pin %q", name+"="+sealing.Short(fingerprint))
}

func plainName(name string) bool {
	return name != "" && strings.Trim(strings.ToLower(name), "abcdefghijklmnopqrstuvwxyz0123456789._-") == ""
}

// priceLine is what a request for model costs on the device of k, "" when the hub does not say.
func priceLine(model string, k sealing.KeyEntry) string {
	s, m, l := k.Price.Credits["S"], k.Price.Credits["M"], k.Price.Credits["L"]
	switch {
	case !plainName(model):
		return ""
	case k.Price.Own || k.Price.Shared:
		return "      " + model + ": free\n"
	case s != "" && m != "" && l != "":
		return fmt.Sprintf("      %s: %s / %s / %s credits (small / medium / large)\n", model, s, m, l)
	}
	return ""
}

// noPin is the error of a start without a pin: what a pin is for, and the devices the hub names now.
func (p *proxy) noPin(ctx context.Context) error {
	models, err := p.models(ctx)
	var e *proxyError
	if errors.As(err, &e) { // on a terminal, as the other commands print it
		return &apiError{e.Status, e.Name, e.message}
	}
	if err != nil {
		return err
	}
	devices := map[string][]string{} // the -pin of each device, and a line for the price of each of its models
	var refused error
	for _, m := range models {
		one, cancel := context.WithTimeout(ctx, p.http.Timeout)
		keys, err := p.client.Keys(one, m.ID)
		cancel()
		if errors.As(err, new(*sealing.KeysError)) { // of this model only, such as one the key has no credits for
			refused = err
			continue
		}
		if err != nil {
			return err
		}
		for _, k := range keys {
			if k.JobKey.Validate(time.Now()) != nil {
				continue
			}
			arg := pinArg(k.Node, k.JobKey.Fingerprint())
			if arg == "" {
				refused = fmt.Errorf("proxy: the hub names a device %q; only letters, digits, dot, _ and - can be in a name", k.Node)
				continue
			}
			if l := priceLine(m.ID, k); !slices.Contains(devices[arg], l) {
				devices[arg] = append(devices[arg], l)
			}
		}
	}
	if len(devices) == 0 && refused != nil {
		return refused
	}
	list := "The hub names no device that takes sealed requests now. Is one online?\n"
	if len(devices) > 0 {
		list = "Your own device: compare the fingerprint with the one it shows itself (the app's status screen, \"Sealing key\";\n" +
			"kinherd-node status, \"Sealing\"). A device shared with you in a group: ask its owner what it shows.\n\n" +
			"A stranger's device: you cannot check the fingerprint, only trust the one you see now. Once it is pinned,\n" +
			"nothing is sent to another one, and when no pinned device is left you get an error. That does not help if the\n" +
			"hub names a wrong one today. And the owner of a device could always read what you send to it.\n\n" +
			"The hub names these devices now. Start the proxy with those you trust:\n\n"
		for _, arg := range slices.Sorted(maps.Keys(devices)) {
			list += "  " + arg + "\n" + strings.Join(devices[arg], "")
		}
	}
	return errors.New("proxy: no device is pinned\n\nA request is sealed to the device that runs it. The hub says which device that is: without a pin it could\n" +
		"name a key of its own and read your requests.\n\n" + list + "\nOr trust devices as the hub names them: -trust-first-use")
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 127.0.0.1 keeps other computers out, not the web pages open in a browser here. A page's request names its Origin
	// (or says at least that it comes from another site), and a name that only resolves to 127.0.0.1 is in its Host.
	site := r.Header.Get("Sec-Fetch-Site")
	if len(r.Header["Origin"]) > 0 || site != "" && site != "none" || !slices.Contains(p.hosts, strings.ToLower(r.Host)) {
		apierr.WriteOpenAI(w, apierr.Forbidden, "this proxy answers programs on this computer, at "+p.hosts[0]+", not web pages")
		return
	}
	method, h := http.MethodPost, p.chat
	switch strings.TrimSuffix(r.URL.Path, "/") {
	case "/openai/v1/models":
		method, h = http.MethodGet, p.listModels
	case "/openai/v1/chat/completions":
	case "/openai/v1/embeddings":
		h = p.embeddings
	default:
		apierr.WriteOpenAI(w, apierr.NotFound, "this proxy offers /openai/v1/models, /openai/v1/chat/completions and /openai/v1/embeddings")
		return
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		apierr.WriteOpenAI(w, apierr.MethodNotAllowed, "use "+method)
		return
	}
	var o *jsonobj.Object
	if method == http.MethodPost {
		if ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); ct != "application/json" {
			apierr.WriteOpenAI(w, apierr.UnsupportedMediaType, "Content-Type must be application/json")
			return
		}
		b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, proxyMaxBody))
		var large *http.MaxBytesError
		if errors.As(err, &large) {
			apierr.WriteOpenAI(w, apierr.PayloadTooLarge, fmt.Sprintf("body larger than %d MB", large.Limit>>20))
			return
		}
		if err != nil {
			apierr.WriteOpenAI(w, apierr.BadRequest, "could not read the body")
			return
		}
		if o, err = jsonobj.Parse(b); err != nil {
			apierr.WriteOpenAI(w, apierr.BadRequest, "body must be a JSON object: "+err.Error())
			return
		}
		if o.String("model") == "" {
			apierr.WriteOpenAI(w, apierr.BadRequest, "model: required")
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), proxyRun)
	defer cancel()
	if err := h(ctx, w, o); err != nil {
		writeError(w, err)
	}
	p.showTrusted()
}

// showTrusted prints each device that was trusted on first use, once, with the -pin that keeps it.
func (p *proxy) showTrusted() {
	if !p.client.TrustOnFirstUse {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for name, fp := range p.client.Pinned() {
		if !p.shown[name] {
			p.shown[name] = true
			if arg := pinArg(name, fp); arg != "" {
				fmt.Fprintf(p.out, "trusted     on first use; compare it if you can see the device, and keep it with %s\n", arg)
			} else {
				fmt.Fprintf(p.out, "trusted     on first use: %q %s\n", name, sealing.Short(fp))
			}
		}
	}
}

type proxyModel struct {
	ID    string   `json:"id"`
	Task  string   `json:"task"`
	Nodes []string `json:"nodes"` // best first; the task is that of the first one
}

// get asks the hub for path and decodes its answer into out.
func (p *proxy) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.client.Hub+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+p.client.Key)
	res, err := p.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return err
	}
	if res.StatusCode != 200 {
		return relayed(res.StatusCode, res.Header.Get("Retry-After"), b)
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("the hub's address sent no readable answer: %w", err)
	}
	return nil
}

// models asks the hub for the models the key may use.
func (p *proxy) models(ctx context.Context) ([]proxyModel, error) {
	var out struct{ Models []proxyModel }
	err := p.get(ctx, "/v1/models", &out)
	return out.Models, err
}

// proxyKey is an entry of the hub's key list. Task is what the device offers the model for, nil from a hub that does not
// say it for each device.
type proxyKey struct {
	sealing.KeyEntry
	Task *string `json:"task"`
}

// needTask refuses a model that is for another task than want, before anything is sent that could cost credits. What
// counts is the device the request would go to: another one may offer the same model for something else. A model that did
// the task is not asked about again: each question counts for the key's rate limit.
func (p *proxy) needTask(ctx context.Context, model, want, use string, size int) error {
	p.mu.Lock()
	did := p.tasks[model]
	p.mu.Unlock()
	if did == want {
		return nil
	}
	var list struct{ Keys []proxyKey }
	if err := p.get(ctx, "/v1/sealing/keys?model="+url.QueryEscape(model)+"&bytes="+strconv.Itoa(size), &list); err != nil {
		return err
	}
	k := p.target(list.Keys)
	if k == nil { // nothing will be sent, and the run says why
		return nil
	}
	task := k.Task
	if task == nil {
		ms, err := p.models(ctx)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(ms, func(m proxyModel) bool { return m.ID == model })
		if i < 0 || len(ms[i].Nodes) > 1 && ms[i].Nodes[0] != k.Node { // the task of another device: this one has to say it itself
			return nil
		}
		task = &ms[i].Task
	}
	if *task == want {
		return nil
	}
	named := *task
	if named == "" {
		named = "a task the hub does not name"
	}
	return &proxyError{Code: apierr.BadRequest, message: fmt.Sprintf("nothing was sent: model %s is for %s, and %s needs a model for %s", model, named, use, want)}
}

// target is the device of keys that a request would go to, as sealing.Client chooses it; nil when there is none.
func (p *proxy) target(keys []proxyKey) *proxyKey {
	pins := slices.Collect(maps.Values(p.client.Pinned()))
	now := time.Now()
	for i := range keys {
		if slices.ContainsFunc(pins, func(pin string) bool { _, err := keys[i].JobKey.Trust(now, pin, false); return err == nil }) {
			return &keys[i]
		}
	}
	for i := range keys {
		if p.client.TrustOnFirstUse && keys[i].JobKey.Validate(now) == nil {
			return &keys[i]
		}
	}
	return nil
}

// did remembers what model has just done, or with an empty task that the next request has to ask the hub again.
func (p *proxy) did(model, task string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tasks[model] = task
}

// otherTask is the error for an answer that shows that the model does something else.
func (p *proxy) otherTask(model, does string) error {
	p.did(model, "")
	return &proxyError{Code: apierr.BadRequest, message: fmt.Sprintf("model %s does not %s", model, does)}
}

func (p *proxy) listModels(ctx context.Context, w http.ResponseWriter, _ *jsonobj.Object) error {
	ms, err := p.models(ctx)
	if err != nil {
		return err
	}
	data := []map[string]any{}
	for _, m := range ms {
		data = append(data, map[string]any{"id": m.ID, "object": "model", "created": p.start.Unix(), "owned_by": "kinherd", "task": m.Task})
	}
	answerJSON(w, map[string]any{"object": "list", "data": data})
	return nil
}

// chat runs a chat completion in one piece. A stream gets the whole answer as one chunk: a sealed answer has no pieces
// (docs/E2E.md §6).
func (p *proxy) chat(ctx context.Context, w http.ResponseWriter, o *jsonobj.Object) error {
	model := o.String("model")
	var stream bool
	if o.Has("stream") && !o.Get("stream", &stream) {
		return &proxyError{Code: apierr.BadRequest, message: "stream: true or false"}
	}
	var so struct {
		IncludeUsage bool `json:"include_usage"`
	}
	o.Get("stream_options", &so)
	for _, k := range []string{"model", "stream", "stream_options"} { // the address of the run names the model
		o.Delete(k)
	}
	body, _ := o.MarshalJSON()
	if err := p.needTask(ctx, model, protocol.TaskChat, "a chat", sealing.RequestSize("application/json", len(body))); err != nil {
		return err
	}
	a, err := p.client.Run(ctx, model, "application/json", body)
	if err != nil {
		return err
	}
	c, err := opened(a)
	if err != nil {
		return err
	}
	var choices []json.RawMessage
	if !c.Get("choices", &choices) || len(choices) == 0 {
		return p.otherTask(model, "answer chats")
	}
	p.did(model, protocol.TaskChat)
	c.Delete("servedBy")
	c.Set("model", model)
	if !stream {
		answerJSON(w, c)
		return nil
	}
	c.Set("object", "chat.completion.chunk")
	if !so.IncludeUsage {
		c.Delete("usage")
	}
	for i, raw := range choices {
		if choices[i], err = chunkChoice(raw); err != nil {
			return errUnreadable
		}
	}
	c.Set("choices", choices)
	chunk, _ := json.Marshal(c) // on one line
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
	return nil
}

// chunkChoice turns a choice of a whole answer into that of a stream: its message is the delta, tool calls have an index.
func chunkChoice(raw json.RawMessage) (json.RawMessage, error) {
	c, err := jsonobj.Parse(raw)
	if err != nil {
		return nil, err
	}
	delta, err := jsonobj.Parse(c.Raw("message"))
	if err != nil {
		return nil, err
	}
	var calls []map[string]json.RawMessage
	if delta.Get("tool_calls", &calls) && len(calls) > 0 {
		for i, call := range calls {
			if call == nil {
				return nil, errors.New("a tool call is null")
			}
			call["index"] = json.RawMessage(strconv.Itoa(i))
		}
		delta.Set("tool_calls", calls)
	}
	c.Delete("message")
	c.Set("delta", delta)
	return json.Marshal(c)
}

// embeddings runs each input as a sealed run of its own, at most proxyAtOnce at the same time.
func (p *proxy) embeddings(ctx context.Context, w http.ResponseWriter, o *jsonobj.Object) error {
	model, format := o.String("model"), o.String("encoding_format")
	if format != "" && format != "float" && format != "base64" {
		return &proxyError{Code: apierr.BadRequest, message: `encoding_format: "float" or "base64"`}
	}
	var inputs []json.RawMessage
	if !o.Get("input", &inputs) {
		inputs = []json.RawMessage{o.Raw("input")}
	}
	if len(inputs) == 0 || len(inputs) > proxyInputs {
		return &proxyError{Code: apierr.BadRequest, message: fmt.Sprintf("input: 1 to %d items", proxyInputs)}
	}
	bodies, types, sizes := make([][]byte, len(inputs)), make([]string, len(inputs)), make([]int, len(inputs))
	for i, in := range inputs {
		var err error
		if types[i], bodies[i], err = embeddingInput(in); err != nil {
			return &proxyError{Code: apierr.BadRequest, message: fmt.Sprintf("input[%d]: %v", i, err)}
		}
		if a, b := embedTask(types[i]), embedTask(types[0]); a != b {
			return &proxyError{Code: apierr.BadRequest, message: fmt.Sprintf("nothing was sent: input[%d] needs a model for %s, input[0] one for %s, and a model is for one of them", i, a, b)}
		}
		sizes[i] = sealing.RequestSize(types[i], len(bodies[i]))
	}
	task := embedTask(types[0])
	if err := p.needTask(ctx, model, task, "input[0]", slices.Max(sizes)); err != nil {
		return err
	}
	batch, err := p.client.Batch(ctx, model, sizes...)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	out := make([]embedding, len(inputs))
	slots := make(chan struct{}, proxyAtOnce)
	for i := range inputs {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			if ctx.Err() != nil {
				return
			}
			var err error
			if out[i], err = p.embed(ctx, batch, model, types[i], bodies[i]); err != nil {
				cancel(fmt.Errorf("input[%d]: %w", i, err)) // the first failure ends the others
			}
		})
	}
	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	p.did(model, task)
	var size int
	if o.Get("dimensions", &size) && size != len(out[0].vector) {
		return &proxyError{Code: apierr.BadRequest, message: fmt.Sprintf("dimensions: %s returns %d-dimensional vectors and cannot be shortened", model, len(out[0].vector))}
	}
	data, tokens := make([]map[string]any, len(out)), int64(0)
	for i, e := range out {
		var v any = e.vector
		if format == "base64" {
			var b []byte
			for _, x := range e.vector {
				b = binary.LittleEndian.AppendUint32(b, math.Float32bits(float32(x)))
			}
			v = base64.StdEncoding.EncodeToString(b)
		}
		data[i] = map[string]any{"object": "embedding", "index": i, "embedding": v}
		tokens += e.tokens
	}
	answerJSON(w, map[string]any{"object": "list", "data": data, "model": model, "usage": map[string]int64{"prompt_tokens": tokens, "total_tokens": tokens}})
	return nil
}

// embedTask is the task of a model that embeds an input of contentType.
func embedTask(contentType string) string {
	if strings.HasPrefix(contentType, "image/") {
		return "image-embedding"
	}
	return "text-embedding"
}

type embedding struct {
	vector []float64
	tokens int64
}

// embed runs one input. A hub that takes no more requests this second refuses before the run, so it is asked again.
func (p *proxy) embed(ctx context.Context, batch *sealing.Batch, model, contentType string, body []byte) (embedding, error) {
	for try := 1; ; try++ {
		a, err := batch.Run(ctx, contentType, body)
		if err != nil {
			return embedding{}, err
		}
		if code := a.Code(); a.Body == nil && a.RetryAfter == "1" && (code == "rate_limited" || code == "busy") && try < proxyRetries {
			select {
			case <-time.After(time.Second):
				continue
			case <-ctx.Done():
				return embedding{}, ctx.Err()
			}
		}
		c, err := opened(a)
		if err != nil {
			return embedding{}, err
		}
		var v struct {
			Embedding []float64 `json:"embedding"`
		}
		var u struct {
			Input int64 `json:"input_tokens"`
		}
		if !c.Get("output", &v) || len(v.Embedding) == 0 {
			return embedding{}, p.otherTask(model, "make embeddings")
		}
		c.Get("usage", &u)
		return embedding{v.Embedding, u.Input}, nil
	}
}

// embeddingInput is one input as a device takes it: text, or an image given inline as on the hub's own API, a data URL
// or {"type":"image_url","image_url":{"url":…}}.
func embeddingInput(raw json.RawMessage) (contentType string, body []byte, err error) {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		var part struct {
			Text     string
			ImageURL json.RawMessage `json:"image_url"`
		}
		var image struct{ URL string }
		if json.Unmarshal(raw, &part) != nil {
			return "", nil, errors.New("send text or an inline image; token arrays are not supported")
		}
		if s = part.Text; len(part.ImageURL) > 0 {
			if json.Unmarshal(part.ImageURL, &s) != nil && json.Unmarshal(part.ImageURL, &image) == nil {
				s = image.URL
			}
			if !strings.HasPrefix(s, "data:") {
				return "", nil, errors.New("images are sent inline, as a data:image/…;base64 URL")
			}
		}
	}
	if s == "" {
		return "", nil, errors.New("empty")
	}
	data, inline := strings.CutPrefix(s, "data:")
	if !inline {
		return "text/plain; charset=utf-8", []byte(s), nil
	}
	head, b64, _ := strings.Cut(data, ",")
	contentType, isB64 := strings.CutSuffix(head, ";base64")
	if body, err = base64.StdEncoding.DecodeString(b64); err != nil || !isB64 || !strings.HasPrefix(contentType, "image/") || len(body) == 0 {
		return "", nil, errors.New("not a data:image/…;base64 URL")
	}
	return contentType, body, nil
}

// proxyError is an error answer to an app.
type proxyError struct {
	apierr.Code
	message, retryAfter string
	final               bool // sending the same request again does not help, or could run it twice
}

func (e *proxyError) Error() string { return e.message }

// errUnreadable: the device ran the request, so an app's SDK must not repeat it.
var errUnreadable = &proxyError{Code: apierr.PeerUnavailable, message: "the device sent no readable answer", final: true}

// relayed is an error answer of the hub or of a device, {"error":{"code","message"}}.
func relayed(status int, retryAfter string, body []byte) *proxyError {
	var e struct {
		Error struct{ Code, Message string }
	}
	_ = json.Unmarshal(body, &e)
	if e.Error.Message == "" {
		e.Error.Message = fmt.Sprintf("the hub's address answered %d", status)
	}
	return &proxyError{Code: apierr.Code{Status: status, Name: e.Error.Code}, message: e.Error.Message, retryAfter: retryAfter}
}

// opened is the JSON object a device sealed, or the error answer as an error.
func opened(a *sealing.Answer) (*jsonobj.Object, error) {
	b := a.Body
	if b == nil {
		b, _ = json.Marshal(a.Meta)
	}
	if a.Status != 200 {
		return nil, relayed(a.Status, a.RetryAfter, b)
	}
	o, err := jsonobj.Parse(b)
	if err != nil {
		return nil, errUnreadable
	}
	return o, nil
}

func answerJSON(w http.ResponseWriter, v any) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}

// writeError answers err in OpenAI's error shape.
func writeError(w http.ResponseWriter, err error) {
	var e *proxyError
	var refused *sealing.KeysError
	switch {
	case errors.As(err, &e):
		e = &proxyError{e.Code, err.Error(), e.retryAfter, e.final} // with the input's number in front
	case errors.As(err, &refused):
		e = relayed(refused.Status, refused.RetryAfter, refused.Body)
	case errors.Is(err, sealing.ErrUnpinned), errors.Is(err, sealing.ErrMismatch):
		e = &proxyError{Code: apierr.Code{Status: 403, Name: "no_trusted_device"}, final: true,
			message: "nothing was sent: " + err.Error() + "; kinherd proxy without -pin lists the devices and their fingerprints"}
	case errors.Is(err, sealing.ErrNoTrustedKey):
		e = &proxyError{Code: apierr.Unavailable, message: err.Error() + "; is the device online?"}
	case errors.Is(err, sealing.ErrOutcomeUnknown):
		e = &proxyError{Code: apierr.Code{Status: 502, Name: "outcome_unknown"}, message: "the request was sent and may have run: " + err.Error(), final: true}
	case errors.Is(err, sealing.ErrInvalid):
		e = &proxyError{Code: apierr.Code{Status: 502, Name: "sealed_invalid"}, message: "the answer is not the device's: " + err.Error(), final: true}
	default:
		e = &proxyError{Code: apierr.Unavailable, message: err.Error()}
	}
	if e.Status < 400 || e.Status > 599 {
		e.Status = 502
	}
	if e.Name == "" {
		e.Name = apierr.PeerUnavailable.Name
	}
	if e.retryAfter != "" {
		w.Header().Set("Retry-After", e.retryAfter)
	}
	if e.final {
		w.Header().Set(apierr.HeaderShouldRetry, "false")
	}
	apierr.WriteOpenAI(w, e.Code, e.message)
}
