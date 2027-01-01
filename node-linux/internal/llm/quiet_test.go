// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// failOutput is what the fake llama-server prints for a request that fails: llama-server's own lines.
const failOutput = `0.03.591.427 W srv    operator(): got exception: {"error":{"code":500,"message":"Missing 'role' in message: {\"content\":\"MARKER\"}"}}
0.07.354.930 E common_sampler_init: error initializing grammar sampler for grammar:
root ::= "MARKER"

Generation prompt:
'<|turn>model
I said: MARKER
slot machine: MARKER
ggml_MARKER: three'
0.07.354.955 E srv    send_error: task id = 73, error: MARKER
0.07.400.001 W common_chat_peg_parse: unparsed peg-native output: MARKER
MARKER
parse: error parsing grammar: MARKER
0.07.400.002 E Tool call mismatch: prev='MARKER' new='MARKER'
WARNING: JSON schema conversion was incomplete: pattern MARKER
0.07.500.000 E ggml_metal_synchronize: error: command buffer 0 failed with status 5
0.07.500.001 I slot print_timing: id  0 | task 0 |        eval time =     454.95 ms /    20 tokens
0.07.500.002 I slot      release: id  0 | task 0 | stop processing: n_tokens = 48, truncated = 0
`

// failKept is what the node keeps of it.
var failKept = []string{
	"0.03.591.427 W srv    operator(): got exception",
	"0.07.354.930 E common_sampler_init: error initializing grammar sampler for grammar",
	"0.07.354.955 E srv    send_error: task id = 73, error",
	"0.07.400.001 W common_chat_peg_parse: unparsed peg-native output",
	"0.07.400.002 E Tool call mismatch",
	"0.07.500.000 E ggml_metal_synchronize: error: command buffer 0 failed with status 5",
	"0.07.500.001 I slot print_timing: id  0 | task 0 |        eval time =     454.95 ms /    20 tokens",
	"0.07.500.002 I slot      release: id  0 | task 0 | stop processing",
}

// What llama-server says about a request that fails can quote the chat, over several lines too: neither the log nor the
// status holds it. What it says while it loads is kept whole.
func TestErrorTextIsNotKept(t *testing.T) {
	var log bytes.Buffer
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s, stop := startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName), func(s *Server) {
		s.Log = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	waitState(t, s, StateLoaded)
	if a := s.Chat(context.Background(), []byte(`{"messages":[{"role":"user","content":"fail"}]}`), 0, nil); a.Status != 500 || bytes.Contains(a.Body, []byte("kv cache")) {
		t.Errorf("%d %s", a.Status, a.Body)
	}
	for i := 0; i < 500 && !strings.Contains(s.lastOutput(), "release"); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if got := s.Status().LastOutput; !slices.Equal(got, failKept) {
		t.Errorf("kept:\n%s", strings.Join(got, "\n"))
	}
	a := s.relay(context.Background(), strings.NewReader("data: {\"error\":{\"code\":500,\"message\":\"MARKER\"}}\n\n"), func(json.RawMessage) error { return nil })
	if a.Status != 500 || bytes.Contains(a.Body, []byte("MARKER")) {
		t.Errorf("%d %s", a.Status, a.Body)
	}
	stop() // the log is complete
	if l := log.String(); strings.Contains(l, "MARKER") || strings.Contains(l, "kv cache") {
		t.Errorf("logged: %s", l)
	}
	for _, want := range []string{"found device: Fake GPU", "got exception", "model server error\" status=500", "mid-stream"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("no %q in the log: the search above proves nothing\n%s", want, log.String())
		}
	}
}

// A build without stamps does not say where a quoted text ends: nothing is kept after it until the next start.
func TestErrorTextWithoutStamps(t *testing.T) {
	s := New(Config{ID: "m", Model: "/m.gguf"}, quiet())
	s.logLine("error: loading: failed: whole")
	s.served = true
	for _, l := range []string{"slot print_timing: id 0 | task 0 | eval time = 4 ms", "srv  operator(): got exception: MARKER", "MARKER", "slot release: MARKER"} {
		s.logLine(l)
	}
	if got, want := s.Status().LastOutput, []string{"error: loading: failed: whole", "slot print_timing: id 0 | task 0 | eval time = 4 ms",
		"srv  operator(): got exception"}; !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
}
