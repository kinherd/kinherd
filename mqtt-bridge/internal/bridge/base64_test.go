// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eclipse/paho.golang/paho"
)

// wrap breaks s into lines of n characters, as GNU base64 (76) and MIME encoders do.
func wrap(s string, n int, nl string) string {
	var b strings.Builder
	for len(s) > n {
		b.WriteString(s[:n] + nl)
		s = s[n:]
	}
	b.WriteString(s)
	return b.String()
}

// Line-wrapped base64 (GNU base64's default, MIME; sent as JSON escapes, e.g. by jq) is accepted, including a
// final line break after the = padding and spaces or tabs.
func TestRequestWrappedBase64(t *testing.T) {
	e := newEnv(t, opts{hub: classifyOK(t, jpeg)})
	b64 := base64.StdEncoding.EncodeToString(jpeg)
	for id, s := range map[string]string{
		"lf":     wrap(b64, 76, "\n") + "\n", // `base64 photo.jpg | jq -Rs`: the final newline follows the = padding
		"crlf":   wrap(b64, 76, "\r\n") + "\r\n",
		"spaces": wrap(b64, 64, " \t"),
	} {
		req, _ := json.Marshal(map[string]string{"id": id, "image": s})
		e.publish("aigw/request/bird", req)
		if r := decode(t, e.next("aigw/result/bird/"+id).payload); !r.OK {
			t.Fatalf("%s: %+v", id, r.Error)
		}
	}
	req, _ := json.Marshal(map[string]string{"id": "junk", "image": "AAAA\n!!!!"})
	e.publish("aigw/request/bird", req)
	if r := decode(t, e.next("aigw/result/bird/junk").payload); r.Error == nil || r.Error.Code != "bad_request" {
		t.Fatalf("junk: %+v", r)
	}
}

// The JSON size pre-check leaves room for the line breaks: an image exactly at the limit, wrapped with CRLF,
// is queued, not refused as too large.
func TestWrappedBase64AtLimitQueued(t *testing.T) {
	kf := filepath.Join(t.TempDir(), "hub.key")
	if err := os.WriteFile(kf, []byte(testKey), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ParseConfig([]byte(fmt.Sprintf("hub: {url: 'http://127.0.0.1:1', keyFile: %s}\nmqtt: {url: 'mqtt://127.0.0.1:1'}\nmodels: [bird]\nlimits: {maxPayloadKB: 1024}\n", kf)))
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(cfg, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	img := append(append([]byte(nil), jpeg...), bytes.Repeat([]byte{7}, 1024*1024-len(jpeg))...)
	req, _ := json.Marshal(map[string]string{"id": "big", "image": wrap(base64.StdEncoding.EncodeToString(img), 76, "\r\n")})
	b.onRequest(&paho.Publish{Topic: "aigw/request/bird", Payload: req}) // not running: a refusal finds no broker
	if len(b.jobs) != 1 {
		t.Fatal("a wrapped image at the limit was refused")
	}
	if j := <-b.jobs; !bytes.Equal(j.image, img) {
		t.Fatalf("decoded %d bytes, want %d", len(j.image), len(img))
	}
}
