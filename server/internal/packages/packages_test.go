// SPDX-License-Identifier: Apache-2.0

package packages

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/signing"
)

// Fixture builds a signed package: manifest.json (signed by priv), the model bytes and optionally labels.
func Fixture(t testing.TB, priv ed25519.PrivateKey, id, version string, model []byte, labels bool) map[string][]byte {
	t.Helper()
	return fixture(t, priv, id, version, model, labels, nil)
}

func hexSum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// fixture can edit the manifest (as a generic map) before it is signed.
func fixture(t testing.TB, priv ed25519.PrivateKey, id, version string, model []byte, labels bool, edit func(m map[string]any, files map[string][]byte)) map[string][]byte {
	t.Helper()
	sum := sha256.Sum256(model)
	m := map[string]any{"schema": 1, "id": id, "version": version, "task": "image-embedding", "file": "model.tflite",
		"sha256": hex.EncodeToString(sum[:]), "runtime": "litert", "accelerators": []any{"npu", "cpu"}, "memoryMB": 40,
		"input":  map[string]any{"kind": "image", "size": 224, "preprocess": "center-crop", "layout": "NHWC", "dtype": "uint8"},
		"output": map[string]any{"kind": "embedding", "dim": 768}}
	files := map[string][]byte{"model.tflite": model}
	if labels {
		files["labels.txt"] = []byte("cat\ndog\n")
		m["task"] = "image-classification"
		m["output"] = map[string]any{"kind": "labels", "topK": 5, "labels": "labels.txt", "labelsSha256": hexSum(files["labels.txt"])}
	}
	if edit != nil {
		edit(m, files)
	}
	doc, _ := signing.Normalize(m)
	if priv != nil {
		if _, err := signing.Sign(doc.(map[string]any), priv); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := json.MarshalIndent(doc, "", "  ")
	files["manifest.json"] = b
	return files
}

func newStore(t *testing.T) (*Store, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, _ := signing.GenerateKey()
	s, err := New(t.TempDir(), signing.NewKeyring(pub), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	return s, priv
}

func commit(t *testing.T, s *Store, files map[string][]byte, replace bool) (*Package, error) {
	t.Helper()
	u, err := s.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range files {
		if err := u.Add(name, bytes.NewReader(b)); err != nil {
			u.Abort()
			return nil, err
		}
	}
	return u.Commit(replace)
}

func TestCommitVerifyListOpenDelete(t *testing.T) {
	s, priv := newStore(t)
	model := bytes.Repeat([]byte("tflite"), 1000)
	p, err := commit(t, s, Fixture(t, priv, "mobilenet-v2-int8", "1.0.0", model, true), false)
	if err != nil {
		t.Fatal(err)
	}
	if p.KeyID == "" || len(p.Files) != 3 || p.Size == 0 {
		t.Fatalf("package: %+v", p)
	}
	if _, err := commit(t, s, Fixture(t, priv, "mobilenet-v2-int8", "1.0.0", model, true), false); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate version: %v", err)
	}
	if _, err := commit(t, s, Fixture(t, priv, "mobilenet-v2-int8", "1.0.0", model, false), true); err != nil {
		t.Fatalf("replace: %v", err)
	}
	list, _ := s.List()
	if len(list) != 1 || len(list[0].Files) != 2 {
		t.Fatalf("list after replace: %+v", list)
	}
	fh, f, err := s.Open("mobilenet-v2-int8", "1.0.0", "model.tflite")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(fh)
	fh.Close()
	sum := sha256.Sum256(model)
	if !bytes.Equal(got, model) || f.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatal("stored file differs")
	}
	for _, bad := range [][3]string{{"mobilenet-v2-int8", "1.0.0", ".index.json"}, {"mobilenet-v2-int8", "..", "manifest.json"}, {"../x", "1", "a"}} {
		if _, _, err := s.Open(bad[0], bad[1], bad[2]); err == nil {
			t.Errorf("opened %v", bad)
		}
	}
	if err := s.Delete("mobilenet-v2-int8", "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.List(); len(list) != 0 {
		t.Fatal("not deleted")
	}
}

