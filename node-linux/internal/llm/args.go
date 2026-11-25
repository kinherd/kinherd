// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// argSpec is what an allowed llama-server flag takes.
type argSpec struct {
	value bool     // takes one value
	enum  []string // the value must be one of these
	name  bool     // the value must be a short name (no template text, no path)
}

var (
	none     = argSpec{}
	val      = argSpec{value: true}
	onOff    = argSpec{value: true, enum: []string{"on", "off"}}
	onOffAut = argSpec{value: true, enum: []string{"on", "off", "auto"}}
)

// allowedArgs are the llama-server flags config.json "args" may use: performance, memory, sampling defaults and
// chat format only. Anything that loads other weights, downloads, opens a network listener or link, reads or
// writes files, or turns on extra server features is refused (docs/LLM.md, "Extra arguments"). Other spellings
// map to the same entry through argAliases. Flags differ between llama.cpp versions; a flag the build does not
// know makes llama-server exit with an error.
var allowedArgs = map[string]argSpec{
	// CPU
	"--threads": val, "--threads-batch": val, "--threads-http": val, "--cpu-mask": val, "--cpu-range": val,
	"--cpu-strict": val, "--prio": val, "--poll": val, "--cpu-mask-batch": val, "--cpu-range-batch": val,
	"--cpu-strict-batch": val, "--prio-batch": val, "--poll-batch": val, "--numa": val,
	// context and batching
	"--ctx-size": val, "--batch-size": val, "--ubatch-size": val, "--keep": val, "--predict": val,
	"--cont-batching": none, "--no-cont-batching": none, "--cache-reuse": val, "--cache-ram": val,
	"--ctx-checkpoints": val, "--swa-full": none, "--context-shift": none, "--no-context-shift": none,
	"--slot-prompt-similarity": val, "--defrag-thold": val, "--warmup": none, "--no-warmup": none,
	"--kv-unified-per-slot": val,
	// GPU and memory
	"--gpu-layers": val, "--split-mode": val, "--tensor-split": val, "--main-gpu": val, "--device": val,
	"--flash-attn": onOffAut, "--cache-type-k": val, "--cache-type-v": val, "--no-kv-offload": none,
	"--kv-offload": none, "--kv-unified": none, "--no-kv-unified": none,
	"--mlock": none, "--mmap": none, "--no-mmap": none, // older builds; newer ones use --load-mode
	"--load-mode": {value: true, enum: []string{"auto", "none", "mmap", "mlock", "mmap+mlock", "dio"}},
	"--lazy-mode": onOffAut, "--no-repack": none, "--repack": none, "--no-host": none, "--no-op-offload": none,
	"--op-offload": none, "--override-tensor": val, "--cpu-moe": none, "--n-cpu-moe": val, "--n-cpu-ffn": val,
	"--fit": onOff, "--fit-target": val, "--fit-ctx": val, "--check-tensors": none, "--mmproj-offload": none,
	"--no-mmproj-offload": none, "--image-min-tokens": val, "--image-max-tokens": val,
	// RoPE / YaRN
	"--rope-scaling": val, "--rope-scale": val, "--rope-freq-base": val, "--rope-freq-scale": val,
	"--yarn-orig-ctx": val, "--yarn-ext-factor": val, "--yarn-attn-factor": val, "--yarn-beta-slow": val,
	"--yarn-beta-fast": val,
	// chat format
	"--jinja": none, "--no-jinja": none, "--chat-template": {value: true, name: true}, "--chat-template-kwargs": val,
	"--reasoning-format": val, "--reasoning-budget": val, "--reasoning": onOffAut, "--reasoning-effort": val,
	"--prefill-assistant": none, "--no-prefill-assistant": none,
	// sampling defaults
	"--seed": val, "--temp": val, "--top-k": val, "--top-p": val, "--min-p": val, "--top-nsigma": val,
	"--typical": val, "--xtc-probability": val, "--xtc-threshold": val, "--repeat-last-n": val,
	"--repeat-penalty": val, "--presence-penalty": val, "--frequency-penalty": val, "--dry-multiplier": val,
	"--dry-base": val, "--dry-allowed-length": val, "--dry-penalty-last-n": val, "--dry-sequence-breaker": val,
	"--dynatemp-range": val, "--dynatemp-exp": val, "--mirostat": val, "--mirostat-lr": val, "--mirostat-ent": val,
	"--samplers": val, "--sampling-seq": val, "--ignore-eos": none, "--logit-bias": val,
}

