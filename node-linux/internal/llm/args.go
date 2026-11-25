// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Arity of an allowed llama-server flag.
const (
	argNone     = iota // a switch: --jinja
	argValue           // takes one value: --threads 8, --threads=8
	argOptional        // takes on|off|auto when it follows: --flash-attn [on]
	argName            // a built-in name only: --chat-template chatml
)

// allowedArgs are the llama-server flags config.json "args" may use: performance, memory, sampling defaults and
// chat format only. Anything that loads other weights, downloads, opens a network listener or link, reads or
// writes files, or turns on extra server features is refused (docs/LLM.md, "Extra arguments"). Short forms map to
// the same entry through argAliases.
var allowedArgs = map[string]int{
	// CPU
	"--threads": argValue, "--threads-batch": argValue, "--threads-http": argValue,
	"--cpu-mask": argValue, "--cpu-range": argValue, "--cpu-strict": argValue, "--prio": argValue, "--poll": argValue,
	"--cpu-mask-batch": argValue, "--cpu-range-batch": argValue, "--cpu-strict-batch": argValue, "--prio-batch": argValue,
	"--poll-batch": argValue, "--numa": argValue,
	// context and batching
	"--ctx-size": argValue, "--batch-size": argValue, "--ubatch-size": argValue, "--keep": argValue, "--predict": argValue,
	"--cont-batching": argNone, "--no-cont-batching": argNone, "--cache-reuse": argValue, "--cache-ram": argValue,
	"--ctx-checkpoints": argValue, "--swa-checkpoints": argValue, "--swa-full": argNone, "--context-shift": argNone,
	"--no-context-shift": argNone, "--slot-prompt-similarity": argValue, "--defrag-thold": argValue, "--no-warmup": argNone,
	// GPU and memory
	"--gpu-layers": argValue, "--split-mode": argValue, "--tensor-split": argValue, "--main-gpu": argValue,
	"--device": argValue, "--flash-attn": argOptional, "--cache-type-k": argValue, "--cache-type-v": argValue,
	"--no-kv-offload": argNone, "--kv-offload": argNone, "--kv-unified": argNone, "--no-kv-unified": argNone,
	"--mlock": argNone, "--mmap": argNone, "--no-mmap": argNone, "--no-repack": argNone, "--repack": argNone,
	"--no-host": argNone, "--no-op-offload": argNone, "--op-offload": argNone, "--override-tensor": argValue,
	"--cpu-moe": argNone, "--n-cpu-moe": argValue, "--fit": argValue, "--fit-target": argValue, "--fit-ctx": argValue,
	"--check-tensors": argNone, "--mmproj-offload": argNone, "--no-mmproj-offload": argNone,
	"--image-min-tokens": argValue, "--image-max-tokens": argValue,
	// RoPE / YaRN
	"--rope-scaling": argValue, "--rope-scale": argValue, "--rope-freq-base": argValue, "--rope-freq-scale": argValue,
	"--yarn-orig-ctx": argValue, "--yarn-ext-factor": argValue, "--yarn-attn-factor": argValue,
	"--yarn-beta-slow": argValue, "--yarn-beta-fast": argValue,
	// chat format
	"--jinja": argNone, "--no-jinja": argNone, "--chat-template": argName, "--chat-template-kwargs": argValue,
	"--reasoning-format": argValue, "--reasoning-budget": argValue, "--no-prefill-assistant": argNone,
	// sampling defaults
	"--seed": argValue, "--temp": argValue, "--top-k": argValue, "--top-p": argValue, "--min-p": argValue,
	"--top-nsigma": argValue, "--typical": argValue, "--xtc-probability": argValue, "--xtc-threshold": argValue,
	"--repeat-last-n": argValue, "--repeat-penalty": argValue, "--presence-penalty": argValue,
	"--frequency-penalty": argValue, "--dry-multiplier": argValue, "--dry-base": argValue,
	"--dry-allowed-length": argValue, "--dry-penalty-last-n": argValue, "--dry-sequence-breaker": argValue,
	"--dynatemp-range": argValue, "--dynatemp-exp": argValue, "--mirostat": argValue, "--mirostat-lr": argValue,
	"--mirostat-ent": argValue, "--samplers": argValue, "--sampling-seq": argValue, "--ignore-eos": argNone,
	"--logit-bias": argValue,
}

