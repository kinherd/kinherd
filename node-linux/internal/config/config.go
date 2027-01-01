// SPDX-License-Identifier: Apache-2.0

// Package config holds the node's settings, credentials and paths. Everything lives in the user's own XDG
// directories; secrets are written 0600 in a 0700 directory, atomically.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"kinherd.dev/hub/node-linux/internal/guest"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/llm"
	"kinherd.dev/hub/node-linux/internal/trust"
)

// App is the directory name under the XDG roots. It keeps the name from before the rename to Kinherd, so an
// upgraded node keeps its pairing, node key, sealing keys and models (docs/private/KINHERD-MIGRATION.md).
const App = "aigw-node"

// ServiceName is the systemd user unit (kinherd-node.service) and the launchd log name. LegacyServiceName is the
// unit name of releases before the rename; `kinherd-node install` removes such a unit when it installs the new one.
const (
	ServiceName       = "kinherd-node"
	LegacyServiceName = "aigw-node"
)

// Paths are the node's directories.
type Paths struct {
	Config string // $XDG_CONFIG_HOME/aigw-node: config.json, credentials.json (0600)
	Data   string // $XDG_DATA_HOME/aigw-node: models/, cache/
	State  string // $XDG_STATE_HOME/aigw-node: status.json, recipes.json
}

// DefaultPaths follows the XDG base directory spec. AIGW_NODE_HOME puts all three under one directory (tests,
// containers).
func DefaultPaths() (Paths, error) {
	if h := os.Getenv("AIGW_NODE_HOME"); h != "" {
		return Paths{Config: filepath.Join(h, "config"), Data: filepath.Join(h, "data"), State: filepath.Join(h, "state")}, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, err
	}
	x := func(env, def string) string {
		if v := os.Getenv(env); filepath.IsAbs(v) {
			return filepath.Join(v, App)
		}
		return filepath.Join(home, def, App)
	}
	return Paths{Config: x("XDG_CONFIG_HOME", ".config"), Data: x("XDG_DATA_HOME", ".local/share"), State: x("XDG_STATE_HOME", ".local/state")}, nil
}

// Models is the installed-packages directory.
func (p Paths) Models() string { return filepath.Join(p.Data, "models") }

// Cache holds generated reference models.
func (p Paths) Cache() string { return filepath.Join(p.Data, "cache") }

// Settings is config.json.
type Settings struct {
	Name             string       `json:"name,omitempty"`             // node label in hello (default: the machine model)
	Policy           guest.Policy `json:"policy"`                     //
	Threads          int          `json:"threads,omitempty"`          // interpreter threads per model (0: half the CPUs, ≤ 4)
	MemoryLimitMB    int          `json:"memoryLimitMB"`              // budget for loaded models + the Go heap's soft limit
	MaxInFlight      int          `json:"maxInFlight"`                // jobs at once
	QueueSize        int          `json:"queueSize"`                  // waiting jobs per model before 429
	AutoApplyRecipes *bool        `json:"autoApplyRecipes"`           // default: on when the publisher keys were verified at pairing
	RequireSignature bool         `json:"requireSignature"`           // refuse unsigned / unknown-key packages
	TFLiteLibrary    string       `json:"tfliteLibrary,omitempty"`    // explicit path of the TFLite C library
	BenchBudgetSec   float64      `json:"benchBudgetSec"`             // probe micro-benchmarks at start (0 = skip)
	SendProbe        bool         `json:"sendProbe"`                  // include the probe in hello (docs/DEVICE_PROBE.md)
	RequestTimeoutS  int          `json:"requestTimeoutSeconds"`      //
	AutoUpdate       *bool        `json:"autoUpdate"`                 // install updates from the hub by itself (default true; docs/UPDATES.md)
	UpdateChannel    string       `json:"updateChannel,omitempty"`    // default "stable"
	UpdateCheckHours float64      `json:"updateCheckHours,omitempty"` // default 6
	// RevocationMaxAgeHours: how long the node serves other owners without hearing its hub's revocation list
	// (default 24; docs/REVOCATION.md). RevocationFetchMinutes: how often it asks the hub for it (default 15).
	RevocationMaxAgeHours  float64 `json:"revocationMaxAgeHours,omitempty"`
	RevocationFetchMinutes float64 `json:"revocationFetchMinutes,omitempty"`
	// LLM are chat models served by llama.cpp's llama-server (docs/LLM.md).
	LLM []llm.Config `json:"llm,omitempty"`
	// NodeMemoryMaxMB is the memory cap of the node's own systemd service when it has chat models (default
	// NodeMemoryMB; each llama-server has its own cap, llm[].memoryMaxMB; docs/LLM.md).
	NodeMemoryMaxMB int `json:"nodeMemoryMaxMB,omitempty"`
}

// NodeMemoryMB is NodeMemoryMaxMB; when it is not set, max(512, memoryLimitMB + 256) when models run inside the
// node (inNode: packages are installed), else 512.
func (s Settings) NodeMemoryMB(inNode bool) int {
	if s.NodeMemoryMaxMB > 0 {
		return s.NodeMemoryMaxMB
	}
	if inNode {
		return max(512, s.MemoryLimitMB+256)
	}
	return 512
}

// ModelsInNode reports whether models run inside the node: its models directory has packages.
func (p Paths) ModelsInNode() bool {
	ents, err := os.ReadDir(p.Models())
	return err == nil && len(ents) > 0
}

