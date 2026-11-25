// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"bufio"
	"bytes"
	"context"
	"debug/elf"
	"debug/macho"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// isLlamaLib reports whether name is one of llama.cpp's own libraries or ggml backend plugins.
func isLlamaLib(name string) bool { return hasPrefix(name, llamaLibs) && libRe.MatchString(name) }

// runtimeFiles are the files besides the model that llama-server at realBin runs: its shared libraries and ggml
// backend plugins, and its Metal kernels. Pinned are
//   - every library and *.metallib in the binary's own directory, and kernels/*.metal there (its working
//     directory);
//   - llama.cpp's libraries (libllama*, libggml*, libmtmd*) the binary links, followed through their own links
//     (LC_LOAD_DYLIB with LC_RPATH on macOS, DT_NEEDED with RUNPATH / RPATH and the system directories on Linux);
//   - llama.cpp's libraries and *.metallib in ../lib, in the directories of those linked libraries, in the
//     backend directory compiled into libggml when it can be found, and in Homebrew's ggml keg.
//
// Each file is listed once, by its real path.
func runtimeFiles(realBin string) ([]string, error) {
	binDir := filepath.Dir(realBin)
	seen := map[string]bool{}
	var out []string
	add := func(path string) {
		real, err := filepath.EvalSymlinks(path)
		if err != nil {
			return // a dangling link: nothing to load
		}
		if fi, err := os.Stat(real); err != nil || !fi.Mode().IsRegular() || seen[real] {
			return
		}
		seen[real] = true
		out = append(out, real)
	}
	scan := func(dir string, all bool) {
		ents, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range ents {
			n := e.Name()
			if strings.HasSuffix(n, ".metallib") || (all && libRe.MatchString(n)) || isLlamaLib(n) {
				add(filepath.Join(dir, n))
			}
		}
	}
	scan(binDir, true)
	if ks, _ := filepath.Glob(filepath.Join(binDir, "kernels", "*.metal")); len(ks) > 0 {
		for _, k := range ks {
			add(k)
		}
	}
	dirs := map[string]bool{filepath.Join(filepath.Dir(binDir), "lib"): true}
	if i := strings.Index(realBin, "/Cellar/"); i > 0 { // Homebrew: the ggml keg, when llama.cpp uses it
		for _, d := range []string{"lib", "libexec"} {
			dirs[filepath.Join(realBin[:i], "opt", "ggml", d)] = true
		}
	}
	for _, l := range linkedLlamaLibs(realBin) {
		add(l)
		dirs[filepath.Dir(l)] = true
	}
	scanned, read := map[string]bool{}, map[string]bool{}
	for round := 0; round < 4; round++ { // a library found in one directory may name another backend directory
		for _, f := range append([]string{}, out...) {
			if strings.HasPrefix(filepath.Base(f), "libggml") && !read[f] {
				read[f] = true
				for _, d := range backendDirs(f) {
					dirs[d] = true
				}
			}
		}
		more := false
		for d := range dirs {
			if !scanned[d] {
				scanned[d], more = true, true
				scan(d, false)
			}
		}
		if !more {
			break
		}
	}
	sort.Strings(out)
	names := map[string]string{}
	for _, l := range out {
		if o, dup := names[filepath.Base(l)]; dup {
			return nil, refused("two files named %s (%s and %s); refusing to start llama-server", filepath.Base(l), o, l)
		}
		names[filepath.Base(l)] = l
	}
	return out, nil
}

// linkedLlamaLibs are llama.cpp's libraries that exe links, directly or through another of them.
func linkedLlamaLibs(exe string) []string {
	seen := map[string]bool{}
	var out []string
	exeRpaths := []string(nil)
	var walk func(file string, depth int)
	walk = func(file string, depth int) {
		if depth > 8 {
			return
		}
		needed, rpaths, kind := dynDeps(file)
		if file == exe {
			exeRpaths = rpaths
		}
		for _, n := range needed {
			if !isLlamaLib(filepath.Base(n)) {
				continue
			}
			p := resolveDep(n, file, exe, append(append([]string{}, rpaths...), exeRpaths...), kind)
			if p == "" {
				continue
			}
			real, err := filepath.EvalSymlinks(p)
			if err != nil || seen[real] {
				continue
			}
			seen[real] = true
			out = append(out, real)
			walk(real, depth+1)
		}
	}
	walk(exe, 0)
	return out
}