// argAliases maps other spellings llama-server accepts to the allowedArgs entry.
var argAliases = map[string]string{
	"-t": "--threads", "-tb": "--threads-batch", "-C": "--cpu-mask", "-Cr": "--cpu-range", "-Cb": "--cpu-mask-batch",
	"-Crb": "--cpu-range-batch", "-c": "--ctx-size", "-b": "--batch-size", "-ub": "--ubatch-size", "-n": "--predict",
	"--n-predict": "--predict", "-cb": "--cont-batching", "-nocb": "--no-cont-batching", "-sps": "--slot-prompt-similarity",
	"-dt": "--defrag-thold", "-cram": "--cache-ram", "-ngl": "--gpu-layers", "--n-gpu-layers": "--gpu-layers",
	"-sm": "--split-mode", "-ts": "--tensor-split", "-mg": "--main-gpu", "-dev": "--device", "-fa": "--flash-attn",
	"-ctk": "--cache-type-k", "-ctv": "--cache-type-v", "-nkvo": "--no-kv-offload", "-kvo": "--kv-offload",
	"-kvu": "--kv-unified", "-nr": "--no-repack", "-ot": "--override-tensor", "-cmoe": "--cpu-moe",
	"-ncmoe": "--n-cpu-moe", "-fit": "--fit", "-fitt": "--fit-target", "-fitc": "--fit-ctx", "-s": "--seed",
	"-l": "--logit-bias",
}

// nodeArgs are set by the node from config.json keys; args may not repeat them.
var nodeArgs = map[string]string{
	"--model": "model", "-m": "model", "--mmproj": "mmproj", "-mm": "mmproj", "--host": "", "--port": "", "--alias": "",
	"-a": "", "--parallel": "parallel", "-np": "parallel",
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
	for i := 0; i < len(c.Args); i++ {
		a := c.Args[i]
		name, val, hasEq := strings.Cut(a, "=")
		key := name
		if strings.HasPrefix(key, "--") {
			key = strings.ReplaceAll(key, "_", "-") // llama-server reads --ctx_size as --ctx-size
		}
		if !strings.HasPrefix(key, "-") || key == "-" || key == "--" {
			return fmt.Errorf("llm %s: args: unexpected %q (only llama-server flags from the allowed list, docs/LLM.md)", c.ID, a)
		}
		if l, ok := argAliases[key]; ok {
			key = l
		}
		kind, ok := allowedArgs[key]
		if !ok {
			if what, set := nodeArgs[key]; set {
				if what == "" {
					return fmt.Errorf("llm %s: args may not set %s (the node binds llama-server to 127.0.0.1 itself)", c.ID, name)
				}
				return fmt.Errorf("llm %s: args may not set %s (use the %q key of the llm entry)", c.ID, name, what)
			}
			return fmt.Errorf("llm %s: args: %s is not allowed (only performance, sampling and chat format flags, docs/LLM.md)", c.ID, name)
		}
		if key == "--no-jinja" && c.Tools {
			return fmt.Errorf("llm %s: tools needs llama-server's --jinja; remove --no-jinja from args", c.ID)
		}
		switch kind {
		case argNone:
			if hasEq {
				return fmt.Errorf("llm %s: args: %s takes no value", c.ID, name)
			}
			continue
		case argOptional:
			if !hasEq {
				if i+1 < len(c.Args) && (c.Args[i+1] == "on" || c.Args[i+1] == "off" || c.Args[i+1] == "auto") {
					i++
				}
				continue
			}
		default:
			if !hasEq {
				if i+1 >= len(c.Args) {
					return fmt.Errorf("llm %s: args: %s needs a value", c.ID, name)
				}
				i++
				val = c.Args[i]
			}
		}
		if err := argValueOK(kind, val); err != nil {
			return fmt.Errorf("llm %s: args: %s: %v", c.ID, name, err)
		}
	}
	return nil
}

// argValueOK refuses values that llama-server could read as another flag, and anything but a short name for
// --chat-template (no inline template text, which could be mistaken for a file name).
func argValueOK(kind int, v string) error {
	switch {
	case v == "":
		return fmt.Errorf("empty value")
	case len(v) > 1024:
		return fmt.Errorf("value longer than 1024 bytes")
	case strings.HasPrefix(v, "-") && !negNumber.MatchString(v):
		return fmt.Errorf("value %q looks like a flag", v)
	case strings.ContainsAny(v, "\x00\r\n"):
		return fmt.Errorf("value has a control character")
	case kind == argOptional && v != "on" && v != "off" && v != "auto":
		return fmt.Errorf("value must be on, off or auto")
	case kind == argName && !tmplName.MatchString(v):
		return fmt.Errorf("only a built-in template name (letters, digits, '.', '_', '-'); template files are not allowed")
	}
	return nil
}
