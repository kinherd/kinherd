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
// Each file is listed once, by its real path. The directories scanned come back too: a new file in one of them is
// a change (Changed).
func runtimeFiles(realBin string) ([]string, []scanDir, error) {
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
	var scanned []scanDir
	scan := func(dir, kind string) {
		ents, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) { // expected but absent: its appearance is a change
			scanned = append(scanned, scanDir{Path: dir, Kind: kind, Absent: true})
			return
		}
		if err != nil {
			return
		}
		scanned = append(scanned, scanDir{Path: dir, Kind: kind})
		for _, e := range ents {
			if n := e.Name(); relevant(kind, n) {
				add(filepath.Join(dir, n))
			}
		}
	}
	scan(binDir, scanAll)
	scan(filepath.Join(binDir, "kernels"), scanKernels)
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
	done, read := map[string]bool{}, map[string]bool{}
	for round := 0; round < 4; round++ { // a library found in one directory may name another backend directory
		for _, f := range append([]string{}, out...) {
			if strings.HasPrefix(filepath.Base(f), "libggml") && !read[f] {
				read[f] = true
				present, absent := backendDirs(f)
				for _, d := range append(present, absent...) {
					dirs[d] = true
				}
			}
		}
		more := false
		for d := range dirs {
			if !done[d] {
				done[d], more = true, true
				scan(d, scanLlama)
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
			return nil, nil, refused("two files named %s (%s and %s); refusing to start llama-server", filepath.Base(l), o, l)
		}
		names[filepath.Base(l)] = l
	}
	sort.Slice(scanned, func(i, j int) bool { return scanned[i].Path < scanned[j].Path })
	return out, scanned, nil
}

// Kinds of scanned directories: which names in them llama-server may load.
const (
	scanAll     = "all"     // the binary's directory: every library and .metallib
	scanKernels = "kernels" // its kernels/: *.metal
	scanLlama   = "llama"   // elsewhere: llama.cpp's libraries and .metallib
)

// scanDir is a directory runtimeFiles scanned; Absent: it does not exist (yet).
type scanDir struct {
	Path, Kind string
	Absent     bool
}

func relevant(kind, name string) bool {
	switch kind {
	case scanKernels:
		return strings.HasSuffix(name, ".metal")
	case scanAll:
		return strings.HasSuffix(name, ".metallib") || libRe.MatchString(name)
	}
	return strings.HasSuffix(name, ".metallib") || isLlamaLib(name)
}

// listing is what Changed compares for a scanned directory: the directory's device and inode, and each relevant
// entry with its own stamp (not following symlinks).
func listing(d scanDir) (stamp, map[string]stamp, error) {
	fi, err := os.Stat(d.Path)
	if err != nil {
		return stamp{}, nil, err
	}
	ds, _ := stampOf(fi)
	ds = stamp{Dev: ds.Dev, Ino: ds.Ino} // its times change with any file, also ones llama-server never loads
	ents, err := os.ReadDir(d.Path)
	if err != nil {
		return stamp{}, nil, err
	}
	out := map[string]stamp{}
	for _, e := range ents {
		if !relevant(d.Kind, e.Name()) {
			continue
		}
		if fi, err := os.Lstat(filepath.Join(d.Path, e.Name())); err == nil {
			out[e.Name()], _ = stampOf(fi)
		}
	}
	return ds, out, nil
}

// linkedLlamaLibs are llama.cpp's libraries that exe links, directly or through another of them.
func linkedLlamaLibs(exe string) []string { return linkedLibs(exe, isLlamaLib) }

// linkedLibs are the libraries exe links (those whose file name passes keep), directly or through another of
// them, by their real paths.
func linkedLibs(exe string, keep func(string) bool) []string {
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
			if !keep(filepath.Base(n)) {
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

// elfInterp is the ELF interpreter (the dynamic loader) file names, "" when there is none.
func elfInterp(file string) string {
	f, err := elf.Open(file)
	if err != nil {
		return ""
	}
	defer f.Close()
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP && p.Filesz > 1 && p.Filesz < 4096 {
			b := make([]byte, p.Filesz)
			if _, err := p.ReadAt(b, 0); err == nil {
				return strings.TrimRight(string(b), "\x00")
			}
		}
	}
	return ""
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

// backendDirs are the directories named in lib (such as the GGML_BACKEND_DIR compiled into libggml): every
// existing one, and the absent ones that look like a directory path (at least two elements, no file extension at
// the end), whose appearance would be a change.
func backendDirs(lib string) (out, absent []string) {
	fi, err := os.Stat(lib)
	if err != nil || fi.Size() > 256<<20 {
		return nil, nil
	}
	b, err := os.ReadFile(lib)
	if err != nil {
		return nil, nil
	}
	seen := map[string]bool{}
	for _, m := range pathString.FindAll(b, -1) {
		d := filepath.Clean(string(bytes.TrimSuffix(m, []byte{0})))
		if seen[d] || !strings.Contains(strings.Trim(d, "/"), "/") {
			continue
		}
		seen[d] = true
		st, err := os.Stat(d)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if !strings.Contains(filepath.Base(d), ".") {
				absent = append(absent, d)
			}
		case err == nil && st.IsDir():
			out = append(out, d)
		}
	}
	return out, absent
}

// errNoMaps: the system offers no way to list a process's mapped files here.
var errNoMaps = errors.New("cannot list the files llama-server mapped on this system")

// mapping is one file a process mapped, with its inode (Linux: and device).
type mapping struct {
	Path     string
	Deleted  bool // Linux: the file was deleted after it was mapped
	Dev, Ino int64
	HasID    bool
}

// mappedFiles lists the files process pid has mapped; a variable for tests.
var mappedFiles = systemMappedFiles

// lsof is macOS's tool that lists a process's open and mapped files, without stopping the process (vmmap does).
const lsof = "/usr/sbin/lsof"

// systemMappedFiles reads Linux /proc/<pid>/maps or macOS lsof's listing.
func systemMappedFiles(ctx context.Context, pid int) ([]mapping, error) {
	switch runtime.GOOS {
	case "linux":
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
		if err != nil {
			return nil, err
		}
		return parseProcMaps(string(b)), nil
	case "darwin":
		if _, err := os.Stat(lsof); err != nil {
			return nil, errNoMaps
		}
		cmd := exec.CommandContext(ctx, lsof, "-nPw", "-a", "-p", strconv.Itoa(pid), "-d", "txt", "-Fin")
		cmd.Env = []string{"LC_ALL=en_US.UTF-8"} // without a UTF-8 locale it escapes the letters of a path outside ASCII
		b, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("lsof: %w", err)
		}
		out := parseLsof(string(b))
		if len(out) == 0 {
			return nil, errors.New("lsof listed no files")
		}
		return out, nil
	}
	return nil, errNoMaps
}

