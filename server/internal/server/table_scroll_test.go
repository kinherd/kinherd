// SPDX-License-Identifier: Apache-2.0

package server

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every table in the admin pages must sit in a scroll box, or a table wider than a phone screen widens the whole
// page. The visually hidden labels (class "sr") are absolutely positioned, so the box must be positioned too;
// otherwise a label in the table escapes the box and widens the page.
func TestAdminTablesSitInScrollBoxes(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("web", "templates", "*.html"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no templates: %v", err)
	}
	tbl := regexp.MustCompile(`<table[\s>]`)
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		s := string(data)
		for _, loc := range tbl.FindAllStringIndex(s, -1) {
			before := s[max(0, loc[0]-120):loc[0]]
			if !strings.Contains(before, `class="scroll"`) && !strings.Contains(before, `class="tablewrap"`) {
				t.Errorf("%s: table at byte %d is not inside a scroll box", f, loc[0])
			}
		}
	}
}

func TestScrollBoxIsPositioned(t *testing.T) {
	for _, name := range []string{"style.css", "account.css"} {
		css, err := os.ReadFile(filepath.Join("web", "static", name))
		if err != nil {
			t.Fatal(err)
		}
		if !regexp.MustCompile(`\.scroll \{[^}]*position: relative`).Match(css) {
			t.Errorf("%s: .scroll must be position: relative, so the visually hidden labels in its tables stay inside it", name)
		}
	}
}
