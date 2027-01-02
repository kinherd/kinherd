// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A refusal whose cause may pass is tried again at the next resume, and only then; while paused the status keeps
// the reason. A wrong digest and a sandbox that does not contain llama-server stay refused.
func TestPassingRefusalRetriedOnResume(t *testing.T) {
	oldPlan, oldPrep, oldPT, oldStall, oldMapped, oldVerify := planHook, prepareHook, planTimeout, hashStall, mappedFiles, verifyRunning
	reset := func() {
		planHook, prepareHook, planTimeout, hashStall, mappedFiles, verifyRunning = oldPlan, oldPrep, oldPT, oldStall, oldMapped, oldVerify
	}
	defer reset()
	for _, x := range []struct {
		name, reason string
		c            Config
		setUp        func(t *testing.T, bad *atomic.Bool, tries *atomic.Int32)
		retried      bool
	}{
		{name: "planning too slow", reason: "did not finish within", retried: true, setUp: func(t *testing.T, bad *atomic.Bool, tries *atomic.Int32) {
			planTimeout = 200 * time.Millisecond
			planHook = func() {
				for tries.Add(1); bad.Load(); { // until the start is refused
					time.Sleep(10 * time.Millisecond)
				}
			}
		}},
		{name: "no progress while hashing", reason: "no progress for", retried: true, setUp: func(t *testing.T, bad *atomic.Bool, tries *atomic.Int32) {
			hashStall = 200 * time.Millisecond
			prepareHook = func(*progress) {
				for tries.Add(1); bad.Load(); {
					time.Sleep(10 * time.Millisecond)
				}
			}
		}},
		{name: "loaded files not listed", reason: "cannot check the files", retried: true, setUp: func(t *testing.T, bad *atomic.Bool, tries *atomic.Int32) {
			mappedFiles = func(context.Context, int) ([]mapping, error) {
				if tries.Add(1); bad.Load() {
					return nil, errNoMaps
				}
				return nil, nil
			}
		}},
		{name: "wrong digest", reason: "sha256 mismatch", c: Config{SHA256: Hashes{digest("other")}}, setUp: func(t *testing.T, bad *atomic.Bool, tries *atomic.Int32) {
			prepareHook = func(*progress) { tries.Add(1) }
		}},
		{name: "not contained", reason: "is not contained", c: Config{Sandbox: SandboxRequire}, setUp: func(t *testing.T, bad *atomic.Bool, tries *atomic.Int32) {
			checksRunning = func(*sandboxed) bool { return true } // macLike puts it back
			verifyRunning = func(int, SandboxStatus, sandboxPlan, []string) (ok, missing, failed []string) {
				if tries.Add(1); bad.Load() {
					return nil, []string{"gap"}, []string{"gap"}
				}
				return nil, nil, nil
			}
		}},
	} {
		t.Run(x.name, func(t *testing.T) {
			defer reset()
			macLike(t)
			var bad atomic.Bool
			var tries atomic.Int32
			bad.Store(true)
			x.setUp(t, &bad, &tries)
			d := tempDir(t)
			x.c.ID, x.c.Model = "m", writeFile(t, filepath.Join(d, "m.gguf"), "weights")
			s, cancel := startFake(t, x.c, filepath.Join(d, "state", PinFileName))
			defer cancel()
			refused := func(st Status) bool { return strings.Contains(st.Error, x.reason) && st.PID == 0 }
			waitFor(t, s, "refused", func(st Status) bool { return st.State == StateError && refused(st) })
			planTimeout, hashStall = oldPT, oldStall // the short limit is for the start that has to fail
			bad.Store(false)
			time.Sleep(50 * time.Millisecond)
			if n := tries.Load(); n != 1 || s.Status().State != StateError {
				t.Fatalf("tried %d times without a resume: %+v", n, s.Status())
			}
			s.SetActive(false)
			if !x.retried {
				s.SetActive(true)
				time.Sleep(200 * time.Millisecond)
				if n := tries.Load(); n != 1 || s.Status().State != StateError || !refused(s.Status()) {
					t.Fatalf("tried %d times: %+v", n, s.Status())
				}
				return
			}
			waitFor(t, s, "paused with the reason", func(st Status) bool { return st.State == StateUnloaded && refused(st) })
			if !s.Broken() {
				t.Error("paused after a refused start: not broken")
			}
			s.SetActive(true)
			waitFor(t, s, "loaded", func(st Status) bool { return st.State == StateLoaded && st.Error == "" })
			s.SetActive(false)
			waitFor(t, s, "paused, no reason left", func(st Status) bool { return st.State == StateUnloaded && st.Error == "" })
			if s.Broken() {
				t.Error("paused after it was loaded: broken")
			}
		})
	}
}

// A file system step that still hangs is not joined by a second one at each resume; the model starts once it
// returned.
func TestHungStepNotRepeated(t *testing.T) {
	oldPlan, oldPT := planHook, planTimeout
	defer func() { planHook, planTimeout = oldPlan, oldPT }()
	macLike(t)
	hang := make(chan struct{})
	var tries atomic.Int32
	planHook = func() { tries.Add(1); <-hang }
	planTimeout = 200 * time.Millisecond
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s, cancel := startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName))
	defer cancel()
	waitState(t, s, StateError)
	for range 3 {
		s.SetActive(false)
		waitState(t, s, StateUnloaded)
		s.SetActive(true)
		waitState(t, s, StateError)
	}
	if n := tries.Load(); n != 1 || !strings.Contains(s.Status().Error, "did not finish within") {
		t.Fatalf("%d steps hang: %+v", n, s.Status())
	}
	close(hang)
	waitState(t, s, StateLoaded)
}
