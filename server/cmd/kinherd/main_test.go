// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/server"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/store"
)

func aigw(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out, errb bytes.Buffer
	err := run(args, &out, &errb)
	return out.String() + errb.String(), err
}

const recipeYAML = `# test recipe
schema: 1
id: test-box
version: 1
title: Test box
match: {manufacturer: Example, model: Fake Node}
node: {adapter: linux}
`

func TestKeygenSignVerifyRoundTrip(t *testing.T) {
	dir := t.TempDir()
	out, err := aigw(t, "keygen", "-out", dir, "-name", "pub")
	if err != nil || !strings.Contains(out, "keyId") {
		t.Fatalf("keygen: %v %s", err, out)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "pub.key")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("private key mode %v", fi.Mode())
	}
	if _, err := aigw(t, "keygen", "-out", dir, "-name", "pub"); err == nil {
		t.Fatal("keygen overwrote an existing key")
	}
	key, pub := filepath.Join(dir, "pub.key"), filepath.Join(dir, "pub.pub")

	rf := filepath.Join(dir, "recipe.yaml")
	_ = os.WriteFile(rf, []byte(recipeYAML), 0o644)
	model := []byte("model weights")
	sum := sha256.Sum256(model)
	pkg := filepath.Join(dir, "pkg")
	_ = os.MkdirAll(pkg, 0o755)
	_ = os.WriteFile(filepath.Join(pkg, "model.tflite"), model, 0o644)
	mf := filepath.Join(pkg, "manifest.json")
	_ = os.WriteFile(mf, []byte(`{"schema":1,"id":"m","version":"1","task":"image-embedding","file":"model.tflite","sha256":"`+hex.EncodeToString(sum[:])+`",
		"runtime":"litert","accelerators":["cpu"],"memoryMB":40,"input":{"kind":"image","size":224,"preprocess":"center-crop","layout":"NHWC","dtype":"float32",
		"mean":[0.48145466,0.4578275,0.40821073],"std":[0.26862954,0.26130258,0.27577711]},"output":{"kind":"embedding","dim":768}}`), 0o644)

	if out, err := aigw(t, "sign", "-key", key, rf, mf); err != nil {
		t.Fatalf("sign: %v %s", err, out)
	}
	if out, err := aigw(t, "verify", "-pub", pub, rf, mf); err != nil || !strings.Contains(out, "1 of 1 files sha256 ok") {
		t.Fatalf("verify: %v %s", err, out)
	}
	// -hash fills sha256, labelsSha256 and files[] from disk before signing.
	_ = os.WriteFile(filepath.Join(pkg, "labels.txt"), []byte("cat\n"), 0o644)
	_ = os.WriteFile(mf, []byte(`{"schema":1,"id":"m","version":"1","task":"image-classification","file":"model.tflite","sha256":"",
		"runtime":"litert","accelerators":["cpu"],"memoryMB":40,"input":{"kind":"image","size":224,"preprocess":"center-crop","layout":"NHWC","dtype":"uint8"},
		"output":{"kind":"labels","labels":"labels.txt"}}`), 0o644)
	if out, err := aigw(t, "sign", "-hash", "-key", key, mf); err != nil {
		t.Fatalf("sign -hash: %v %s", err, out)
	}
	if out, err := aigw(t, "verify", "-pub", pub, mf); err != nil || !strings.Contains(out, "2 of 2 files sha256 ok") {
		t.Fatalf("verify hashed: %v %s", err, out)
	}
	_ = os.WriteFile(filepath.Join(pkg, "labels.txt"), []byte("dog\n"), 0o644)
	if out, err := aigw(t, "verify", "-pub", pub, mf); err == nil || !strings.Contains(out, "labels.txt has sha256") {
		t.Fatalf("swapped labels verified: %s", out)
	}
	_ = os.WriteFile(filepath.Join(pkg, "labels.txt"), []byte("cat\n"), 0o644)
	signed, _ := os.ReadFile(rf)
	if !strings.HasPrefix(string(signed), "# test recipe") {
		t.Fatalf("comment lost:\n%s", signed)
	}
	// Tamper: content change, other key, model swap.
	_ = os.WriteFile(rf, bytes.Replace(signed, []byte("Test box"), []byte("Evil box"), 1), 0o644)
	if out, err := aigw(t, "verify", "-pub", pub, rf); err == nil || !strings.Contains(out, "FAIL") {
		t.Fatalf("tampered recipe verified: %s", out)
	}
	_ = os.WriteFile(rf, signed, 0o644)
	if _, err := aigw(t, "verify", "-dev", rf); err == nil {
		t.Fatal("verified against the wrong key")
	}
	_ = os.WriteFile(filepath.Join(pkg, "model.tflite"), []byte("other"), 0o644)
	if out, err := aigw(t, "verify", "-pub", pub, mf); err == nil || !strings.Contains(out, "sha256") {
		t.Fatalf("swapped model verified: %s", out)
	}
	_ = os.WriteFile(filepath.Join(pkg, "model.tflite"), model, 0o644)
	// Invalid recipes are refused before signing.
	bad := filepath.Join(dir, "bad.yaml")
	_ = os.WriteFile(bad, []byte("schema: 1\nid: x\n"), 0o644)
	if _, err := aigw(t, "sign", "-key", key, bad); err == nil {
		t.Fatal("signed an invalid recipe")
	}
	// The seed recipes verify with the seed keys (the DEV key, and a release key next to it during a rotation).
	seeds, _ := filepath.Glob("../../seed/recipes/*.yaml")
	pubs, _ := filepath.Glob("../../seed/keys/*.pub")
	args := []string{"verify"}
	for _, p := range pubs {
		args = append(args, "-pub", p)
	}
	if out, err := aigw(t, append(args, seeds...)...); err != nil || len(seeds) < 2 || len(pubs) == 0 {
		t.Fatalf("seeds: %v %s", err, out)
	}
}

