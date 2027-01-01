// SPDX-License-Identifier: Apache-2.0

package update

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// argsScript is a node binary whose trial writes its arguments and TrialKeysEnv next to the binary and exits 0.
var argsScript = []byte("#!/bin/sh\nif [ \"$1\" = version ]; then echo 0.2.0; exit 0; fi\n" +
	"d=\"$(dirname \"$0\")\"\necho \"$*\" > \"$d/args\"\necho \"keys=$" + TrialKeysEnv + "\" > \"$d/env\"\nexit 0\n")

// RequireKeys reaches the trial only through TrialKeysEnv, set either way, so the trial never inherits it; the
// arguments do not change, so a version that does not know about keys (a downgrade) gets the flags it always got.
func TestTrialRequireKeys(t *testing.T) {
	t.Setenv(TrialKeysEnv, "1") // must not leak into a trial that does not require keys
	ctx := context.Background()
	f := setup(t, "0.1.0")
	f.serve(newFakeHub(t, f.priv, "0.2.0", map[string][]byte{"kinherd-node-linux-amd64": argsScript}, nil))
	c, err := f.u.Check(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s, err := f.u.Prepare(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(filepath.Dir(s.Bin), name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	args := map[bool]string{}
	for _, req := range []bool{true, false} {
		if err := f.u.Trial(ctx, s, TrialOptions{Args: []string{"--always"}, RequireKeys: req, RequireRuntime: true}); err != nil {
			t.Fatalf("RequireKeys %v: %v", req, err)
		}
		want := "keys=\n"
		if req {
			want = "keys=1\n"
		}
		if got := read("env"); got != want {
			t.Errorf("RequireKeys %v: trial saw %q, want %q", req, got, want)
		}
		args[req] = read("args")
	}
	if args[true] != args[false] {
		t.Errorf("RequireKeys changed the trial's arguments: %q vs %q", args[true], args[false])
	}
	if want := "run --always --update-trial 3m0s --update-trial-runtime\n"; args[true] != want {
		t.Errorf("trial arguments %q, want %q", args[true], want)
	}
}
