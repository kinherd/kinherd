// SPDX-License-Identifier: Apache-2.0

package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/llm"
	"kinherd.dev/hub/node-linux/internal/node"
)

// cmdPin shows the pinned digests of the chat models' files (docs/LLM.md, "Pinning"). With --reset it hashes the
// files as they are now and makes that the pin, after an intended upgrade: in the state directory and as the
// digests in config.json. The running node uses the new pins after a restart.
func cmdPin(args []string) error {
	fs := flag.NewFlagSet("pin", flag.ExitOnError)
	reset := fs.Bool("reset", false, "pin the files as they are now (after an intended upgrade) and write the digests into config.json; prints the old and new digests")
	fs.Parse(flagsFirst(args)) // `pin ID --reset` works too
	if fs.NArg() > 1 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(1))
	}
	p := paths()
	s, err := config.LoadSettings(p)
	if err != nil {
		return err
	}
	creds, err := config.LoadCredentials(p)
	if err != nil {
		return err
	}
	packages, err := node.PackageChats(p, s, creds, findLlamaServer)
	if err != nil {
		return err
	}
	return pinModels(os.Stdout, p, s.LLM, packages, fs.Arg(0), *reset, time.Now())
}

// pinModels shows or renews the pins of config.json's entries and of the chat packages. A package's model stays pinned by
// its signed manifest: only its llama-server gets new pins.
func pinModels(w io.Writer, p config.Paths, entries, packages []llm.Config, id string, reset bool, now time.Time) error {
	found, renewed := false, false
	for i, c := range append(slices.Clone(entries), packages...) {
		pf, isPackage := filepath.Join(p.State, llm.PinFileName), i >= len(entries)
		if isPackage {
			pf = filepath.Join(p.State, llm.PackagePinFileName)
		}
		if (id != "" && c.ID != id) || c.URL != "" {
			continue
		}
		found = true
		inConfig := !isPackage && (len(c.SHA256) > 0 || c.BinarySHA256 != "")
		stored, err := llm.StoredPins(c, pf)
		if err != nil {
			return err
		}
		old := stored
		if inConfig {
			old = llm.Pins{Model: c.SHA256, MMProj: c.MMProjSHA256, Draft: c.DraftSHA256, Lora: c.LoraSHA256, Binary: c.BinarySHA256, Libraries: c.LibrarySHA256}
		}
		if isPackage { // these digests are not first-use pins: the signed manifest's, and those of the entry with the program
			old.Model, old.Lora = c.SHA256, c.LoraSHA256
			if c.BinarySHA256 != "" {
				old.Binary, old.Libraries = c.BinarySHA256, c.LibrarySHA256
			}
		}
		fmt.Fprintf(w, "%s (%s)\n", c.ID, c.PinSource(pf))
		if !reset {
			printPins(w, old, llm.Pins{}, false)
			continue
		}
		if isPackage && c.BinarySHA256 != "" {
			entry := entries[node.ProgramEntry(entries)].ID
			if id == "" || id == entry { // entries come first
				fmt.Fprintf(w, "  its llama-server is pinned by the entry %q in config.json, renewed above\n", entry)
				continue
			}
			fmt.Fprintf(w, "  its llama-server is pinned by the entry %q in config.json: kinherd-node pin --reset %s renews it\n", entry, entry)
			continue
		}
		bin, err := c.ResolveBinary()
		if err != nil {
			return err
		}
		pins, err := llm.PinNow(c, bin, pf)
		if err != nil {
			return fmt.Errorf("%s: %w", c.ID, err)
		}
		renewed = true
		if isPackage {
			pins.Model, pins.Lora = c.SHA256, c.LoraSHA256
		} else { // config.json gets the digests, so they are pins with or without a state directory
			backup, err := config.SetLLMPins(p, c.ID, pins, now)
			if err != nil {
				return err
			}
			if backup != "" {
				fmt.Fprintf(w, "  config.json updated (backup %s)\n", backup)
			}
		}
		printPins(w, old, pins, true)
	}
	if id != "" && !found {
		return fmt.Errorf("no chat model %q started by the node, in config.json or as a package", id)
	}
	if reset && found && !renewed {
		return fmt.Errorf("%s: no pin renewed", id)
	}
	if renewed {
		fmt.Fprintln(w, "restart the node to use the new pins (kinherd-node install --restart)")
	}
	return nil
}

// printPins prints one line per file: its digest, or with reset "old → new".
func printPins(w io.Writer, old, cur llm.Pins, reset bool) {
	line := func(role, o, n string) {
		switch {
		case !reset && o == "":
			fmt.Fprintf(w, "  %-28s unpinned\n", role)
		case !reset:
			fmt.Fprintf(w, "  %-28s %s\n", role, o)
		case o == n:
			fmt.Fprintf(w, "  %-28s %s (unchanged)\n", role, n)
		default:
			if o == "" {
				o = "(none)"
			}
			fmt.Fprintf(w, "  %-28s %s → %s\n", role, o, n)
		}
	}
	model := old.Model
	if reset {
		model = cur.Model
	}
	for i := range max(len(model), 1) {
		o, n := "", ""
		if i < len(old.Model) {
			o = old.Model[i]
		}
		if i < len(cur.Model) {
			n = cur.Model[i]
		}
		role := "model"
		if len(model) > 1 {
			role = fmt.Sprintf("model shard %d/%d", i+1, len(model))
		}
		line(role, o, n)
	}
	if old.MMProj != "" || cur.MMProj != "" {
		line("mmproj", old.MMProj, cur.MMProj)
	}
	if old.Draft != "" || cur.Draft != "" {
		line("draft", old.Draft, cur.Draft)
	}
	if old.Lora != "" || cur.Lora != "" {
		line("lora", old.Lora, cur.Lora)
	}
	line("llama-server", old.Binary, cur.Binary)
	names := map[string]bool{}
	for k := range old.Libraries {
		names[k] = true
	}
	for k := range cur.Libraries {
		names[k] = true
	}
	var sorted []string
	for k := range names {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	for _, k := range sorted {
		if reset && cur.Libraries[k] == "" {
			fmt.Fprintf(w, "  %-28s %s → (gone)\n", "library "+k, old.Libraries[k])
			continue
		}
		line("library "+k, old.Libraries[k], cur.Libraries[k])
	}
}

// flagsFirst moves the flags (all of them booleans here) before the other arguments, so they may come anywhere.
func flagsFirst(args []string) []string {
	var flags, rest []string
	for i, a := range args {
		if a == "--" {
			rest = append(rest, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") {
			flags = append(flags, a)
		} else {
			rest = append(rest, a)
		}
	}
	return append(flags, rest...)
}
