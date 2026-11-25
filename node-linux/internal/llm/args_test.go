// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"strings"
	"testing"
)

func TestArgsAllowlist(t *testing.T) {
	ok := [][]string{
		{"--jinja"}, {"-t", "8"}, {"--threads=8"}, {"-c", "8192"}, {"--ctx_size", "8192"}, {"-ngl", "99"},
		{"--n-gpu-layers=-1"}, {"-fa", "on"}, {"--flash-attn=auto"}, {"-lm", "mmap+mlock"}, {"--load-mode=none"}, {"-ctk", "q8_0", "-ctv", "q8_0"},
		{"--mlock", "--no-mmap", "--numa", "distribute"}, {"-ot", "exps=CPU"}, {"--override-tensor=blk\\.[0-9]+\\.ffn=CPU"},
		{"--cpu-moe"}, {"-ncmoe", "4"}, {"--rope-scaling", "yarn", "--yarn-orig-ctx", "32768"}, {"-cb"}, {"--no-jinja"},
		{"--chat-template", "chatml"}, {"--chat-template=llama3"}, {"--reasoning-format", "deepseek", "--reasoning-budget", "0"},
		{"--temp", "0.7", "--top-p=0.9", "--min-p", "0.05", "-s", "-1"}, {"-sm", "row", "-ts", "3,1", "-mg", "1", "-dev", "Vulkan0"},
		{"-b", "2048", "-ub", "512"}, {"-t=4"}, {"--chat-template-kwargs", `{"enable_thinking":false}`},
	}
	for _, a := range ok {
		if err := (Config{ID: "m", Model: "/m.gguf", Args: a}).Check(); err != nil {
			t.Errorf("%q refused: %v", a, err)
		}
	}
	bad := map[string][]string{
		"-hf": {"-hf", "org/repo"}, "--hf-repo": {"--hf-repo=org/repo"}, "--hf-file": {"--hf-file", "x.gguf"},
		"--hf-token": {"--hf-token", "t"}, "-hfr": {"-hfr", "org/repo"}, "-mu": {"-mu", "https://x/m.gguf"},
		"--model-url": {"--model-url=https://x/m.gguf"}, "--mmproj-url": {"--mmproj-url", "https://x/p.gguf"},
		"--rpc": {"--rpc", "192.0.2.1:50052"}, "--host": {"--host", "0.0.0.0"}, "--port": {"--port=1"}, "--path": {"--path", "/"},
		"--api-key": {"--api-key", "k"}, "--api-key-file": {"--api-key-file=/k"}, "--ssl-key-file": {"--ssl-key-file", "/k"},
		"--ssl-cert-file": {"--ssl-cert-file", "/c"}, "--lora": {"--lora", "/a.gguf"}, "--lora-scaled": {"--lora-scaled", "/a.gguf", "1"},
		"--control-vector": {"--control-vector", "/v.gguf"}, "--control-vector-scaled": {"--control-vector-scaled=/v.gguf"},
		"-md": {"-md", "/d.gguf"}, "--model-draft": {"--model-draft=/d.gguf"}, "--spec-replace": {"--spec-replace", "a", "b"},
		"--slot-save-path": {"--slot-save-path", "/tmp"}, "--log-file": {"--log-file", "/tmp/l"}, "--chat-template-file": {"--chat-template-file=/t.jinja"},
		"--webui": {"--webui"}, "--no-webui": {"--no-webui"}, "--api-prefix": {"--api-prefix", "/x"}, "--props": {"--props"},
		"--tools": {"--tools", "all"}, "--metrics": {"--metrics"}, "--embedding": {"--embedding"}, "--model": {"--model", "/other.gguf"},
		"-m": {"-m", "/other.gguf"}, "--mmproj": {"--mmproj=/p.gguf"}, "--alias": {"--alias", "x"}, "-np": {"-np", "4"},
		"--grammar-file": {"--grammar-file", "/g"}, "--json-schema-file": {"--json-schema-file", "/s"}, "-lcs": {"-lcs", "/c"},
		"--media-path": {"--media-path", "/"}, "--models-dir": {"--models-dir", "/"}, "--override-kv": {"--override-kv", "a=int:1"},
		"--hf_repo": {"--hf_repo", "org/repo"}, "--webui-config-file": {"--webui-config-file", "/x"},
		"--mcp-servers-config": {"--mcp-servers-config", "/x"}, "-hff": {"-hff", "x.gguf"}, "LLAMA": {"positional"}, "--list-devices": {"--list-devices"},
	}
	for name, a := range bad {
		err := (Config{ID: "m", Model: "/m.gguf", Args: a}).Check()
		if err == nil || !strings.Contains(err.Error(), strings.SplitN(a[0], "=", 2)[0]) {
			t.Errorf("%s: %q: %v", name, a, err)
		}
	}
	// values: a flag hidden as a value, a template file, a switch with a value, a missing value
	for _, a := range [][]string{{"-t", "--hf-repo"}, {"--threads=--rpc"}, {"--chat-template", "/etc/t.jinja"},
		{"--chat-template", "{% for m in messages %}"}, {"--jinja=1"}, {"-c"}, {"-fa", "--hf-repo", "x"}, {"-fa"}, {"-fa", "yes"}, {"--load-mode", "lazy"}, {"--temp", "a\nb"}} {
		if err := (Config{ID: "m", Model: "/m.gguf", Args: a}).Check(); err == nil {
			t.Errorf("%q accepted", a)
		}
	}
	if err := (Config{ID: "m", Model: "/m.gguf", Tools: true, Args: []string{"--no_jinja"}}).Check(); err == nil {
		t.Error("--no_jinja with tools accepted")
	}
	// --flag=value goes to llama-server as two arguments (it does not split them)
	c := Config{ID: "m", Model: "/m.gguf", Args: []string{"--threads=8", "-ot", "exps=CPU", "--override-tensor=a=CPU", "--jinja", "-t=2"}}
	if got := strings.Join(c.launchArgs(), " "); got != "--threads 8 -ot exps=CPU --override-tensor a=CPU --jinja -t 2" {
		t.Fatalf("launch args %q", got)
	}
	if len(AllowedArgs()) < 100 {
		t.Errorf("allowed %d", len(AllowedArgs()))
	}
}
