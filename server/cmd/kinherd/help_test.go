// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"errors"
	"flag"
	"strings"
	"testing"
)

func TestVersion(t *testing.T) {
	for _, a := range []string{"version", "-version", "--version"} {
		if out, err := aigw(t, a); err != nil || !strings.HasPrefix(out, "dev ") || strings.Count(out, "\n") != 1 {
			t.Errorf("%s: %v %q", a, err, out)
		}
	}
}

// Help that was asked for goes to stdout without an error, in every spelling, and holds the command's own lines.
func TestHelp(t *testing.T) {
	for cmd, want := range map[string][]string{
		"":                 {"  keygen ", "  import ", "kinherd help <command>"},
		"sign":             {"sign     -key NAME.key", "-hash"},
		"verify":           {"verify   [-pub", "-dev"},
		"trust":            {"trust    new", "trust    push"},
		"trust list":       {"trust list", "-hub string"},
		"revoke new":       {"revoke   new", "-serial"},
		"release manifest": {"release  manifest", "write DIR/release.json", "-version-code"},
		"package push":     {"package  push", "-replace"},
		"recipe match":     {"recipe   match", "-adb"},
		"device add":       {"device   add", "-apk"},
		"import":           {"import   [-keep-limits] FILE", "-keep-limits"},
	} {
		words := strings.Fields(cmd)
		first := ""
		for _, args := range [][]string{append([]string{"help"}, words...), append(append([]string{}, words...), "-h"), append(append([]string{}, words...), "--help")} {
			var stdout, stderr bytes.Buffer
			if err := run(args, &stdout, &stderr); err != nil || stderr.Len() > 0 {
				t.Errorf("%v: %v, stderr %q", args, err, stderr.String())
			}
			out := stdout.String()
			for _, w := range want {
				if !strings.Contains(out, w) {
					t.Errorf("%v: no %q in\n%s", args, w, out)
				}
			}
			if cmd != "" && strings.Contains(out, "  keygen ") {
				t.Errorf("%v: the general page\n%s", args, out)
			}
			if first == "" {
				first = out
			} else if out != first {
				t.Errorf("%v differs from kinherd help %s:\n%s", args, cmd, out)
			}
		}
	}
	// No command at all, and an unknown one, are errors.
	var stdout, stderr bytes.Buffer
	if err := run(nil, &stdout, &stderr); !errors.Is(err, flag.ErrHelp) || stdout.Len() > 0 || stderr.Len() == 0 {
		t.Errorf("no command: %v", err)
	}
	if _, err := aigw(t, "nope", "-h"); err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Errorf("unknown command: %v", err)
	}
}
