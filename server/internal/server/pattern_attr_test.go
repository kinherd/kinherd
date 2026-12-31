// SPDX-License-Identifier: Apache-2.0

package server

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

// A pattern attribute is compiled with the RegExp v flag in Chrome 112+, where an unescaped "-" at the end of a
// character class is a syntax error: the browser then drops the pattern and shows a console error. Every pattern in
// the dashboard and account templates must escape it (\-).
func TestTemplatePatternsCompileInBrowsers(t *testing.T) {
	attr := regexp.MustCompile(`pattern="([^"]*)"`)
	var files []string
	for _, glob := range []string{"web/templates/*.html", "web/account/*.html"} {
		m, err := fs.Glob(webFS, glob)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	if len(files) == 0 {
		t.Fatal("no templates found")
	}
	for _, f := range files {
		src, err := fs.ReadFile(webFS, f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range attr.FindAllStringSubmatch(string(src), -1) {
			p := m[1]
			if strings.Contains(p, "-]") && !strings.Contains(p, `\-]`) {
				t.Errorf("%s: pattern %q has an unescaped - before ] (invalid with the v flag; write \\-)", f, p)
			}
		}
	}
}
