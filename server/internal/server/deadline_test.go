// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/sealing"
)

// slowly is a body of which half comes only after pause.
func slowly(body []byte, pause time.Duration) io.Reader {
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write(body[:len(body)/2])
		time.Sleep(pause)
		_, _ = pw.Write(body[len(body)/2:])
		_ = pw.Close()
	}()
	return pr
}

// upload posts a body that arrives slowly and returns the whole answer.
func upload(ts *httptest.Server, path, key, ct string, body []byte, pause time.Duration) (*http.Response, string, error) {
	req, _ := http.NewRequest("POST", ts.URL+path, slowly(body, pause))
	req.ContentLength = int64(len(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", ct)
	res, err := ts.Client().Do(req)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	return res, string(b), err
}

// The upload and the run are each in time, but together they pass the listener's writeSec.
const slowUpload, slowRun = 2500 * time.Millisecond, 900 * time.Millisecond

func slowLimits(c *config.Config) {
	c.Timeouts.ReadSec, c.Timeouts.RequestSec, c.Timeouts.WriteSec = 6, 2, 3
	c.Nodes.MaxInFlight = 10
}

// A slow upload does not use up the time to answer.
func TestListenerSlowUpload(t *testing.T) {
	e := newEnv(t, slowLimits)
	e.node("tv", fakenode.Options{Models: append(textModel(), fakenode.DefaultModels()...), Latency: slowRun})
	key := e.key("app", "client", nil, 0)
	for _, h2 := range []bool{false, true} {
		ts := e.listener(h2)
		for _, c := range []struct {
			path, ct string
			body     []byte
		}{
			{"/v1/models/stub-embed/run", "image/jpeg", jpegBytes(t)},
			{"/v1/models/stub-text/run", "text/plain", []byte("some text")},
		} {
			res, body, err := upload(ts, c.path, key, c.ct, c.body, slowUpload)
			if err != nil || res.StatusCode != 200 || (res.ProtoMajor == 2) != h2 || !strings.Contains(body, `"servedBy":"tv"`) {
				t.Errorf("h2 %v, %s: %v %q", h2, c.path, err, body)
			}
		}
	}
}

// A priced sealed run whose upload was slow is charged once, and its buyer gets the answer.
func TestListenerSlowSealedUpload(t *testing.T) {
	e, l := marketCreditsEnv(t, slowLimits)
	bob, carol := e.owner("bob"), e.owner("carol")
	key := e.ownerKey("bob-app", "client", bob)
	job, _ := e.sealedNode(carol, "carol.tv", fakenode.Options{Latency: slowRun})
	e.share("carol.tv", "stub-embed")
	e.grant(bob, "20")
	before := e.balance(bob)
	e.sealingKeys(key, "stub-embed")
	for i, h2 := range []bool{false, true} {
		ts := e.listener(h2)
		sealed, _, err := sealing.SealRequest(job.PublicKey().Bytes(), sealing.Binding{Node: "carol.tv", Model: "stub-embed"}, "image/jpeg", jpegBytes(t), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		res, body, err := upload(ts, "/v1/models/stub-embed/run", key, sealing.ContentType, sealed, slowUpload)
		if err != nil || res.StatusCode != 200 || (res.ProtoMajor == 2) != h2 || !strings.Contains(body, `"charged":1`) {
			t.Errorf("h2 %v: %v %q", h2, err, body)
		}
		n := i + 1
		if holds, settles, releases := l.counts(); holds != n || settles != n || releases != 0 || e.balance(bob) != before-credits.Micro(n)*credits.Unit {
			t.Errorf("h2 %v: %d holds, %d settled, %d released, balance %s of %s", h2, holds, settles, releases, e.balance(bob), before)
		}
	}
	e.creditsOK()
}

// slowLink is the address of a link to the hub at hubURL that carries perSec bytes a second towards the node.
func slowLink(t *testing.T, hubURL string, perSec int) string {
	u, _ := url.Parse(hubURL)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			node, err := l.Accept()
			if err != nil {
				return
			}
			hub, err := net.Dial("tcp", u.Host)
			if err != nil {
				node.Close()
				return
			}
			_ = hub.(*net.TCPConn).SetReadBuffer(64 << 10)
			go func() { _, _ = io.Copy(hub, node); hub.Close() }()
			go func() {
				defer node.Close()
				for buf := make([]byte, 64<<10); ; {
					n, err := hub.Read(buf)
					if _, werr := node.Write(buf[:n]); err != nil || werr != nil {
						return
					}
					time.Sleep(time.Duration(n) * time.Second / time.Duration(perSec))
				}
			}()
		}
	}()
	return "http://" + l.Addr().String()
}

// deadlineWriter keeps the write deadline an answer got.
type deadlineWriter struct {
	http.ResponseWriter
	at time.Time
}

func (w *deadlineWriter) SetWriteDeadline(t time.Time) error { w.at = t; return nil }

// The time to answer covers the run and, after it, the longest write to a node: a caller waits for a message that has begun.
func TestAnswerAfterCoversTheWriteToANode(t *testing.T) {
	w := &deadlineWriter{ResponseWriter: httptest.NewRecorder()}
	start := time.Now()
	until := answerAfter(w, time.Minute)
	if !w.at.Equal(until) || until.Sub(start) <= time.Minute+nodes.WriteMax {
		t.Errorf("deadline %v after the start, returned %v", w.at.Sub(start), until.Sub(start))
	}
}

// A message to a node that has begun is finished after the run's time is up. The caller waits for that, longer than the
// listener's writeSec here, and still gets its 504. How long that may take: TestAnswerAfterCoversTheWriteToANode.
func TestListenerSlowNodeLink(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Timeouts.RequestSec, c.Timeouts.WriteSec = 1, 2 })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = fakenode.Run(ctx, fakenode.Options{HubURL: slowLink(t, e.ts.URL, 4<<20), Token: e.key("tv", "node", nil, 0), Models: textModel()})
	}()
	waitFor(t, "the node", func() bool { return e.srv.Nodes().Has("stub-text") })
	key := e.key("app", "client", nil, 0)
	text := strings.Repeat("word ", 9<<20/5) // 12 MB as base64
	for _, h2 := range []bool{false, true} {
		ts := e.listener(h2)
		t0 := time.Now()
		res, answer, _, err := post(ts, "/v1/models/stub-text/run", key, text)
		if took := time.Since(t0); err != nil || res.StatusCode != 504 || !strings.Contains(answer, `"timeout"`) || took < ts.Config.WriteTimeout {
			t.Errorf("h2 %v, after %v: %v %q", h2, took, err, answer)
		}
	}
}

// A provider that takes longer than the listener's writeSec to begin its answer gives an answer, and one that never
// does a 504.
func TestListenerSlowProvider(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), "hang") {
			<-r.Context().Done()
			return
		}
		time.Sleep(1500 * time.Millisecond)
		_, _ = io.WriteString(w, `{"object":"chat.completion","choices":[]}`)
	}))
	defer up.Close()
	e := newEnv(t, func(c *config.Config) {
		c.Timeouts.WriteSec = 1
		c.OpenAI.Providers = []config.Provider{{Name: "up", BaseURL: up.URL, TimeoutSec: 3}}
		c.OpenAI.Models = map[string]config.Alias{"gpt": {Provider: "up", Model: "gpt"}}
	})
	key := e.key("app", "client", nil, 0)
	for _, h2 := range []bool{false, true} {
		ts := e.listener(h2)
		for content, want := range map[string]int{"slow": 200, "hang": 504} {
			res, body, _, err := post(ts, "/openai/v1/chat/completions", key, `{"model":"gpt","messages":[{"role":"user","content":"`+content+`"}]}`)
			if err != nil || res.StatusCode != want {
				t.Errorf("h2 %v, %s: %v %q", h2, content, err, body)
			}
		}
	}
}
