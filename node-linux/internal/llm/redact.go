// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// homeDirsNamed are the user's home directory as named and as its real path, longest first; tests replace it.
var homeDirsNamed = func() []string {
	h, err := os.UserHomeDir()
	if err != nil || h == "" || h == "/" {
		return nil
	}
	out := []string{filepath.Clean(h)}
	if r, err := filepath.EvalSymlinks(h); err == nil && r != out[0] && r != "/" {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b string) int { return len(b) - len(a) })
	return out
}

// RedactHome replaces the user's home directory in s with "~" (where a path component ends: /Users/ann is
// redacted in /Users/ann/x, not in /Users/anna), for records that leave the machine (proof records).
func RedactHome(s string) string {
	for _, h := range homeDirsNamed() {
		var b strings.Builder
		rest := s
		for {
			i := strings.Index(rest, h)
			if i < 0 {
				b.WriteString(rest)
				break
			}
			end := i + len(h)
			if end == len(rest) || !pathChar(rest[end]) {
				b.WriteString(rest[:i])
				b.WriteString("~")
			} else {
				b.WriteString(rest[:end])
			}
			rest = rest[end:]
		}
		s = b.String()
	}
	return s
}

func pathChar(c byte) bool {
	return c == '.' || c == '_' || c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// RedactLines is RedactHome of each line, each cut to max bytes (a cut line ends in "…").
func RedactLines(lines []string, max int) []string {
	var out []string
	for _, l := range lines {
		l = RedactHome(l)
		if len(l) > max {
			l = strings.ToValidUTF8(l[:max], "") + "…"
		}
		out = append(out, l)
	}
	return out
}
