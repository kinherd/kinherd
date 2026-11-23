// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

// Each access-log line carries "path" exactly once, with the real request path; how the request was served is "route".
func TestRequestLogPathOnce(t *testing.T) {
	for name, mk := range map[string]func(*testing.T) *env{
		"normal": func(t *testing.T) *env { return newEnv(t, nil) },
		"hosted": hostedEnv,
	} {
		t.Run(name, func(t *testing.T) {
			e := mk(t)
			var buf bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
			defer slog.SetDefault(old)
			e.do("GET", "/updates/manifest.json", "", nil)
			found := false
			for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
				if !strings.Contains(line, `"msg":"request"`) {
					continue
				}
				found = true
				if n := strings.Count(line, `"path":`); n != 1 {
					t.Fatalf(`"path" appears %d times: %s`, n, line)
				}
				var m map[string]any
				if err := json.Unmarshal([]byte(line), &m); err != nil {
					t.Fatal(err)
				}
				if m["path"] != "/updates/manifest.json" {
					t.Fatalf("path = %v: %s", m["path"], line)
				}
			}
			if !found {
				t.Fatalf("no request line in %q", buf.String())
			}
		})
	}
}