// parseLsof reads `lsof -Fin`: one field per line, for each file "f" (which starts it), "i" its inode, "n" its path.
func parseLsof(text string) []mapping {
	var out []mapping
	var m mapping
	for _, l := range strings.Split(text, "\n") {
		switch {
		case strings.HasPrefix(l, "f"):
			m = mapping{}
		case strings.HasPrefix(l, "i"):
			ino, err := strconv.ParseInt(l[1:], 10, 64)
			m.Ino, m.HasID = ino, err == nil
		case strings.HasPrefix(l, "n/"):
			m.Path = l[1:]
			out = append(out, m)
		}
	}
	return out
}

// parseProcMaps reads /proc/<pid>/maps: address, perms, offset, dev (major:minor in hex), inode, path.
func parseProcMaps(text string) []mapping {
	var out []mapping
	for _, l := range strings.Split(text, "\n") {
		f := strings.Fields(l)
		if len(f) < 6 {
			continue
		}
		rest := l // the path is the rest after the fifth field, spaces in it kept
		for i := 0; i < 5; i++ {
			rest = strings.TrimLeft(rest, " \t")
			rest = rest[strings.IndexAny(rest+" ", " \t"):]
		}
		rest = strings.TrimRight(strings.TrimLeft(rest, " \t"), "\r")
		if !strings.HasPrefix(rest, "/") {
			continue
		}
		m := mapping{Path: rest}
		if p, ok := strings.CutSuffix(m.Path, " (deleted)"); ok {
			m.Path, m.Deleted = p, true
		}
		maj, min, ok := strings.Cut(f[3], ":")
		ma, e1 := strconv.ParseUint(maj, 16, 32)
		mi, e2 := strconv.ParseUint(min, 16, 32)
		ino, e3 := strconv.ParseInt(f[4], 10, 64)
		if ok && e1 == nil && e2 == nil && e3 == nil {
			m.Dev, m.Ino, m.HasID = int64(mkdev(ma, mi)), ino, true
		}
		out = append(out, m)
	}
	return out
}

// mkdev encodes major and minor as Linux's stat st_dev does.
func mkdev(major, minor uint64) uint64 {
	return (major&0xfff)<<8 | (major&^0xfff)<<32 | minor&0xff | (minor&^0xff)<<12
}

// checkMapped stops a llama-server that mapped one of llama.cpp's libraries or a Metal library that is not
// pinned (watch), a deleted one, or a pinned path whose inode is not the pinned file's, or (Linux) runs another
// binary than the pinned one (/proc/<pid>/exe; macOS lists the binary with the mapped files).
func checkMapped(ctx context.Context, pid int, watch []Watch) error {
	files, err := mappedFiles(ctx, pid)
	if err != nil {
		return err
	}
	pinned := map[string]Watch{}
	for _, w := range watch {
		if !w.dir {
			pinned[w.Path] = w
		}
	}
	for _, f := range files {
		n := filepath.Base(f.Path)
		llama := isLlamaLib(n) || strings.HasSuffix(n, ".metallib")
		if f.Deleted && llama {
			return refused("llama-server maps %s, which was deleted; stopped it", f.Path)
		}
		real, err := filepath.EvalSymlinks(f.Path)
		if err != nil {
			real = f.Path
		}
		w, ok := pinned[real]
		if !ok && llama {
			return refused("llama-server loaded %s, which is not pinned; stopped it", f.Path)
		}
		// the inode only: btrfs and overlayfs report other device numbers in the maps than stat does
		if ok && f.HasID && w.ok && f.Ino != w.st.Ino {
			return refused("llama-server maps another file than the pinned %s %s; stopped it", w.Role, w.Path)
		}
	}
	if runtime.GOOS == "linux" {
		for _, w := range watch {
			if w.Role != "llama-server" || !w.ok {
				continue
			}
			fi, err := os.Stat(fmt.Sprintf("/proc/%d/exe", pid))
			if err != nil {
				return fmt.Errorf("reading /proc/%d/exe: %w", pid, err)
			}
			if st, _ := stampOf(fi); st.Ino != w.st.Ino {
				return refused("llama-server runs another file than the pinned binary %s; stopped it", w.Path)
			}
		}
	}
	return nil
}
