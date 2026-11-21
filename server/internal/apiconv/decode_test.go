// SPDX-License-Identifier: Apache-2.0

package apiconv

import (
	"errors"
	"strings"
	"testing"
)

// A body that does not decode must not echo encoding/json's text (Go package, struct and type names) to the client.
func TestDecodeErrorsHideGoInternals(t *testing.T) {
	cases := []struct {
		name string
		fn   func([]byte) (Request, error)
		body string
		want string
	}{
		{"anthropic array", func(b []byte) (Request, error) { return FromAnthropic(b, true) }, `[1,2]`, "body must be a JSON object"},
		{"anthropic syntax", func(b []byte) (Request, error) { return FromAnthropic(b, true) }, `{"model":`, "body must be a JSON object"},
		{"anthropic metadata", func(b []byte) (Request, error) { return FromAnthropic(b, true) }, `{"model":"m","max_tokens":5,"metadata":"x"}`, "metadata: wrong type"},
		{"responses array", FromResponses, `[]`, "body must be a JSON object"},
		{"responses user", FromResponses, `{"model":"m","user":5}`, "user: wrong type"},
	}
	for _, tc := range cases {
		_, err := tc.fn([]byte(tc.body))
		var e *Error
		if err == nil || !errors.As(err, &e) {
			t.Fatalf("%s: want *Error, got %v", tc.name, err)
		}
		msg := err.Error()
		if msg != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, msg, tc.want)
		}
		for _, leak := range []string{"Go ", "apiconv", "struct", "unmarshal", "json:"} {
			if strings.Contains(msg, leak) {
				t.Errorf("%s: message %q leaks %q", tc.name, msg, leak)
			}
		}
	}
}
