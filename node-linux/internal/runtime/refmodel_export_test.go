// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"os"
	"path/filepath"
	"testing"
)

// TestExportRefModels writes the generated reference models to $AIGW_REFMODEL_OUT (skipped when unset), so other
// nodes (the Android app's assets) ship byte-identical copies:
//
//	AIGW_REFMODEL_OUT=$PWD/../app/src/main/assets/refmodels go test ./internal/runtime -run TestExportRefModels
func TestExportRefModels(t *testing.T) {
	dir := os.Getenv("AIGW_REFMODEL_OUT")
	if dir == "" {
		t.Skip("AIGW_REFMODEL_OUT not set")
	}
	for name, b := range map[string][]byte{
		RefCNNName + ".tflite":           RefCNN(),
		"aigw-ref-matmul-fp32-v1.tflite": MatmulFP32(),
		"aigw-ref-matmul-int8-v1.tflite": MatmulInt8(),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
