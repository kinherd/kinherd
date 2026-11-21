// SPDX-License-Identifier: Apache-2.0

// Package dist embeds the files the node installs (the systemd user unit).
package dist

import (
	_ "embed"
	"strings"
)

//go:embed kinherd-node.service
var unit string

// Unit is the systemd user unit with ExecStart pointing at binary.
func Unit(binary string) string { return strings.ReplaceAll(unit, "@BINARY@", binary) }

// LLM memory caps: llama-server runs inside the unit's cgroup, so a node with chat models (config.json "llm")
// gets a larger cap (docs/LLM.md).
const (
	LLMMemoryHigh = "5G"
	LLMMemoryMax  = "6G"
)

// UnitFor is Unit, with the LLM memory caps when the node runs chat models.
func UnitFor(binary string, llm bool) string {
	u := Unit(binary)
	if llm {
		u = strings.Replace(u, "MemoryHigh=1280M", "MemoryHigh="+LLMMemoryHigh, 1)
		u = strings.Replace(u, "MemoryMax=1536M", "MemoryMax="+LLMMemoryMax, 1)
	}
	return u
}

// LaunchdLabel is the macOS launch agent's label (and the plist's file name without .plist).
const LaunchdLabel = "dev.kinherd.node"

// LegacyLaunchdSuffix ends the label of launch agents written before the rename to Kinherd ("<reverse domain>.aigw-node");
// `kinherd-node install` boots out and removes such an agent, matched by this suffix, before it loads the new one.
const LegacyLaunchdSuffix = ".aigw-node"

// LaunchAgent is the macOS launchd user agent (~/Library/LaunchAgents/dev.kinherd.node.plist): it runs
// `kinherd-node run` at login and after a crash, as a background process (low CPU and I/O priority, the closest
// launchd has to the systemd unit's idle scheduling), with its output in logPath. The guest policy is the node's
// own, unchanged: no --always.
func LaunchAgent(binary, logPath string) string {
	esc := func(s string) string {
		r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;")
		return r.Replace(s)
	}
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<!-- Kinherd model node (node-linux/README.md); written by kinherd-node install -->
<plist version="1.0">
<dict>
  <key>Label</key><string>` + LaunchdLabel + `</string>
  <key>ProgramArguments</key>
  <array>
    <string>` + esc(binary) + `</string>
    <string>run</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
  <key>ThrottleInterval</key><integer>15</integer>
  <key>ProcessType</key><string>Background</string>
  <key>LowPriorityIO</key><true/>
  <key>Nice</key><integer>19</integer>
  <key>Umask</key><integer>63</integer>
  <key>StandardOutPath</key><string>` + esc(logPath) + `</string>
  <key>StandardErrorPath</key><string>` + esc(logPath) + `</string>
</dict>
</plist>
`
}