// dynDeps reads file's dynamic dependencies and its library search paths ("elf", "macho", or "" when it is
// neither).
func dynDeps(file string) (needed, rpaths []string, kind string) {
	if f, err := elf.Open(file); err == nil {
		defer f.Close()
		needed, _ = f.ImportedLibraries()
		rp, _ := f.DynString(elf.DT_RUNPATH)
		if len(rp) == 0 {
			rp, _ = f.DynString(elf.DT_RPATH)
		}
		for _, r := range rp {
			for _, d := range strings.Split(r, ":") {
				d = strings.ReplaceAll(strings.ReplaceAll(d, "${ORIGIN}", filepath.Dir(file)), "$ORIGIN", filepath.Dir(file))
				if d != "" {
					rpaths = append(rpaths, d)
				}
			}
		}
		return needed, rpaths, "elf"
	}
	var mf *macho.File
	if f, err := macho.Open(file); err == nil {
		mf = f
	} else if ff, err := macho.OpenFat(file); err == nil {
		defer ff.Close()
		want := macho.CpuArm64
		if runtime.GOARCH == "amd64" {
			want = macho.CpuAmd64
		}
		for _, a := range ff.Arches {
			if a.Cpu == want {
				mf = a.File
			}
		}
	}
	if mf == nil {
		return nil, nil, ""
	}
	needed, _ = mf.ImportedLibraries()
	for _, l := range mf.Loads {
		if r, ok := l.(*macho.Rpath); ok {
			rpaths = append(rpaths, strings.ReplaceAll(r.Path, "@loader_path", filepath.Dir(file)))
		}
	}
	return needed, rpaths, "macho"
}

// resolveDep finds dependency name of file the way the dynamic loader would, "" when it is not found.
func resolveDep(name, file, exe string, rpaths []string, kind string) string {
	exists := func(p string) bool { fi, err := os.Stat(p); return err == nil && fi.Mode().IsRegular() }
	if kind == "macho" {
		var cands []string
		switch {
		case strings.HasPrefix(name, "@rpath/"):
			for _, r := range rpaths {
				r = strings.ReplaceAll(r, "@executable_path", filepath.Dir(exe))
				cands = append(cands, filepath.Join(r, strings.TrimPrefix(name, "@rpath/")))
			}
		case strings.HasPrefix(name, "@loader_path/"):
			cands = []string{filepath.Join(filepath.Dir(file), strings.TrimPrefix(name, "@loader_path/"))}
		case strings.HasPrefix(name, "@executable_path/"):
			cands = []string{filepath.Join(filepath.Dir(exe), strings.TrimPrefix(name, "@executable_path/"))}
		default:
			cands = []string{name}
		}
		for _, c := range cands {
			if exists(c) {
				return c
			}
		}
		return ""
	}
	if strings.Contains(name, "/") {
		if exists(name) {
			return name
		}
		return ""
	}
	for _, d := range append(rpaths, systemLibDirs()...) {
		if p := filepath.Join(d, name); exists(p) {
			return p
		}
	}
	return ""
}

// systemLibDirs are the Linux loader's default directories: /etc/ld.so.conf and the standard and multiarch ones.
func systemLibDirs() []string {
	arch := map[string]string{"amd64": "x86_64-linux-gnu", "arm64": "aarch64-linux-gnu", "arm": "arm-linux-gnueabihf",
		"riscv64": "riscv64-linux-gnu", "ppc64le": "powerpc64le-linux-gnu", "s390x": "s390x-linux-gnu"}[runtime.GOARCH]
	dirs := ldSoConf("/etc/ld.so.conf", 0)
	for _, d := range []string{"/lib", "/usr/lib", "/lib64", "/usr/lib64", "/usr/local/lib"} {
		if arch != "" {
			dirs = append(dirs, filepath.Join(d, arch))
		}
		dirs = append(dirs, d)
	}
	return dirs
}