// A replace that cannot put the new version in place leaves the old one there; one cut off in between is undone at
// the next start.
func TestReplaceKeepsTheOldVersion(t *testing.T) {
	s, priv := newStore(t)
	if _, err := commit(t, s, Fixture(t, priv, "m", "1", []byte("old"), true), false); err != nil {
		t.Fatal(err)
	}
	dst, old := filepath.Join(s.dir, "m", "1"), filepath.Join(s.dir, ".tmp", "old@m@1")
	if err := swap(filepath.Join(s.dir, ".tmp", "gone"), dst, old); err == nil {
		t.Fatal("a missing new version was moved")
	}
	if p, err := s.Get("m", "1"); err != nil || len(p.Files) != 3 {
		t.Fatalf("after the failed replace: %v", err)
	}
	if err := os.Rename(dst, old); err != nil { // the hub stopped here
		t.Fatal(err)
	}
	if s, err := New(s.dir, s.keys, 0); err != nil {
		t.Fatal(err)
	} else if p, err := s.Get("m", "1"); err != nil || len(p.Files) != 3 {
		t.Fatalf("after the next start: %v", err)
	}
	if err := os.MkdirAll(old, 0o750); err != nil { // the hub stopped after the new version was in place
		t.Fatal(err)
	}
	if _, err := New(s.dir, s.keys, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("the replaced version is still there: %v", err)
	}
}

func TestRejects(t *testing.T) {
	s, priv := newStore(t)
	_, stranger, _ := signing.GenerateKey()
	model := []byte("model bytes")
	cases := map[string]map[string][]byte{}
	cases["unsigned"] = Fixture(t, nil, "m", "1", model, false)
	cases["untrusted key"] = Fixture(t, stranger, "m", "1", model, false)
	wrong := Fixture(t, priv, "m", "1", model, false)
	wrong["model.tflite"] = []byte("other bytes")
	cases["sha256 mismatch"] = wrong
	tampered := Fixture(t, priv, "m", "1", model, false)
	tampered["manifest.json"] = bytes.Replace(tampered["manifest.json"], []byte(`"memoryMB": 40`), []byte(`"memoryMB": 41`), 1)
	cases["tampered manifest"] = tampered
	stray := Fixture(t, priv, "m", "1", model, false)
	stray["evil.sh"] = []byte("#!/bin/sh")
	cases["stray file"] = stray
	missing := Fixture(t, priv, "m", "1", model, true)
	delete(missing, "labels.txt")
	cases["missing labels"] = missing
	cases["bad version"] = Fixture(t, priv, "m", "../1", model, false)
	cases["labels without hash"] = fixture(t, priv, "m", "1", model, true, func(m map[string]any, _ map[string][]byte) {
		delete(m["output"].(map[string]any), "labelsSha256")
	})
	cases["labels swapped"] = fixture(t, priv, "m", "1", model, true, func(_ map[string]any, f map[string][]byte) { f["labels.txt"] = []byte("evil\n") })
	cases["listed file missing"] = fixture(t, priv, "m", "1", model, false, func(m map[string]any, _ map[string][]byte) {
		m["files"] = []any{map[string]any{"name": "vocab.txt", "sha256": hexSum([]byte("v"))}}
	})
	cases["files contradicts sha256"] = fixture(t, priv, "m", "1", model, false, func(m map[string]any, _ map[string][]byte) {
		m["files"] = []any{map[string]any{"name": "model.tflite", "sha256": hexSum([]byte("other"))}}
	})
	cases["listed file tampered"] = fixture(t, priv, "m", "1", model, false, func(m map[string]any, f map[string][]byte) {
		m["files"] = []any{map[string]any{"name": "vocab.txt", "sha256": hexSum([]byte("v"))}}
		f["vocab.txt"] = []byte("w")
	})
	for name, files := range cases {
		if _, err := commit(t, s, files, false); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	u, _ := s.Begin()
	defer u.Abort()
	for _, n := range []string{"../x", ".hidden", "a/b", ""} {
		if err := u.Add(n, strings.NewReader("x")); err == nil {
			t.Errorf("file name %q accepted", n)
		}
	}
	if err := u.Add("big.bin", bytes.NewReader(make([]byte, 2<<20))); err == nil {
		t.Error("file over the size limit accepted")
	}
}

// A package that no node would take is refused at the upload, a replace included; one stored before that rule stays.
func TestIncompletePackage(t *testing.T) {
	s, priv := newStore(t)
	model := []byte("model")
	whole := Fixture(t, priv, "m", "1", model, false)
	half := fixture(t, priv, "m", "1", model, false, func(m map[string]any, _ map[string][]byte) { delete(m, "input") })
	if _, err := commit(t, s, half, false); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "input: object required") {
		t.Fatalf("new: %v", err)
	}
	if _, err := commit(t, s, whole, false); err != nil {
		t.Fatal(err)
	}
	if _, err := commit(t, s, half, true); !errors.Is(err, ErrInvalid) {
		t.Fatalf("replace: %v", err)
	}
	if p, err := s.Get("m", "1"); err != nil || !bytes.Equal(p.Manifest, whole["manifest.json"]) {
		t.Fatalf("after the refused replace: %v", err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, "m", "1", ManifestName), half["manifest.json"], 0o600); err != nil {
		t.Fatal(err)
	}
	if p, err := s.Get("m", "1"); err != nil || !bytes.Equal(p.Manifest, half["manifest.json"]) {
		t.Fatalf("stored: %v", err)
	} else if _, _, err := Verify(s.keys, p.Manifest); err != nil {
		t.Fatalf("stored: %v", err)
	}
}

