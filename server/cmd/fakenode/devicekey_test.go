// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/ecdh"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/sealing"
)

func TestLoadDeviceKeyCreatesAndKeeps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "device.key")
	k1, created, err := loadDeviceKey(path)
	if err != nil || !created {
		t.Fatalf("first load: created=%v err=%v", created, err)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode: %v %v", st.Mode(), err)
	}
	k2, created, err := loadDeviceKey(path)
	if err != nil || created {
		t.Fatalf("second load: created=%v err=%v", created, err)
	}
	if !k1.Equal(k2) {
		t.Fatal("the device key changed between loads")
	}
	// The fingerprint is the one the hub derives from a bundle signed with this key.
	b := sealing.SignEd25519(mustJobKey(t), k1, time.Now(), time.Now().Add(time.Hour))
	if got := deviceFingerprint(k1); got != b.Fingerprint() || len(got) != 64 {
		t.Fatalf("fingerprint %q, bundle %q", got, b.Fingerprint())
	}
}

func TestLoadDeviceKeyRefusesBadFiles(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{"short": "abcd\n", "nothex": strings.Repeat("zz", 32), "long": strings.Repeat("00", 33)} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := loadDeviceKey(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	p := filepath.Join(dir, "spaced")
	if err := os.WriteFile(p, []byte(" "+strings.Repeat("ab", 16)+"\n"+strings.Repeat("cd", 16)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, created, err := loadDeviceKey(p); err != nil || created {
		t.Fatalf("hex with white space: created=%v err=%v", created, err)
	}
	if _, _, err := loadDeviceKey(filepath.Join(dir, "missing-dir", "k")); err == nil {
		t.Error("a key in a missing directory was accepted")
	}
}

func mustJobKey(t *testing.T) *ecdh.PublicKey {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k.PublicKey()
}
