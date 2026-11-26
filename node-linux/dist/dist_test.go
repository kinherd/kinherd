// SPDX-License-Identifier: Apache-2.0

package dist

import (
	"strings"
	"testing"
)

func TestUnitFor(t *testing.T) {
	plain := UnitFor("/bin/kinherd-node", false, 512)
	if !strings.Contains(plain, "ExecStart=/bin/kinherd-node run") || !strings.Contains(plain, "MemoryMax=1536M") {
		t.Fatalf("plain unit:\n%s", plain)
	}
	llm := UnitFor("/bin/kinherd-node", true, 512)
	if !strings.Contains(llm, "MemoryHigh=426M\n") || !strings.Contains(llm, "MemoryMax=512M\n") || strings.Contains(llm, "1536M") {
		t.Fatalf("llm unit:\n%s", llm)
	}
	if !strings.Contains(llm, "MemoryLow=256M\n") || strings.Contains(plain, "MemoryLow") {
		t.Fatalf("MemoryLow:\n%s", llm)
	}
	if u := UnitFor("/bin/kinherd-node", true, 2048); !strings.Contains(u, "MemoryMax=2048M\n") {
		t.Fatalf("nodeMemoryMaxMB 2048:\n%s", u)
	}
}

func TestLaunchAgent(t *testing.T) {
	p := LaunchAgent("/Users/a&b/.local/bin/kinherd-node", "/Users/a&b/Library/Logs/kinherd-node.log")
	for _, want := range []string{"<string>" + LaunchdLabel + "</string>", "<string>/Users/a&amp;b/.local/bin/kinherd-node</string>",
		"<string>run</string>", "<key>ProcessType</key><string>Background</string>", "<key>Nice</key><integer>19</integer>"} {
		if !strings.Contains(p, want) {
			t.Fatalf("plist lacks %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "--always") {
		t.Fatal("the launch agent must keep the guest policy")
	}
}