func TestFilesList(t *testing.T) {
	s, priv := newStore(t)
	model := []byte("model")
	files := fixture(t, priv, "m", "1", model, true, func(m map[string]any, f map[string][]byte) {
		f["vocab.txt"] = []byte("v")
		m["files"] = []any{map[string]any{"name": "model.tflite", "sha256": hexSum(model)}, map[string]any{"name": "labels.txt", "sha256": hexSum(f["labels.txt"])},
			map[string]any{"name": "vocab.txt", "sha256": hexSum(f["vocab.txt"])}}
	})
	p, err := commit(t, s, files, false)
	if err != nil || len(p.Files) != 4 {
		t.Fatalf("files list: %v %+v", err, p)
	}
	// labels covered by files[] alone (no labelsSha256) is enough
	files = fixture(t, priv, "m", "2", model, true, func(m map[string]any, f map[string][]byte) {
		delete(m["output"].(map[string]any), "labelsSha256")
		m["files"] = []any{map[string]any{"name": "labels.txt", "sha256": hexSum(f["labels.txt"])}}
	})
	if _, err := commit(t, s, files, false); err != nil {
		t.Fatalf("labels via files[]: %v", err)
	}
}

func tarOf(t *testing.T, files map[string][]byte, dir string) []byte {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	if dir != "" {
		_ = tw.WriteHeader(&tar.Header{Name: dir + "/", Typeflag: tar.TypeDir, Mode: 0o755})
	}
	for n, c := range files {
		if dir != "" {
			n = dir + "/" + n
		}
		_ = tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(c)), Typeflag: tar.TypeReg})
		_, _ = tw.Write(c)
	}
	_ = tw.WriteHeader(&tar.Header{Name: "._junk", Mode: 0o644, Typeflag: tar.TypeReg}) // macOS metadata: skipped
	_ = tw.Close()
	return b.Bytes()
}

func TestArchives(t *testing.T) {
	s, priv := newStore(t)
	files := Fixture(t, priv, "m", "1", []byte("model"), true)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write(tarOf(t, files, "m"))
	_ = zw.Close()
	var zb bytes.Buffer
	z := zip.NewWriter(&zb)
	for n, c := range files {
		w, _ := z.Create("pkg/" + n)
		_, _ = w.Write(c)
	}
	_ = z.Close()
	for name, archive := range map[string][]byte{"tar": tarOf(t, files, ""), "tar in a dir": tarOf(t, files, "m"), "tar.gz": gz.Bytes(), "zip": zb.Bytes()} {
		u, _ := s.Begin()
		if err := u.AddArchive(bytes.NewReader(archive)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := u.Commit(true); err != nil {
			t.Fatalf("%s: commit: %v", name, err)
		}
	}
	u, _ := s.Begin()
	defer u.Abort()
	if err := u.AddArchive(strings.NewReader("not an archive at all")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("garbage: %v", err)
	}
	var nested bytes.Buffer
	tw := tar.NewWriter(&nested)
	_ = tw.WriteHeader(&tar.Header{Name: "a/b/c", Size: 1, Mode: 0o644, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("x"))
	_ = tw.Close()
	u2, _ := s.Begin()
	defer u2.Abort()
	if err := u2.AddArchive(&nested); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nested: %v", err)
	}
}
