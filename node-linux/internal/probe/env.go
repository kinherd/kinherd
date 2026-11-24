// SPDX-License-Identifier: Apache-2.0

package probe

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Env is everything the probe reads, so tests can run it against fixture trees (testdata/<machine>/) instead of
// the live system.
type Env struct {
	// GOOS selects the probe flavour: "darwin" reads macOS through sysctl, sw_vers, vm_stat, pmset and
	// system_profiler (macos.go); anything else is the Linux probe.
	GOOS string
	// FS is the root file system ("/" → os.DirFS("/")); paths are given without the leading slash.
	FS fs.FS
	// Run runs a helper tool (lspci, vulkaninfo, nvidia-smi, …) with a timeout; nil = no tools. It must return an
	// error when the tool is missing.
	Run func(name string, args ...string) ([]byte, error)
	// Uname returns the kernel release and machine.
	Uname func() (release, machine string)
	// Access reports whether this user can open path read-write (device nodes).
	Access func(path string) bool
	// Statfs returns free and total bytes of the file system holding dir.
	Statfs func(dir string) (free, total uint64, err error)
	// DataDir is the node's data directory (only its file system is reported, never the path).
	DataDir string
	// Getenv reads an environment variable (LD_LIBRARY_PATH).
	Getenv func(string) string
	// Now is the clock (takenAt).
	Now func() time.Time
}

// LiveEnv is the running system.
func LiveEnv(dataDir string) Env {
	return Env{
		GOOS: runtime.GOOS,
		FS:   os.DirFS("/"),
		Run: func(name string, args ...string) ([]byte, error) {
			p, err := exec.LookPath(name)
			if err != nil {
				return nil, err
			}
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, p, args...)
			cmd.Env = append(os.Environ(), "LC_ALL=C")
			var out bytes.Buffer
			cmd.Stdout = &out
			err = cmd.Run()
			return out.Bytes(), err
		},
		Uname: uname,
		Access: func(p string) bool {
			f, err := os.OpenFile(p, os.O_RDWR, 0)
			if err != nil {
				return false
			}
			f.Close()
			return true
		},
		Statfs:  statfs,
		DataDir: dataDir,
		Getenv:  os.Getenv,
		Now:     time.Now,
	}
}

func cstr[T int8 | uint8](b []T) string {
	var sb strings.Builder
	for _, c := range b {
		if c == 0 {
			break
		}
		sb.WriteByte(byte(c))
	}
	return sb.String()
}

func (e Env) read(p string) string {
	b, err := fs.ReadFile(e.FS, strings.TrimPrefix(p, "/"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(bytes.TrimRight(b, "\x00\n")))
}

func (e Env) readInt(p string) (int64, bool) {
	s := e.read(p)
	if s == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil
}

func (e Env) exists(p string) bool {
	_, err := fs.Stat(e.FS, strings.TrimPrefix(p, "/"))
	return err == nil
}

func (e Env) list(dir string) []string {
	ents, err := fs.ReadDir(e.FS, strings.TrimPrefix(dir, "/"))
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(ents))
	for _, d := range ents {
		out = append(out, d.Name())
	}
	sort.Strings(out)
	return out
}

func (e Env) glob(pattern string) []string {
	m, _ := fs.Glob(e.FS, strings.TrimPrefix(pattern, "/"))
	for i := range m {
		m[i] = "/" + m[i]
	}
	sort.Strings(m)
	return m
}

func (e Env) run(name string, args ...string) (string, bool) {
	if e.Run == nil {
		return "", false
	}
	b, err := e.Run(name, args...)
	if err != nil && len(b) == 0 {
		return "", false
	}
	return string(b), true
}

func (e Env) access(p string) bool {
	return e.Access != nil && e.Access(p)
}

// libDirs are the directories searched for shared libraries.
func (e Env) libDirs() []string {
	dirs := []string{}
	if e.Getenv != nil {
		for _, d := range strings.Split(e.Getenv("LD_LIBRARY_PATH"), ":") {
			if d != "" {
				dirs = append(dirs, d)
			}
		}
	}
	dirs = append(dirs, "/lib", "/lib64", "/usr/lib", "/usr/lib64", "/usr/local/lib", "/usr/local/lib64")
	for _, t := range []string{"x86_64-linux-gnu", "aarch64-linux-gnu", "arm-linux-gnueabihf"} {
		dirs = append(dirs, "/usr/lib/"+t, "/lib/"+t, "/usr/local/lib/"+t)
	}
	return dirs
}

// findLib returns the first library matching one of the glob names (e.g. "libvulkan.so*") in the library dirs.
func (e Env) findLib(names ...string) string {
	for _, d := range e.libDirs() {
		for _, n := range names {
			if m := e.glob(path.Join(d, n)); len(m) > 0 {
				return m[0]
			}
		}
	}
	return ""
}
