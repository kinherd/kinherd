// SPDX-License-Identifier: Apache-2.0

package devclass

import (
	"strings"
	"testing"
)

func TestClassOf(t *testing.T) {
	for in, want := range map[string]string{"tflite-nnapi-npu": ClassNPU, "nnapi": ClassNPU, "qnn-hexagon": ClassNPU, "tflite-gpu": ClassGPU,
		"onnx-cpu": ClassCPU, "xnnpack": ClassCPU, "": ClassCPU, "stub": ClassCPU,
		// The backends the Android node reports.
		"nnapi:mtk-mdla_shim": ClassNPU, "nnapi:qti-dsp": ClassNPU, "nnapi:google-edgetpu": ClassNPU, "nnapi:nnapi-reference": ClassCPU,
		"nnapi:qti-gpu": ClassGPU, "litert-gpu": ClassGPU, "gpudelegate": ClassGPU, "interpreter-xnnpack": ClassCPU, "interpreter": ClassCPU,
		"cpu": ClassCPU, "coreml-ane": ClassNPU, "plane": ClassCPU} {
		if got := ClassOf(in, "", nil); got != want {
			t.Fatalf("%q → %s, want %s", in, got, want)
		}
	}
	// Live backend first, then the registry's, then the device's accelerators (first recognised entry).
	for _, c := range []struct {
		live, reg string
		acc       []string
		want      string
	}{
		{"nnapi:mtk-mdla_shim", "interpreter-xnnpack", []string{"cpu"}, ClassNPU},
		{"", "litert-gpu", []string{"npu", "cpu"}, ClassGPU},
		{"", "", []string{"gpu", "npu", "cpu"}, ClassGPU}, // the Pixel 7 Pro
		{"", "", []string{"npu", "cpu"}, ClassNPU},        // the TCL TV
		{"", "stub", []string{"dsp?", "cpu"}, ClassNPU},
		{"interpreter-xnnpack", "nnapi:mtk-mdla_shim", []string{"npu"}, ClassCPU}, // the model really runs on the CPU
		{"", "", nil, ClassCPU},
	} {
		if got := ClassOf(c.live, c.reg, c.acc); got != c.want {
			t.Fatalf("ClassOf(%q, %q, %v) = %s, want %s", c.live, c.reg, c.acc, got, c.want)
		}
	}
}

func names(o []Option) string {
	var s []string
	for _, x := range o {
		s = append(s, x.Node)
	}
	return strings.Join(s, ",")
}

func TestOrder(t *testing.T) {
	opts := []Option{
		{Node: "phone", Quote: 15000, LatencyMS: 1450, Rank: 1},
		{Node: "tv", Quote: 200, LatencyMS: 22, Rank: 2},
		{Node: "pc", Quote: 50000, LatencyMS: 300, Rank: 0},
		{Node: "own", Quote: 0, LatencyMS: 2000, Rank: 3},
	}
	if got := names(Order("fastest", opts)); got != "pc,phone,tv,own" {
		t.Fatalf("fastest %s", got)
	}
	if got := names(Order("cheapest", opts)); got != "own,tv,phone,pc" {
		t.Fatalf("cheapest %s", got)
	}
	// balanced: tv 22/2000 × 201/50001 ≈ 0.00004; own 1 × 1/50001 ≈ 0.00002; phone 0.725 × 0.3 ≈ 0.22; pc 0.15 × 1 = 0.15.
	if got := names(Order("balanced", opts)); got != "own,tv,pc,phone" {
		t.Fatalf("balanced %s", got)
	}
	// Equal prices: the hub's ranking.
	eq := []Option{{Node: "a", Quote: 5, LatencyMS: 900, Rank: 0}, {Node: "b", Quote: 5, LatencyMS: 10, Rank: 1}}
	if got := names(Order("balanced", eq)); got != "a,b" {
		t.Fatalf("equal %s", got)
	}
	// Unknown latency is the median of the known ones.
	unk := []Option{{Node: "x", Quote: 100, Rank: 0}, {Node: "y", Quote: 90, LatencyMS: 1000, Rank: 1}, {Node: "z", Quote: 100, LatencyMS: 10, Rank: 2}}
	if got := names(Order("", unk)); got != "z,y,x" {
		t.Fatalf("unknown latency %s", got)
	}
}