// RevocationMaxAge is RevocationMaxAgeHours as a duration (default 24 h).
func (s Settings) RevocationMaxAge() time.Duration {
	if s.RevocationMaxAgeHours <= 0 {
		return 24 * time.Hour
	}
	return time.Duration(s.RevocationMaxAgeHours * float64(time.Hour))
}

// RevocationFetch is RevocationFetchMinutes as a duration (default 15 min, at least 1 min).
func (s Settings) RevocationFetch() time.Duration {
	if s.RevocationFetchMinutes <= 0 {
		return 15 * time.Minute
	}
	return max(time.Minute, time.Duration(s.RevocationFetchMinutes*float64(time.Minute)))
}

// AutoUpdateOn reports whether the node installs updates by itself.
func (s Settings) AutoUpdateOn() bool { return s.AutoUpdate == nil || *s.AutoUpdate }

// Channel is the update channel.
func (s Settings) Channel() string {
	if s.UpdateChannel == "" {
		return "stable"
	}
	return s.UpdateChannel
}

// Defaults are the settings of a fresh install.
func Defaults() Settings {
	on := true
	return Settings{Policy: guest.DefaultPolicy(), MemoryLimitMB: 1024, MaxInFlight: 2, QueueSize: 4, RequireSignature: true,
		BenchBudgetSec: 30, SendProbe: true, RequestTimeoutS: 60, AutoUpdate: &on}
}

// Credentials is credentials.json: the node token and what was pinned at pairing.
type Credentials struct {
	Hub          string         `json:"hub"`   // base URL the pairing was redeemed at
	WSURL        string         `json:"wsUrl"` // node link
	HubName      string         `json:"hubName,omitempty"`
	NodeName     string         `json:"nodeName,omitempty"`
	Token        string         `json:"token"`
	Pin          hub.Pin        `json:"pin"`
	LAN          []hub.Endpoint `json:"lan,omitempty"` // the hub's LAN endpoints from its last welcome (dialled first)
	Publishers   []trust.Key    `json:"trustedPublishers"`
	KeysVerified bool           `json:"keysVerified"` // the publisher keys were confirmed out of band (or by the user)
	Pending      bool           `json:"pending"`
	PairedAt     string         `json:"pairedAt"`
}

// LoadSettings reads config.json over the defaults (a missing file is the defaults).
func LoadSettings(p Paths) (Settings, error) {
	s := Defaults()
	b, err := os.ReadFile(filepath.Join(p.Config, "config.json"))
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, fmt.Errorf("config.json: %w", err)
	}
	return s, nil
}

// SaveSettings writes config.json.
func SaveSettings(p Paths, s Settings) error {
	b, _ := json.MarshalIndent(s, "", "  ")
	return WriteSecret(filepath.Join(p.Config, "config.json"), append(b, '\n'))
}

// LoadCredentials reads credentials.json; nil when not paired.
func LoadCredentials(p Paths) (*Credentials, error) {
	path := filepath.Join(p.Config, "credentials.json")
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if st, err := os.Stat(path); err == nil && st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s is readable by other users (mode %o); fix with chmod 600", path, st.Mode().Perm())
	}
	var c Credentials
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("credentials.json: %w", err)
	}
	return &c, nil
}

// SaveCredentials writes credentials.json (0600).
func SaveCredentials(p Paths, c *Credentials) error {
	defer lockCredentials(p)()
	return saveCredentials(p, c)
}

func saveCredentials(p Paths, c *Credentials) error {
	b, _ := json.MarshalIndent(c, "", "  ")
	return WriteSecret(filepath.Join(p.Config, "credentials.json"), append(b, '\n'))
}

// UpdateCredentials changes credentials.json with f while it still belongs to the pairing with token. After a new
// pairing or a reset it writes nothing: a node that still runs with the old token never puts that one back.
func UpdateCredentials(p Paths, token string, f func(*Credentials)) error {
	defer lockCredentials(p)()
	c, err := LoadCredentials(p)
	if err != nil || c == nil || c.Token != token {
		return err
	}
	f(c)
	return saveCredentials(p, c)
}

// RemoveCredentials deletes credentials.json.
func RemoveCredentials(p Paths) error {
	defer lockCredentials(p)()
	if err := os.Remove(filepath.Join(p.Config, "credentials.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// lockCredentials keeps the other writers of credentials.json out (the running node, `pair` and `reset`) until the
// returned function runs. Where the file system has no locks the write goes on without one.
func lockCredentials(p Paths) (unlock func()) {
	f, err := os.OpenFile(filepath.Join(p.Config, "credentials.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return func() {}
	}
	for err = syscall.EINTR; err == syscall.EINTR; {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	}
	return func() { f.Close() } // closing releases the lock
}

// WriteSecret writes a file 0600 in a 0700 directory, atomically (temp file + rename), and waits until it is on disk.
func WriteSecret(path string, b []byte) error { return write(path, b, true) }

func write(path string, b []byte, sync bool) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	_ = os.Chmod(filepath.Dir(path), 0o700)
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
	if sync {
		if err := tmp.Sync(); err != nil {
			tmp.Close()
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// WriteJSON writes a non-secret state file (0600 anyway: it is nobody else's business).
func WriteJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return WriteSecret(path, append(b, '\n'))
}

// WriteSnapshot is WriteJSON without waiting for the disk, for a file that is written often and may be lost.
func WriteSnapshot(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return write(path, append(b, '\n'), false)
}
