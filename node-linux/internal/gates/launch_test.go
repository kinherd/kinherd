// SPDX-License-Identifier: Apache-2.0

package gates

import (
	"strings"
	"testing"

	"kinherd.dev/hub/node-linux/internal/llm"
)

// bonsaiStandard is the llm entry of a gated recipe launch; its proof record's launchSha256 must not change.
func bonsaiStandard() llm.Config {
	ngl := 99
	return llm.Config{ID: "ternary-bonsai-2-9b", Model: "/models/Ternary-Bonsai-2-9B-PQ2_0.gguf",
		SHA256:       llm.Hashes{"7a89ab48f5038c704480f60781f9b8d4035351f5f6beb7d11fad80001fde23f9"},
		Binary:       "/opt/prism/bin/llama-server",
		BinarySHA256: "2fdee120361aad96252d96d367b8d81152699b18e92dafd9aa7c1fb29a1f81f5",
		ContextSize:  32768, Parallel: 1, Threads: 2, GPULayers: &ngl, Tools: true, MemoryMB: 3500,
		Args: []string{"-fa", "on", "-ctk", "q8_0", "-ctv", "q8_0", "--cache-ram", "0", "--reasoning", "off"}}
}

func TestLaunchSHA256Pinned(t *testing.T) {
	c := bonsaiStandard()
	if err := c.Check(); err != nil {
		t.Fatal(err)
	}
	// the gate proof of this launch (an llm without env, draft or spec type: the rule before those keys)
	const want = "0a0a91af328fe9bffb02b56cd1ffb28af27e437046136ea009887c2dbf687535"
	if got := LaunchSHA256(c.LaunchArgv()); got != want {
		t.Fatalf("launchSha256 of a launch without env changed: %s, want %s (%q)", got, want, c.LaunchArgv())
	}
	// runtime is a label, not part of the launch
	c.Runtime = "PrismML-Eng/llama.cpp@prism-b12178-03ec600"
	if got := LaunchSHA256(c.LaunchArgv()); got != want {
		t.Fatalf("runtime changed launchSha256: %s", got)
	}
}

func TestLaunchSHA256Env(t *testing.T) {
	fast := bonsaiStandard()
	fast.Model = "/models/Ternary-Bonsai-2-9B-PQ2_0-MTP-Q8_0.gguf"
	fast.Args = append(fast.Args, "--spec-type", "draft-mtp", "--spec-draft-n-min", "0", "--spec-draft-n-max", "1", "--spec-draft-p-min", "0.6")
	plain := LaunchSHA256(fast.LaunchArgv())
	fast.Env = map[string]string{"GGML_METAL_PQ2_COEF": "1", "LLAMA_MTP_PREFILL_LEAN": "1", "GGML_METAL_SSM_CONV_ROWS": "1"}
	if err := fast.Check(); err != nil {
		t.Fatal(err)
	}
	argv := fast.LaunchArgv()
	if argv[0] != "GGML_METAL_PQ2_COEF=1" || argv[1] != "GGML_METAL_SSM_CONV_ROWS=1" || argv[2] != "LLAMA_MTP_PREFILL_LEAN=1" || argv[3] != "llama-server" {
		t.Fatalf("env pairs not sorted before the binary: %q", argv[:4])
	}
	withEnv := LaunchSHA256(argv)
	if withEnv == plain {
		t.Fatal("env does not change launchSha256")
	}
	// the same pairs give the same hash (map order does not matter); one pair less another one
	for range 20 {
		if LaunchSHA256(fast.LaunchArgv()) != withEnv {
			t.Fatal("launchSha256 depends on map order")
		}
	}
	delete(fast.Env, "LLAMA_MTP_PREFILL_LEAN")
	if LaunchSHA256(fast.LaunchArgv()) == withEnv {
		t.Fatal("a missing env pair keeps the hash")
	}
}

