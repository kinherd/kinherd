// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A pepper file that is named but cannot be used stops the start: the hub would otherwise fall back to a pepper of
// its own and every stored key would stop matching.
func TestKeyPepperFileMustBeReadable(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty")
	os.WriteFile(empty, []byte(" \n"), 0o600)
	for name, f := range map[string]string{
		"missing":   filepath.Join(dir, "nope"),
		"directory": dir,
		"empty":     empty,
	} {
		_, err := Load("", envMap(map[string]string{"AIGW_KEY_PEPPER_FILE": f}))
		if err == nil || !strings.Contains(err.Error(), "AIGW_KEY_PEPPER_FILE") {
			t.Errorf("%s: err = %v, want an AIGW_KEY_PEPPER_FILE error", name, err)
		}
	}
	// AIGW_KEY_PEPPER set directly wins; the file is not read then.
	if c, err := Load("", envMap(map[string]string{"AIGW_KEY_PEPPER": "direct", "AIGW_KEY_PEPPER_FILE": filepath.Join(dir, "nope")})); err != nil || c.KeyPepper != "direct" {
		t.Errorf("direct pepper: %q %v", c.KeyPepper, err)
	}
	// Neither set: no error, the hub keeps its first-run pepper in the data directory (cmd/server).
	if c, err := Load("", envMap(nil)); err != nil || c.KeyPepper != "" {
		t.Errorf("no pepper: %q %v", c.KeyPepper, err)
	}
}
