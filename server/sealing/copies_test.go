// SPDX-License-Identifier: Apache-2.0

package sealing

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// The trust and revocation vectors, and the code that reads old setting names, exist in every module that uses
// them. A copy that is missing or differs by a byte fails here. TestCopiesIdentical does the same for sealing.
func TestVectorCopiesIdentical(t *testing.T) {
	for _, files := range [][]string{ // the original first
		{"server/internal/trustupdate/testdata/trust-update-vector.json", "node-linux/internal/trust/testdata/trust-update-vector.json",
			"app/src/test/resources/trust-update-vector.json"},
		{"server/internal/revocation/testdata/revocations-vector.json", "node-linux/internal/trust/testdata/revocations-vector.json",
			"app/src/test/resources/revocations-vector.json"},
		{"app/src/test/resources/hub-signed-recipe.json", "node-linux/internal/trust/testdata/hub-signed-recipe.json"},
		{"server/seed/keys/dev-publisher.pub", "node-linux/internal/trust/testdata/dev-publisher.pub"},
		{"server/internal/envcompat/envcompat.go", "node-linux/internal/envcompat/envcompat.go", "mqtt-bridge/internal/envcompat/envcompat.go"},
	} {
		var want []byte
		for i, f := range files {
			b, err := os.ReadFile(filepath.Join("..", "..", f))
			if err != nil {
				t.Error(err)
			} else if i == 0 {
				want = b
			} else if !bytes.Equal(b, want) {
				t.Errorf("%s differs from %s", f, files[0])
			}
		}
	}
}
