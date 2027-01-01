// SPDX-License-Identifier: Apache-2.0

package server

import (
	"regexp"
	"strings"
	"testing"
)

// The dashboard, the account pages and the public registry have one set of colours; account.css is the reference.
func TestOnePalette(t *testing.T) {
	tokens := func(file string) (light, dark map[string]string) {
		b, err := webFS.ReadFile(file)
		if err != nil {
			b, err = publicFS.ReadFile(file)
		}
		if err != nil {
			t.Fatal(err)
		}
		roots := regexp.MustCompile(`(?s):root \{(.*?)\}`).FindAllStringSubmatch(string(b), -1)
		if len(roots) != 2 {
			t.Fatalf("%s: %d palettes, want light and dark", file, len(roots))
		}
		set := func(s string) map[string]string {
			m := map[string]string{}
			for _, x := range regexp.MustCompile(`--([a-z-]+): ([^;]+);`).FindAllStringSubmatch(s, -1) {
				m[x[1]] = x[2]
			}
			return m
		}
		rest := strings.ReplaceAll(strings.ReplaceAll(string(b), roots[0][1], ""), roots[1][1], "")
		if c := regexp.MustCompile(`#[0-9a-f]{6}\b`).FindString(rest); c != "" && file != "web/static/account.css" {
			t.Errorf("%s: %s outside the palette", file, c)
		}
		return set(roots[0][1]), set(roots[1][1])
	}
	wantL, wantD := tokens("web/static/account.css")
	same := map[string]string{"neutral-bg": "subtle", "works": "ok", "tweaks": "warn", "fails": "bad"}
	for _, file := range []string{"web/static/style.css", "web/public/registry.css"} {
		light, dark := tokens(file)
		for mode, c := range map[string][2]map[string]string{"light": {light, wantL}, "dark": {dark, wantD}} {
			if len(c[0]) < 9 {
				t.Errorf("%s %s: only %d colours", file, mode, len(c[0]))
			}
			for name, v := range c[0] {
				ref := name
				if same[name] != "" {
					ref = same[name]
				}
				if v != c[1][ref] {
					t.Errorf("%s %s: --%s is %s, account.css has %s", file, mode, name, v, c[1][ref])
				}
			}
		}
	}
}
