// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// A node that still runs with an old pairing changes nothing: not a newer one, not one that was forgotten.
func TestUpdateCredentials(t *testing.T) {
	p := Paths{Config: t.TempDir()}
	rename := func(name string) func(*Credentials) { return func(c *Credentials) { c.NodeName = name } }
	if err := SaveCredentials(p, &Credentials{Token: "old", NodeName: "a", HubName: "hub"}); err != nil {
		t.Fatal(err)
	}
	if err := UpdateCredentials(p, "old", rename("b")); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadCredentials(p); err != nil || c.NodeName != "b" || c.HubName != "hub" || c.Token != "old" {
		t.Fatalf("own pairing: %+v, %v", c, err)
	}
	if err := SaveCredentials(p, &Credentials{Token: "new", NodeName: "c"}); err != nil {
		t.Fatal(err)
	}
	if err := UpdateCredentials(p, "old", rename("b")); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadCredentials(p); err != nil || c.NodeName != "c" || c.Token != "new" {
		t.Fatalf("newer pairing: %+v, %v", c, err)
	}
	for range 2 { // the second time there is none
		if err := RemoveCredentials(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := UpdateCredentials(p, "new", rename("b")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(p.Config, "credentials.json")); !os.IsNotExist(err) {
		t.Fatalf("the forgotten pairing is back: %v", err)
	}
}

// Changes from several writers at once all count, and a new pairing is never lost to one of them.
func TestUpdateCredentialsConcurrently(t *testing.T) {
	p := Paths{Config: t.TempDir()}
	if err := SaveCredentials(p, &Credentials{Token: "old"}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			if err := UpdateCredentials(p, "old", func(c *Credentials) { c.NodeName += "x" }); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if c, err := LoadCredentials(p); err != nil || len(c.NodeName) != 40 {
		t.Fatalf("%+v, %v", c, err)
	}
	for i := range 40 {
		wg.Go(func() { _ = UpdateCredentials(p, "old", func(c *Credentials) { c.NodeName = fmt.Sprint(i) }) })
	}
	if err := SaveCredentials(p, &Credentials{Token: "new"}); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if c, err := LoadCredentials(p); err != nil || c.Token != "new" {
		t.Fatalf("%+v, %v", c, err)
	}
}