func TestHubCommands(t *testing.T) {
	dir := t.TempDir()
	_, _ = aigw(t, "keygen", "-out", dir, "-name", "pub")
	pubKey, _ := signing.ReadPublicFile(filepath.Join(dir, "pub.pub"))
	cfg := config.Default()
	cfg.Name, cfg.AdminKey, cfg.KeyPepper, cfg.DataDir = "cli-hub", "admin-0123456789abcdef0123456789abcdef", "pep", dir
	cfg.PublisherKeys = append(cfg.PublisherKeys, pubKey)
	st, err := store.Open(filepath.Join(dir, "hub.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(cfg, st, server.Build{Version: "t", Commit: "t"})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { srv.Drain(); ts.Close(); st.Close() })
	t.Setenv("AIGW_ADMIN_KEY", cfg.AdminKey)
	t.Setenv("AIGW_HUB", ts.URL)

	rf := filepath.Join(dir, "recipe.yaml")
	_ = os.WriteFile(rf, []byte(recipeYAML), 0o644)
	_, _ = aigw(t, "sign", "-key", filepath.Join(dir, "pub.key"), rf)
	if out, err := aigw(t, "recipe", "push", rf); err != nil || !strings.Contains(out, "stored    test-box v1") {
		t.Fatalf("recipe push: %v %s", err, out)
	}
	if out, err := aigw(t, "recipe", "push", rf); err == nil || !strings.Contains(out+err.Error(), "409") {
		t.Fatalf("duplicate push: %v", err)
	}

	pkg := filepath.Join(dir, "pkg")
	_ = os.MkdirAll(pkg, 0o755)
	model := bytes.Repeat([]byte{7}, 4096)
	sum := sha256.Sum256(model)
	_ = os.WriteFile(filepath.Join(pkg, "model.tflite"), model, 0o644)
	_ = os.WriteFile(filepath.Join(pkg, ".verified"), []byte("cache"), 0o644) // hidden: not uploaded
	mf := filepath.Join(pkg, "manifest.json")
	_ = os.WriteFile(mf, []byte(`{"schema":1,"id":"cli-model","version":"2","task":"image-embedding","file":"model.tflite","sha256":"`+hex.EncodeToString(sum[:])+`",
		"runtime":"litert","accelerators":["cpu"],"memoryMB":40,"input":{"kind":"image","size":224,"preprocess":"center-crop","layout":"NHWC","dtype":"uint8"},
		"output":{"kind":"embedding","dim":768}}`), 0o644)
	_, _ = aigw(t, "sign", "-key", filepath.Join(dir, "pub.key"), mf)
	if out, err := aigw(t, "package", "push", pkg); err != nil || !strings.Contains(out, "stored    cli-model 2 (2 files") {
		t.Fatalf("package push: %v %s", err, out)
	}

	out, err := aigw(t, "pair", "-name", "tv", "-ttl", "5")
	if err != nil || !strings.Contains(out, "code      ") || !strings.Contains(out, `"v":1`) || !strings.Contains(out, "█") {
		t.Fatalf("pair: %v %s", err, out)
	}
	t.Setenv("AIGW_ADMIN_KEY", "wrong-wrong-wrong-wrong-wrong-wrong")
	if _, err := aigw(t, "pair"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("wrong admin key: %v", err)
	}
}

func TestFingerprintFromGetprop(t *testing.T) {
	props := parseGetprop(`[ro.product.manufacturer]: [TCL]
[ro.product.model]: [Smart TV Pro]
[ro.build.version.release]: [14]
[ro.build.version.sdk]: [34]
[ro.soc.model]: [unknown]
[ro.board.platform]: [mt5879]
[ro.product.cpu.abilist]: [armeabi-v7a,armeabi]
[weird line without brackets
`)
	d := fingerprint(props, "MemTotal:        2517000 kB\nMemFree: 1 kB\n")
	b, _ := json.Marshal(d)
	want := `{"manufacturer":"TCL","model":"Smart TV Pro","soc":"mt5879","os":"Android 14 (API 34)","osVersion":"14","sdkInt":34,"abi":["armeabi-v7a","armeabi"],"ramMB":2458}`
	if string(b) != want {
		t.Fatalf("fingerprint\n got %s\nwant %s", b, want)
	}
	pixel := fingerprint(parseGetprop("[ro.product.manufacturer]: [Google]\n[ro.product.model]: [Pixel 7 Pro]\n[ro.build.version.sdk]: [36]\n[ro.soc.manufacturer]: [Google]\n[ro.soc.model]: [GS201]\n[ro.product.cpu.abi]: [arm64-v8a]\n"), "")
	if pixel.SoC != "Google GS201" || pixel.ABI[0] != "arm64-v8a" {
		t.Fatalf("pixel: %+v", pixel)
	}
	if q := shellQuote(`{"code":"it's"}`); q != `'{"code":"it'\''s"}'` {
		t.Fatalf("shellQuote: %s", q)
	}
	if apkFor("nnapi", "dist/app-{flavor}-release.apk", map[string]string{"litert2": "x.apk"}) != "dist/app-nnapi-release.apk" ||
		apkFor("litert2", "y", map[string]string{"litert2": "x.apk"}) != "x.apk" {
		t.Fatal("apkFor")
	}
}

// fakeADB writes an adb stand-in that answers getprop / meminfo for a TCL TV and records `am start` arguments.
func fakeADB(t *testing.T, dir string) string {
	t.Helper()
	script := `#!/bin/sh
shift 2
case "$1 $2" in
"shell getprop") printf '%s\n' '[ro.product.manufacturer]: [TCL]' '[ro.product.model]: [Smart TV Pro]' '[ro.build.version.release]: [14]' \
  '[ro.build.version.sdk]: [34]' '[ro.board.platform]: [mt5879]' '[ro.product.cpu.abilist]: [armeabi-v7a,armeabi]' ;;
"shell cat") echo 'MemTotal: 2517000 kB' ;;
"shell mkdir") echo "$@" >> "` + dir + `/log.txt" ;;
"shell am") echo "$@" >> "` + dir + `/log.txt"; case "$*" in *"--es pair"*) echo "$@" > "` + dir + `/am.txt" ;; esac
  # With a redeemer waiting (redeemOnAm): tell it the payload is in place, then wait until it has redeemed.
  case "$*" in *"am start"*) if [ -p "` + dir + `/req.fifo" ]; then echo go > "` + dir + `/req.fifo"; read x < "` + dir + `/ack.fifo"; fi ;; esac ;;
push*) echo "$@" >> "` + dir + `/log.txt"; cp "$2" "` + dir + `/am.txt" ;;
esac
`
	p := filepath.Join(dir, "adb")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// redeemOnAm plays the app for the fake adb. The stand-in's "am start" tells it through req.fifo that the pairing
// payload is in place and then waits on ack.fifo; so the code is redeemed before device add asks the hub about it,
// however slow the machine is (no polling for a file, no wall-clock window). before delays the redeem, to force a
// slow app. The returned channel closes when the redeem is done. Both pipes are open here, for reading and writing,
// before the command starts: an open that waits for its other end can miss one that opens, writes and closes at once.
func redeemOnAm(t *testing.T, dir, hub, device string, before time.Duration) <-chan struct{} {
	t.Helper()
	pipe := func(name string) *os.File {
		p := filepath.Join(dir, name)
		_ = os.Remove(p)
		if out, err := exec.Command("mkfifo", p).CombinedOutput(); err != nil {
			t.Fatalf("mkfifo: %v %s", err, out)
		}
		f, err := os.OpenFile(p, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return f
	}
	req, ack := pipe("req.fifo"), pipe("ack.fifo")
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := req.Read(make([]byte, 8)); err != nil { // waits until the stand-in's "am start" writes
			t.Errorf("req.fifo: %v", err)
			return
		}
		defer func() { _, _ = ack.WriteString("done\n") }() // whatever happens below, release the stand-in
		b, err := os.ReadFile(filepath.Join(dir, "am.txt"))
		if err != nil {
			t.Errorf("am.txt: %v", err)
			return
		}
		s := string(b)
		var payload struct{ Code string }
		if err := json.Unmarshal([]byte(s[strings.Index(s, "{"):strings.LastIndex(s, "}")+1]), &payload); err != nil {
			t.Errorf("payload: %v in %s", err, s)
			return
		}
		time.Sleep(before)
		res, err := http.Post(hub+"/v1/nodes/pair", "application/json", strings.NewReader(`{"code":"`+payload.Code+`","name":"tv","device":`+device+`}`))
		if err != nil || res.StatusCode != 201 {
			t.Errorf("redeem: %v %v", err, res)
		}
		if res != nil {
			res.Body.Close()
		}
	}()
	return done
}

// waitRedeemed fails the test when the stand-in never asked for a redeem (device add stopped before "am start").
func waitRedeemed(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("device add never reached the adb stand-in's am start")
	}
}

func hubForDevice(t *testing.T) (*httptest.Server, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Name, cfg.AdminKey, cfg.KeyPepper, cfg.DataDir = "cli-hub", "admin-0123456789abcdef0123456789abcdef", "pep", dir
	st, err := store.Open(filepath.Join(dir, "hub.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(cfg, st, server.Build{Version: "t", Commit: "t"})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { srv.Drain(); ts.Close(); st.Close() })
	t.Setenv("AIGW_ADMIN_KEY", cfg.AdminKey)
	t.Setenv("AIGW_HUB", ts.URL)
	return ts, st
}

func TestDeviceAddApprovesOnlyTheMatchingKey(t *testing.T) {
	defer func(d time.Duration) { devicePollEvery = d }(devicePollEvery)
	devicePollEvery = 20 * time.Millisecond
	ts, st := hubForDevice(t)
	dir := t.TempDir()
	adbPath := fakeADB(t, dir)
	pendingOf := func() []store.Approval { a, _ := st.PendingApprovals(); return a }

	// A rogue device redeems the code first: nothing is approved.
	done := redeemOnAm(t, dir, ts.URL, `{"manufacturer":"Evil","model":"Box","soc":"x","abi":"arm64-v8a"}`, 0)
	out, err := aigw(t, "device", "add", "-adb", "tv1", "-adb-path", adbPath, "-no-install", "-name", "tv", "-wait", "10s")
	waitRedeemed(t, done)
	if err == nil || !strings.Contains(out, "WARNING") || !strings.Contains(out, "NOT approving") {
		t.Fatalf("rogue redeem approved? %v\n%s", err, out)
	}
	if p := pendingOf(); len(p) != 1 {
		t.Fatalf("rogue node must stay pending: %+v", p)
	}
	// The real device: its key, and only its key, is approved.
	_ = os.Remove(filepath.Join(dir, "am.txt"))
	done = redeemOnAm(t, dir, ts.URL, `{"manufacturer":"TCL","model":"Smart TV Pro","soc":"mt5879","abi":"armeabi-v7a"}`, 0)
	out, err = aigw(t, "device", "add", "-adb", "tv1", "-adb-path", adbPath, "-no-install", "-name", "tv", "-wait", "1s")
	waitRedeemed(t, done)
	if !strings.Contains(out, "approved  key") {
		t.Fatalf("matching device not approved: %v\n%s", err, out)
	}
	if p := pendingOf(); len(p) != 1 || p[0].NodeName != "tv" {
		t.Fatalf("after approval, only the rogue (first) key should be pending: %+v", p)
	}
	log, _ := os.ReadFile(filepath.Join(dir, "log.txt"))
	want := []string{"shell mkdir -p /sdcard/Android/data/dev.kinherd.app/files",
		"/pairing-request.json /sdcard/Android/data/dev.kinherd.app/files/pairing-request.json",
		"shell am start -n dev.kinherd.app/.MainActivity\n"}
	for _, w := range want {
		if !strings.Contains(string(log), w) {
			t.Fatalf("adb calls miss %q:\n%s", w, log)
		}
	}
	if strings.Contains(string(log), "--es pair") {
		t.Fatal("intent used without -intent")
	}
	// -intent: the payload goes in the intent extra.
	_ = os.Remove(filepath.Join(dir, "am.txt"))
	done = redeemOnAm(t, dir, ts.URL, `{"manufacturer":"TCL","model":"Smart TV Pro","soc":"mt5879","abi":"armeabi-v7a"}`, 0)
	out, _ = aigw(t, "device", "add", "-adb", "tv1", "-adb-path", adbPath, "-no-install", "-name", "tv3", "-intent", "-wait", "1s")
	waitRedeemed(t, done)
	if !strings.Contains(out, "confirm the pairing on the device") || !strings.Contains(out, "approved  key") {
		t.Fatalf("-intent: %s", out)
	}
}

// The old test redeemed from a goroutine that polled for the adb stand-in's file for 5 s, and device add's -wait of
// 1 s began after its adb calls: on a busy machine either window closed first ("am start never ran", or "did not
// redeem"). This forces the slow order: the app redeems 1.5 s after the payload is in place, with a 1 s wait. The
// old test, given the same 1.5 s before its redeem, fails with "did not redeem the pairing code". Here the code is
// redeemed before device add asks the hub, so the wait only has to cover the approval.
func TestDeviceAddWithSlowApp(t *testing.T) {
	defer func(d time.Duration) { devicePollEvery = d }(devicePollEvery)
	devicePollEvery = 20 * time.Millisecond
	ts, st := hubForDevice(t)
	dir := t.TempDir()
	adbPath := fakeADB(t, dir)
	done := redeemOnAm(t, dir, ts.URL, `{"manufacturer":"TCL","model":"Smart TV Pro","soc":"mt5879","abi":"armeabi-v7a"}`, 1500*time.Millisecond)
	out, _ := aigw(t, "device", "add", "-adb", "tv1", "-adb-path", adbPath, "-no-install", "-name", "tv", "-wait", "1s")
	waitRedeemed(t, done)
	if !strings.Contains(out, "approved  key") {
		t.Fatalf("slow app: not approved:\n%s", out)
	}
	if p, _ := st.PendingApprovals(); len(p) != 0 {
		t.Fatalf("approved key still pending: %+v", p)
	}
}

func TestFingerprintMismatch(t *testing.T) {
	adbDev := adbDevice{Manufacturer: "TCL", Model: "Smart TV Pro", SoC: "mt5879", ABI: []string{"armeabi-v7a", "armeabi"}}
	var fp pairingState
	_ = json.Unmarshal([]byte(`{"deviceFingerprint":{"manufacturer":"tcl","model":"Smart TV Pro ","soc":"MT5879","abi":["armeabi-v7a"]}}`), &fp)
	if p := fingerprintMismatch(adbDev, fp.DeviceFingerprint); len(p) != 0 {
		t.Fatalf("match reported as mismatch: %v", p)
	}
	_ = json.Unmarshal([]byte(`{"deviceFingerprint":{"manufacturer":"TCL","model":"Smart TV Pro","soc":"mt5879","abi":"arm64-v8a"}}`), &fp)
	if p := fingerprintMismatch(adbDev, fp.DeviceFingerprint); len(p) != 1 {
		t.Fatalf("abi mismatch: %v", p)
	}
	var empty pairingState
	if p := fingerprintMismatch(adbDev, empty.DeviceFingerprint); len(p) < 4 {
		t.Fatalf("empty fingerprint: %v", p)
	}
}
