// SPDX-License-Identifier: Apache-2.0

package probe

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestParseSample(t *testing.T) {
	b, err := os.ReadFile("../estimate/testdata/sample-probe-docker-arm64.json")
	if err != nil {
		t.Fatal(err)
	}
	p, err := Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Excluded() || p.OS.Container != "docker" || p.UsableMB() != 6938 || len(p.Bench.Runtimes) != 1 || p.Bench.Runtimes[0].RefModelP50Ms != 1.1 {
		t.Fatalf("%+v", p)
	}
	if got := strings.Join(p.CPU.ISA, ","); got != "neon,fp16,dotprod,i8mm,bf16,fhm" {
		t.Fatalf("isa %s", got)
	}
}

// What a node on a Mac sends (node-linux/internal/probe, TestMacAppleSilicon) is kept, except that a word with a slash
// in a note counts as a path.
func TestParseMac(t *testing.T) {
	raw, err := os.ReadFile("testdata/mac-probe.json")
	if err != nil {
		t.Fatal(err)
	}
	p, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	var sent, kept any
	sentRaw := strings.Replace(string(raw), "LiteRT/TFLite", "TFLite", 1)
	_, _ = json.Unmarshal([]byte(sentRaw), &sent), json.Unmarshal(p.JSON(), &kept)
	if !reflect.DeepEqual(sent, kept) {
		t.Fatalf("sent %s\nkept %s", sentRaw, p.JSON())
	}
	p, err = Parse([]byte(`{"probeVersion":1,"os":{"arch":"arm64"},"gpus":[{"cores":-3,"metalFamily":"Metal 4 (00:11:22:33:44:55)"}],
	  "compute":{"metal":{"notes":"/Users/alice/x 00:11:22:33:44:55"}}}`))
	if err != nil || p.GPUs[0].Cores != 0 || p.GPUs[0].Metal != "" || p.Compute.Metal.Notes != "" {
		t.Fatalf("bounds: %v %s", err, p.JSON())
	}
}

func TestSanitise(t *testing.T) {
	raw := `{"probeVersion":1,"takenAt":"2026-11-18T15:42:07.123Z","agent":{"name":"aigw-node-linux","version":"0.1.0"},
	  "os":{"family":"Linux","arch":"x86_64","kernel":"6.8.0","container":"Docker Desktop!"},
	  "device":{"vendor":"Dell Inc.","product":"XPS 13 9310","board":"0F3T9F","chassis":"spaceship","soc":"SN C02XL0GZJG5J"},
	  "cpu":{"arch":"x86_64","model":"i7\u0007","cores":-4,"threads":8,"isa":["avx2","avx2","rdrand","fma"]},
	  "memory":{"totalMB":16000,"availableMB":9000,"cgroupLimitMB":2048},
	  "gpus":[{"vendor":"NVIDIA","vendorId":"10de","name":"GeForce","kind":"discrete","uuid":"GPU-1234"}],
	  "power":{"source":"ac","batteryPercent":250},
	  "compute":{"tflite":{"usable":true,"via":"dlopen C:\\Users\\alice\\tflite.dll","notes":"mac 00:11:22:33:44:55"}},
	  "bench":{"runtimes":[{"backend":"XNNPACK-CPU","refModelP50Ms":-3},{"backend":"bad backend!"}]}}`
	p, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	s := string(p.JSON())
	for _, bad := range []string{"uuid", "GPU-1234", "C02XL0GZJG5J", "alice", "00:11:22", "\\u0007", "spaceship", "rdrand", "Docker Desktop", "bad backend"} {
		if strings.Contains(s, bad) {
			t.Errorf("kept %q: %s", bad, s)
		}
	}
	if p.TakenAt != "2026-11-18T15:00Z" || p.OS.Family != "linux" || p.CPU.Cores != 0 || strings.Join(p.CPU.ISA, ",") != "avx2,fma" ||
		p.Device.Board != "0F3T9F" || p.Device.Product != "XPS 13 9310" || p.GPUs[0].Vendor != "nvidia" || p.GPUs[0].VendorID != "" ||
		*p.Power.BatteryPercent != 100 || p.Compute.TFLite.Via != "dlopen tflite.dll" || p.Compute.TFLite.Notes != "" ||
		len(p.Bench.Runtimes) != 1 || p.Bench.Runtimes[0].Backend != "xnnpack-cpu" || p.Bench.Runtimes[0].RefModelP50Ms != 0 || p.UsableMB() != 2048 {
		t.Fatalf("%s", s)
	}
	for _, bad := range []string{`{"probeVersion":2,"os":{"arch":"x86_64"}}`, `{"probeVersion":1}`, `[1]`, `{"probeVersion":"1"}`} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	if _, err := Parse([]byte(`{"probeVersion":1,"os":{"arch":"x86_64"},"warnings":["` + strings.Repeat("x", MaxBytes) + `"]}`)); err == nil {
		t.Error("accepted an oversized probe")
	}
}