func ldSoConf(path string, depth int) []string {
	f, err := os.Open(path)
	if err != nil || depth > 4 {
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if i := strings.IndexByte(l, '#'); i >= 0 {
			l = strings.TrimSpace(l[:i])
		}
		switch {
		case l == "":
		case strings.HasPrefix(l, "include "):
			pat := strings.TrimSpace(strings.TrimPrefix(l, "include "))
			if !filepath.IsAbs(pat) {
				pat = filepath.Join(filepath.Dir(path), pat)
			}
			ms, _ := filepath.Glob(pat)
			for _, m := range ms {
				out = append(out, ldSoConf(m, depth+1)...)
			}
		case filepath.IsAbs(l):
			out = append(out, l)
		}
	}
	return out
}

// pathString matches an absolute path stored as a C string.
var pathString = regexp.MustCompile(`/[A-Za-z0-9_.+@/-]{2,1000}\x00`)

// backendDirs are directories named in lib (such as the GGML_BACKEND_DIR compiled into libggml) that hold ggml
// backend plugins.
func backendDirs(lib string) []string {
	fi, err := os.Stat(lib)
	if err != nil || fi.Size() > 256<<20 {
		return nil
	}
	b, err := os.ReadFile(lib)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, m := range pathString.FindAll(b, -1) {
		d := string(bytes.TrimSuffix(m, []byte{0}))
		if seen[d] || !(strings.Contains(d, "lib") || strings.Contains(d, "ggml")) {
			continue
		}
		seen[d] = true
		if st, err := os.Stat(d); err != nil || !st.IsDir() {
			continue
		}
		if ms, _ := filepath.Glob(filepath.Join(d, "libggml-*")); len(ms) > 0 {
			out = append(out, d)
		}
	}
	return out
}

// errNoMaps: the system offers no way to list a process's mapped files here.
var errNoMaps = errors.New("cannot list the files llama-server mapped on this system")

// mappedFiles lists the files process pid has mapped; a variable for tests.
var mappedFiles = systemMappedFiles

// systemMappedFiles reads Linux /proc/<pid>/maps or macOS vmmap's listing.
func systemMappedFiles(pid int) ([]string, error) {
	switch runtime.GOOS {
	case "linux":
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
		if err != nil {
			return nil, err
		}
		var out []string
		for _, l := range strings.Split(string(b), "\n") {
			if f := strings.Fields(l); len(f) >= 6 && strings.HasPrefix(f[5], "/") {
				out = append(out, strings.Join(f[5:], " "))
			}
		}
		return out, nil
	case "darwin":
		if _, err := exec.LookPath("vmmap"); err != nil {
			return nil, errNoMaps
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		b, err := exec.CommandContext(ctx, "vmmap", "--wide", strconv.Itoa(pid)).Output()
		if err != nil {
			return nil, fmt.Errorf("vmmap: %w", err)
		}
		var out []string
		for _, l := range strings.Split(string(b), "\n") {
			if i := strings.Index(l, "SM="); i >= 0 {
				if j := strings.Index(l[i:], " /"); j >= 0 {
					out = append(out, strings.TrimSpace(l[i+j:]))
				}
			}
		}
		return out, nil
	}
	return nil, errNoMaps
}

// checkMapped stops a llama-server that mapped one of llama.cpp's libraries or a Metal library that is not
// pinned (watch).
func checkMapped(pid int, watch []Watch) error {
	files, err := mappedFiles(pid)
	if err != nil {
		return err
	}
	pinned := map[string]bool{}
	for _, w := range watch {
		pinned[w.Path] = true
	}
	for _, f := range files {
		n := filepath.Base(f)
		if !isLlamaLib(n) && !strings.HasSuffix(n, ".metallib") {
			continue
		}
		real, err := filepath.EvalSymlinks(f)
		if err != nil {
			real = f
		}
		if !pinned[real] {
			return refused("llama-server loaded %s, which is not pinned; stopped it", f)
		}
	}
	return nil
}