// argAliases maps other spellings llama-server accepts to the allowedArgs entry.
var argAliases = map[string]string{
	"-t": "--threads", "-tb": "--threads-batch", "-C": "--cpu-mask", "-Cr": "--cpu-range", "-Cb": "--cpu-mask-batch",
	"-Crb": "--cpu-range-batch", "-c": "--ctx-size", "-b": "--batch-size", "-ub": "--ubatch-size", "-n": "--predict",
	"--n-predict": "--predict", "-cb": "--cont-batching", "-nocb": "--no-cont-batching", "-sps": "--slot-prompt-similarity",
	"-dt": "--defrag-thold", "-cram": "--cache-ram", "-ctxcp": "--ctx-checkpoints", "--swa-checkpoints": "--ctx-checkpoints",
	"-ngl": "--gpu-layers", "--n-gpu-layers": "--gpu-layers", "-sm": "--split-mode", "-ts": "--tensor-split",
	"-mg": "--main-gpu", "-dev": "--device", "-fa": "--flash-attn", "-ctk": "--cache-type-k", "-ctv": "--cache-type-v",
	"-nkvo": "--no-kv-offload", "-kvo": "--kv-offload", "-kvu": "--kv-unified", "-no-kvu": "--no-kv-unified",
	"-lm": "--load-mode", "-lzm": "--lazy-mode", "-nr": "--no-repack", "-ot": "--override-tensor", "-cmoe": "--cpu-moe",
	"-ncmoe": "--n-cpu-moe", "-ncffn": "--n-cpu-ffn", "-fit": "--fit", "-fitt": "--fit-target", "-fitc": "--fit-ctx",
	"-rea": "--reasoning", "-s": "--seed", "--temperature": "--temp", "--top-n-sigma": "--top-nsigma",
	"--typical-p": "--typical", "--sampler-seq": "--sampling-seq", "-l": "--logit-bias",
}

// nodeArgs are set by the node from config.json keys; args may not repeat them.
var nodeArgs = map[string]string{
	"--model": "model", "-m": "model", "--mmproj": "mmproj", "-mm": "mmproj", "--host": "", "--port": "", "--alias": "",
	"-a": "", "--parallel": "parallel", "-np": "parallel", "--api-key": "", "--api-key-file": "", "--no-webui": "",
}

var (
	negNumber = regexp.MustCompile(`^-[0-9]+(\.[0-9]+)?$`)
	tmplName  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
)

// AllowedArgs lists the allowed flags and their other spellings, sorted (for docs and errors).
func AllowedArgs() []string {
	var out []string
	for k := range allowedArgs {
		out = append(out, k)
	}
	for k := range argAliases {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// checkArgs refuses every argument that is not an allowed flag with a fitting value.
func (c Config) checkArgs() error {
	_, err := c.parseArgs()
	return err
}

// launchArgs are c.Args as llama-server takes them: "--flag=value" as two arguments (llama-server does not split
// it). c must have passed Check.
func (c Config) launchArgs() []string {
	a, err := c.parseArgs()
	if err != nil {
		return nil
	}
	return a
}

func (c Config) parseArgs() ([]string, error) {
	var out []string
	for i := 0; i < len(c.Args); i++ {
		a := c.Args[i]
		name, v, hasEq := strings.Cut(a, "=")
		key := name
		if strings.HasPrefix(key, "--") {
			key = strings.ReplaceAll(key, "_", "-") // llama-server reads --ctx_size as --ctx-size
		}
		if !strings.HasPrefix(key, "-") || key == "-" || key == "--" {
			return nil, fmt.Errorf("llm %s: args: unexpected %q (only llama-server flags from the allowed list, docs/LLM.md)", c.ID, a)
		}
		if l, ok := argAliases[key]; ok {
			key = l
		}
		spec, ok := allowedArgs[key]
		if !ok {
			if what, set := nodeArgs[key]; set {
				if what == "" {
					return nil, fmt.Errorf("llm %s: args may not set %s (the node sets it itself)", c.ID, name)
				}
				return nil, fmt.Errorf("llm %s: args may not set %s (use the %q key of the llm entry)", c.ID, name, what)
			}
			return nil, fmt.Errorf("llm %s: args: %s is not allowed (only performance, sampling and chat format flags, docs/LLM.md)", c.ID, name)
		}
		if key == "--no-jinja" && c.Tools {
			return nil, fmt.Errorf("llm %s: tools needs llama-server's --jinja; remove --no-jinja from args", c.ID)
		}
		if !spec.value {
			if hasEq {
				return nil, fmt.Errorf("llm %s: args: %s takes no value", c.ID, name)
			}
			out = append(out, name)
			continue
		}
		if !hasEq {
			if i+1 >= len(c.Args) {
				return nil, fmt.Errorf("llm %s: args: %s needs a value", c.ID, name)
			}
			i++
			v = c.Args[i]
		}
		if err := spec.check(v); err != nil {
			return nil, fmt.Errorf("llm %s: args: %s: %v", c.ID, name, err)
		}
		out = append(out, name, v)
	}
	return out, nil
}

// check refuses values that llama-server could read as another flag, values outside the flag's choices, and
// anything but a short name where one is needed (--chat-template: no inline template text).
func (s argSpec) check(v string) error {
	switch {
	case v == "":
		return fmt.Errorf("empty value")
	case len(v) > 1024:
		return fmt.Errorf("value longer than 1024 bytes")
	case strings.HasPrefix(v, "-") && !negNumber.MatchString(v):
		return fmt.Errorf("value %q looks like a flag", v)
	case strings.ContainsAny(v, "\x00\r\n"):
		return fmt.Errorf("value has a control character")
	case s.enum != nil && !slices.Contains(s.enum, v):
		return fmt.Errorf("value must be one of %s", strings.Join(s.enum, ", "))
	case s.name && !tmplName.MatchString(v):
		return fmt.Errorf("only a built-in template name (letters, digits, '.', '_', '-'); template files are not allowed")
	}
	return nil
}
