// SPDX-License-Identifier: Apache-2.0

package update

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

// A version that was rolled back stays away until Unblock, then it is offered again.
func TestRollbackAndUnblock(t *testing.T) {
	f := setup(t, "0.1.0")
	h := newFakeHub(t, f.priv, "0.2.0", map[string][]byte{"kinherd-node-linux-amd64": script("0.2.0")}, nil)
	f.serve(h)
	ctx := context.Background()
	c, err := f.u.Check(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s, err := f.u.Prepare(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.u.Install(s); err != nil {
		t.Fatal(err)
	}
	if err := f.u.Rollback("by hand"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(f.u.Exe); string(b) != string(script("0.1.0")) {
		t.Error("the previous binary is not back")
	}
	if _, err := f.u.Check(ctx); err == nil || !strings.Contains(err.Error(), "by hand") || !strings.Contains(err.Error(), "update --unblock") {
		t.Fatalf("check after the rollback: %v", err)
	}
	for _, want := range [][]string{{"0.2.0"}, nil} {
		if got, err := f.u.Unblock(); err != nil || !slices.Equal(got, want) {
			t.Fatalf("unblocked %v, %v; want %v", got, err, want)
		}
	}
	if c, err := f.u.Check(ctx); err != nil || c == nil || c.Manifest.Version != "0.2.0" {
		t.Fatalf("check after Unblock: %+v, %v", c, err)
	}
	if err := f.u.Rollback("again"); err == nil {
		t.Error("rolled back twice")
	}
}

// A file for another system says so; it is not "broken here" for an unknown reason.
func TestPrepareForAnotherSystem(t *testing.T) {
	f := setup(t, "0.1.0")
	// the start of a program for a machine this is not
	elf := append([]byte("\x7fELF\x02\x01\x01\x00"), make([]byte, 200)...)
	h := newFakeHub(t, f.priv, "0.2.0", map[string][]byte{"kinherd-node-linux-amd64": elf}, nil)
	f.serve(h)
	c, err := f.u.Check(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.u.Prepare(context.Background(), c)
	if !errors.Is(err, ErrBroken) || !strings.Contains(err.Error(), "for another system than linux-amd64") {
		t.Fatalf("prepare: %v", err)
	}
}
