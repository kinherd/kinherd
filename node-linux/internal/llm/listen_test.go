// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The Linux node opens no port of its own: its only listener is llama-server on loopback (docs/REVOCATION.md,
// *Local access*). Jobs arrive over the outbound hub link only, so nothing on the LAN can reach a model without the
// hub. This scans the node's Go sources for listening calls; the one allowed is the loopback port probe below.
func TestNoListenerBeyondLoopback(t *testing.T) {
	listen := regexp.MustCompile(`\b(net\.Listen[A-Za-z]*|tls\.Listen|http\.ListenAndServe[A-Za-z]*|http\.Serve[A-Za-z]*|net\.ListenPacket)\(`)
	allowed := map[string]string{filepath.Join("internal", "llm", "server.go"): `net.Listen("tcp", "127.0.0.1:0")`}
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		for _, line := range strings.Split(string(b), "\n") {
			if !listen.MatchString(line) || strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			if ok := allowed[rel]; ok == "" || !strings.Contains(line, ok) {
				t.Errorf("%s listens: %s", rel, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	a := Config{ID: "m", Model: "/m.gguf"}.args(1234)
	if i := slices.Index(a, "--host"); i < 0 || a[i+1] != "127.0.0.1" {
		t.Fatalf("llama-server args: %v", a)
	}
}