func TestLaunchArgvDraft(t *testing.T) {
	c := bonsaiStandard()
	c.Args = append(c.Args, "--spec-type", "draft-mtp")
	plain := LaunchSHA256(c.LaunchArgv())
	c.Draft = "/models/drafts/mtp-gemma.gguf"
	if err := c.Check(); err != nil {
		t.Fatal(err)
	}
	a := c.LaunchArgv()
	found := false
	for i := 0; i+1 < len(a); i++ {
		if a[i] == "-md" {
			found = a[i+1] == "mtp-gemma.gguf"
		}
	}
	if !found || LaunchSHA256(a) == plain {
		t.Fatalf("draft not rendered as -md <file name>: %q", a)
	}
	c.Draft = "/elsewhere/mtp-gemma.gguf" // only the file name counts
	if LaunchSHA256(c.LaunchArgv()) != LaunchSHA256(a) {
		t.Fatal("the draft's directory changed launchSha256")
	}
}

// The gated recipe launches keep their proof records' launchSha256: the 4 plain drafts and the E4B MTP launch
// (which sets -ngld itself, so the node adds no --gpu-layers-draft).
func TestLaunchSHA256Gated(t *testing.T) {
	ngl := 99
	base := []string{"-fa", "on", "-ctk", "q8_0", "-ctv", "q8_0", "--cache-ram", "0"}
	mk := func(id, model string, args ...string) llm.Config {
		return llm.Config{ID: id, Model: "/models/" + model, ContextSize: 32768, Parallel: 1, Threads: 2, GPULayers: &ngl,
			Tools: true, Args: append(append([]string{}, base...), args...)}
	}
	fast := mk("gemma-4-e4b-it", "gemma-4-E4B-it-Q4_0.gguf", "--spec-type", "draft-mtp", "--spec-draft-n-min", "0",
		"--spec-draft-n-max", "3", "--spec-draft-p-min", "0.4", "-ngld", "99")
	fast.Draft = "/models/mtp-gemma-4-E4B-it-Q4_0.gguf"
	for want, c := range map[string]llm.Config{
		"23072c0a45765fb31be39649b76bcf9dc35c6a18398dd21c8b45c6fbc602ce3d": mk("gemma-4-e4b-it", "gemma-4-E4B-it-Q4_0.gguf"),
		"08030560db2161f34e0c2ec614010de8655c76628b236b43e7e16b3adb11c228": mk("gemma-4-12b-it", "gemma-4-12B-it-Q4_0.gguf"),
		"c3ec11d2f3052513c0b4ad85502aeae04d4f2ca8658e968193e8d4e7e7cf7f2e": mk("gemma-4-26b-a4b-it", "gemma-4-26B-A4B-it-Q4_0.gguf", "--reasoning", "off"),
		"0a0a91af328fe9bffb02b56cd1ffb28af27e437046136ea009887c2dbf687535": mk("ternary-bonsai-2-9b", "Ternary-Bonsai-2-9B-PQ2_0.gguf", "--reasoning", "off"),
		"8dadb3bee0522ed35d7839b2d960393961b72204ec2f4d809cbad0c02415994e": fast,
	} {
		if err := c.Check(); err != nil {
			t.Fatal(err)
		}
		if got := LaunchSHA256(c.LaunchArgv()); got != want {
			t.Errorf("%s: launchSha256 %s, want %s (%q)", c.ID, got, want, c.LaunchArgv())
		}
	}
	// without -ngld the node puts the draft's layers where the model's are
	fast.Args = fast.Args[:len(fast.Args)-2]
	a := strings.Join(fast.LaunchArgv(), " ")
	if !strings.Contains(a, "-md mtp-gemma-4-E4B-it-Q4_0.gguf --gpu-layers-draft 99") {
		t.Fatalf("no --gpu-layers-draft: %s", a)
	}
	for _, alias := range []string{"-ngld", "--gpu-layers-draft", "--n-gpu-layers-draft", "--spec-draft-ngl"} {
		c := fast
		c.Args = append(append([]string{}, fast.Args...), alias, "auto")
		if n := strings.Count(strings.Join(c.LaunchArgv(), " "), "auto"); n != 1 || strings.Contains(strings.Join(c.LaunchArgv(), " "), "--gpu-layers-draft 99") {
			t.Errorf("%s in args: %q", alias, c.LaunchArgv())
		}
	}
	c := fast
	c.GPULayers = nil // no gpuLayers: llama.cpp's own default for the draft too
	if strings.Contains(strings.Join(c.LaunchArgv(), " "), "gpu-layers-draft") {
		t.Fatalf("draft layers without gpuLayers: %q", c.LaunchArgv())
	}
}
