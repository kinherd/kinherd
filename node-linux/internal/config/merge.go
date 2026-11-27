// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"kinherd.dev/hub/node-linux/internal/llm"
)

// AddLLM appends chat models to config.json's "llm" list and returns the ones it added and the backup it made.
//
// It edits the file as JSON, not through Settings, so every other key (the guest policy above all) stays exactly as
// the user wrote it, and keys that were absent stay absent (their defaults keep applying). An entry is skipped when
// the list already has its id or its model file, so running it again changes nothing. Before an existing file is
// rewritten it is copied to config.json.bak-<UTC time> (0600); a missing file is created with only "llm".
func AddLLM(p Paths, add []llm.Config, now time.Time) (added []llm.Config, backup string, err error) {
	d, err := readLLMDoc(p)
	if err != nil {
		return nil, "", err
	}
	list := d.list
	ids, models := map[string]bool{}, map[string]bool{}
	for _, raw := range list {
		var c llm.Config
		if json.Unmarshal(raw, &c) == nil {
			ids[c.ID] = true
			if c.Model != "" {
				models[SamePath(c.Model)] = true
			}
		}
	}
	for _, c := range add {
		if err := c.Check(); err != nil {
			return nil, "", err
		}
		if ids[c.ID] || (c.Model != "" && models[SamePath(c.Model)]) {
			continue
		}
		b, err := json.Marshal(c)
		if err != nil {
			return nil, "", err
		}
		list = append(list, b)
		ids[c.ID] = true
		if c.Model != "" {
			models[SamePath(c.Model)] = true
		}
		added = append(added, c)
	}
	if len(added) == 0 {
		return nil, "", nil
	}
	d.list = list
	if backup, err = d.write(now); err != nil {
		return nil, backup, err
	}
	return added, backup, nil
}

// SetLLMPins writes pins as the digests of chat model id in config.json (sha256, mmprojSha256 when it has an
// mmproj, draftSha256 when it has a draft, binarySha256, librarySha256), keeping every other field, with a backup like AddLLM.
func SetLLMPins(p Paths, id string, pins llm.Pins, now time.Time) (backup string, err error) {
	d, err := readLLMDoc(p)
	if err != nil {
		return "", err
	}
	found := false
	for i, raw := range d.list {
		var c llm.Config
		if json.Unmarshal(raw, &c) != nil || c.ID != id {
			continue
		}
		var e map[string]json.RawMessage
		if err := json.Unmarshal(raw, &e); err != nil {
			return "", fmt.Errorf("config.json llm %s: %w (not changed)", id, err)
		}
		set := func(k string, v any) {
			for old := range e { // encoding/json would read "SHA256" as sha256 too: keep one spelling
				if old != k && strings.EqualFold(old, k) {
					delete(e, old)
				}
			}
			b, _ := json.Marshal(v)
			e[k] = b
		}
		set("sha256", llm.Hashes(pins.Model))
		if c.MMProj != "" {
			set("mmprojSha256", pins.MMProj)
		}
		if c.Draft != "" {
			set("draftSha256", pins.Draft)
		}
		if c.Lora != "" {
			set("loraSha256", pins.Lora)
		}
		set("binarySha256", pins.Binary)
		libs := pins.Libraries
		if libs == nil {
			libs = map[string]string{}
		}
		set("librarySha256", libs)
		if d.list[i], err = json.Marshal(e); err != nil {
			return "", err
		}
		found = true
	}
	if !found {
		return "", fmt.Errorf("config.json has no chat model %q", id)
	}
	return d.write(now)
}

// llmDoc is config.json read for an edit of its "llm" list.
type llmDoc struct {
	path   string
	old    []byte
	exists bool
	doc    map[string]json.RawMessage
	key    string
	list   []json.RawMessage // kept raw, so fields this version does not know survive
}

func readLLMDoc(p Paths) (*llmDoc, error) {
	path := filepath.Join(p.Config, "config.json")
	old, err := os.ReadFile(path)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	doc := map[string]json.RawMessage{}
	if exists && len(bytes.TrimSpace(old)) > 0 {
		if err := json.Unmarshal(old, &doc); err != nil {
			return nil, fmt.Errorf("config.json: %w (not changed)", err)
		}
	}
	// encoding/json matches struct fields case-insensitively, so "LLM" or "Llm" is what LoadSettings reads as llm:
	// reuse the spelling the user chose, and refuse to guess between several.
	key := "llm"
	var variants []string
	for k := range doc {
		if strings.EqualFold(k, "llm") {
			variants = append(variants, k)
		}
	}
	switch len(variants) {
	case 0:
	case 1:
		key = variants[0]
	default:
		sort.Strings(variants)
		return nil, fmt.Errorf("config.json has %s: keep one of them (not changed)", strings.Join(variants, " and "))
	}
	var list []json.RawMessage
	if raw, ok := doc[key]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, fmt.Errorf("config.json llm: %w (not changed)", err)
		}
	}
	return &llmDoc{path: path, old: old, exists: exists, doc: doc, key: key, list: list}, nil
}

// write puts d.list back and writes config.json, backing up an existing file first.
func (d *llmDoc) write(now time.Time) (backup string, err error) {
	path, old, exists, doc, key, list := d.path, d.old, d.exists, d.doc, d.key, d.list
	lb, err := json.Marshal(list)
	if err != nil {
		return "", err
	}
	doc[key] = lb
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}
	// the result must still load, or nothing is written
	var check Settings
	if err := json.Unmarshal(out, &check); err != nil {
		return "", fmt.Errorf("config.json would not load after the change: %w (not changed)", err)
	}
	// A symlinked config.json (e.g. into a dotfiles repository) is updated at its target; renaming over the
	// link would replace it with a plain file and leave the target behind.
	target := path
	if fi, lerr := os.Lstat(path); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
		if target, err = filepath.EvalSymlinks(path); err != nil {
			return "", fmt.Errorf("config.json: %w (not changed)", err)
		}
	}
	if exists {
		if backup, err = writeBackup(path+".bak-"+now.UTC().Format("20060102T150405Z"), old); err != nil {
			return "", fmt.Errorf("backing up config.json: %w (not changed)", err)
		}
	}
	if target == path {
		err = WriteSecret(path, append(out, '\n'))
	} else {
		err = replaceFile(target, append(out, '\n'))
	}
	if err != nil {
		return backup, err
	}
	return backup, nil
}

// writeBackup writes b to a new 0600 file named base, or base-1, base-2, … when that exists already: a backup
// never overwrites an earlier one (two runs within the same second).
func writeBackup(base string, b []byte) (string, error) {
	for i := 0; i < 1000; i++ {
		name := base
		if i > 0 {
			name = fmt.Sprintf("%s-%d", base, i)
		}
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		_, werr := f.Write(b)
		if serr := f.Sync(); werr == nil {
			werr = serr
		}
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			os.Remove(name)
			return "", werr
		}
		return name, nil
	}
	return "", fmt.Errorf("too many backups named %s-*", base)
}

// replaceFile atomically replaces the regular file path (a symlink's target) with b, 0600, in its own directory,
// without changing that directory's permissions.
func replaceFile(path string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// SamePath is path in a form two spellings of one file compare equal in (absolute, cleaned, symlinks resolved
// when possible).
func SamePath(path string) string {
	if strings.HasPrefix(path, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(h, path[2:])
		}
	}
	if a, err := filepath.Abs(path); err == nil {
		path = a
	}
	if r, err := filepath.EvalSymlinks(path); err == nil {
		path = r
	}
	return filepath.Clean(path)
}
