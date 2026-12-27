// SPDX-License-Identifier: Apache-2.0

package apierr

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestShouldRetryHeaderOnlyOnNotLocal(t *testing.T) {
	writers := []struct {
		name  string
		write func(http.ResponseWriter, Code, string)
		body  func(Code, string) []byte
	}{
		{"native", Write, JSON},
		{"openai", WriteOpenAI, OpenAIJSON},
		{"messages api", WriteAnthropic, AnthropicJSON},
	}
	for _, wr := range writers {
		for _, c := range all {
			rec := httptest.NewRecorder()
			wr.write(rec, c, "m")
			want := ""
			if c == NotLocal {
				want = "false"
			}
			if got := rec.Header().Get(HeaderShouldRetry); got != want {
				t.Errorf("%s %s: %s = %q, want %q", wr.name, c.Name, HeaderShouldRetry, got, want)
			}
			if rec.Code != c.Status || !bytes.Equal(rec.Body.Bytes(), wr.body(c, "m")) {
				t.Errorf("%s %s: status or body changed: %d %s", wr.name, c.Name, rec.Code, rec.Body.Bytes())
			}
		}
	}
}
