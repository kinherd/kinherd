// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"testing"

	"kinherd.dev/hub/node-linux/internal/pkg"
	"kinherd.dev/hub/node-linux/internal/runtime"
)

// fakeRuntime stands in for the inference runtime: loadErr fails every load, a run takes ms and answers runErr.
type fakeRuntime struct {
	loadErr, runErr error
	ms              float64
	loads           int
}

func fakeModels(t *testing.T) *fakeRuntime {
	f := &fakeRuntime{ms: 5}
	oldLoad, oldRun := loadModel, runModel
	t.Cleanup(func() { loadModel, runModel = oldLoad, oldRun })
	loadModel = func(p *pkg.Package, o runtime.LoadOptions) (*runtime.Model, error) {
		f.loads++
		if f.loadErr != nil {
			return nil, f.loadErr
		}
		return &runtime.Model{Pkg: p, Backend: "fake", Threads: o.Threads, Notes: "gpu skipped", First: true}, nil
	}
	runModel = func(*runtime.Model, context.Context, []byte) (*runtime.Result, error) {
		if f.runErr != nil {
			return nil, f.runErr
		}
		return &runtime.Result{Labels: []runtime.Label{{Label: "cat", Score: 1}}, RunnerMs: f.ms, Timings: runtime.Timings{"invoke": f.ms, "total": f.ms}}, nil
	}
	return f
}

// What a job answers when the model refuses the photo.
func TestRunErrors(t *testing.T) {
	n, _, _ := twoKeyNode(t)
	f := fakeModels(t)
	for err, want := range map[error]int{runtime.ErrTooLarge: 413, runtime.ErrDecode: 415, errors.New("x"): 500} {
		f.runErr = err
		if code, body := run(n, "pkg-c", false); code != want {
			t.Errorf("%v: %d %s, want %d", err, code, body, want)
		}
	}
}
