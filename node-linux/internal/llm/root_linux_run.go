// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"debug/elf"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// ---- the allow-list root (Linux) ----

// rootFixed are the system directories every Linux sandbox shows read-only: the installed software and the
// loader's paths (a merged /bin, /lib… is shown as its symlink).
var rootFixed = []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/lib32", "/libx32"}

// rootEtc are the few files of /etc llama-server and the GPU runtimes read: the loader's cache and
// configuration, the time zone, alternatives (library symlinks), and the GPU drivers' registries.
var rootEtc = []string{"/etc/ld.so.cache", "/etc/ld.so.conf", "/etc/ld.so.conf.d", "/etc/localtime", "/etc/alternatives",
	"/etc/OpenCL", "/etc/vulkan", "/etc/glvnd", "/etc/egl", "/etc/nvidia"}

// loaderFiles are the files the loader opens for files (the pinned binary and libraries): each linked library as
// the loader finds it and its real file, and the ELF interpreter (as named and real).
func loaderFiles(files []string) []string {
	var out []string
	seen := map[string]bool{}
	var walk func(file, exe string, exeRpaths []string, depth int)
	walk = func(file, exe string, exeRpaths []string, depth int) {
		if depth > 8 || seen[file] {
			return
		}
		seen[file] = true
		if f, err := elf.Open(file); err == nil {
			for _, p := range f.Progs {
				if p.Type == elf.PT_INTERP && p.Filesz > 1 && p.Filesz < 4096 {
					b := make([]byte, p.Filesz)
					if _, err := p.ReadAt(b, 0); err == nil {
						i := strings.TrimRight(string(b), "\x00")
						out = append(out, i)
						if r, err := filepath.EvalSymlinks(i); err == nil {
							out = append(out, r)
						}
					}
				}
			}
			f.Close()
		}
		needed, rpaths, kind := dynDeps(file)
		if kind != "elf" {
			return
		}
		if depth == 0 {
			exeRpaths = rpaths
		}
		for _, n := range needed {
			found := resolveDep(n, file, exe, append(slices.Clone(rpaths), exeRpaths...), kind)
			if found == "" {
				continue
			}
			out = append(out, found)
			real, err := filepath.EvalSymlinks(found)
			if err != nil {
				continue
			}
			out = append(out, real)
			walk(real, exe, exeRpaths, depth+1)
		}
	}
	for _, f := range files {
		walk(f, f, nil, 0)
	}
	return out
}

// systemRoots are where whole directories of the loader's files may be shown: the distribution's library trees.
var systemRoots = []string{"/usr", "/lib", "/lib64", "/lib32", "/libx32"}

// rootPaths is the allow-list a Linux sandbox shows read-only besides p's own paths: binds are directories and
// files, links the fixed root's symlinks (a merged /lib) with their targets. The loader's files outside /usr and
// /lib* come one by one (their directory whole only when it holds nothing but llama.cpp's files and is not in or
// above protected: home and node directories). extra are llm[].sandboxReadPaths (checked by checkReadPaths).
// Paths inside another one are left out; nothing that does not exist is listed.
func rootPaths(p sandboxPlan, extra, protected []string) (binds []string, links [][2]string) {
	var cand []string
	for _, r := range rootFixed {
		fi, err := os.Lstat(r)
		switch {
		case err != nil:
		case fi.Mode()&os.ModeSymlink != 0:
			if t, err := os.Readlink(r); err == nil {
				links = append(links, [2]string{r, t})
			}
		case fi.IsDir():
			cand = append(cand, r)
		}
	}
	for _, e := range rootEtc {
		if exists(e) {
			cand = append(cand, e)
		}
	}
	elfFiles := []string{p.Bin}
	for _, f := range p.ReadFiles {
		if b := filepath.Base(f); strings.Contains(b, ".so") || f == p.Helper {
			elfFiles = append(elfFiles, f)
		}
	}
	cand = append(cand, loaderBinds(loaderFiles(elfFiles), protected)...)
	cand = append(cand, extra...)
	// a path through a fixed symlink (/lib/x86_64-linux-gnu) is already there as its target (/usr/lib/…)
	cand = slices.DeleteFunc(cand, func(c string) bool {
		for _, l := range links {
			if within(c, l[0]) {
				return true
			}
		}
		return !exists(c)
	})
	return outermost(cand), links
}

// outermost are paths without those inside another one; /usr/local is not inside /usr (an empty tmpfs covers it
// in the root, so what is bound there stays listed).
func outermost(paths []string) []string {
	cand := slices.Clone(paths)
	slices.Sort(cand)
	cand = slices.Compact(cand)
	var out []string
	for _, c := range cand {
		if !slices.ContainsFunc(out, func(b string) bool { return within(c, b) && !(b == "/usr" && within(c, "/usr/local")) }) {
			out = append(out, c)
		}
	}
	return out
}

// readPathsDenied are the places sandboxReadPaths may not be in or above (tests replace it).
var readPathsDenied = []string{"/dev", "/run", "/tmp", "/proc", "/sys", "/var/run", "/var/tmp", "/home", "/root"}

// checkReadPaths checks llm[].sandboxReadPaths before a start: each must exist, be its own real path (no
// symlink on the way), not be or hold /dev, /run, /tmp, /proc or /sys, not be in or above a protected directory
// (home and node directories), and pass the pin permission check (owned by you or root, not writable by others,
// nor by a group other than the owner's private group).
func checkReadPaths(paths, protected []string) error {
	for _, p := range paths {
		real, err := filepath.EvalSymlinks(p)
		switch {
		case err != nil:
			return refused("sandboxReadPaths %s: %v", p, err)
		case real != p:
			return refused("sandboxReadPaths %s: resolves to %s; give the real path", p, real)
		}
		for _, bad := range readPathsDenied {
			if within(p, bad) || within(bad, p) {
				return refused("sandboxReadPaths %s: %s cannot be shown to llama-server", p, bad)
			}
		}
		for _, h := range protected {
			if h != "" && (within(p, h) || within(h, p)) {
				return refused("sandboxReadPaths %s: in or above %s (your home or the node's files)", p, h)
			}
		}
		if _, err := checkPerms("sandboxReadPaths", "", p, "a path shown to llama-server may be writable by you or root only"); err != nil {
			return err
		}
		if sandboxGOOS == "linux" {
			m, err := mountPointsBelow(p)
			if err != nil { // fail closed: what is mounted inside is unknown
				return refused("sandboxReadPaths %s: the mount table cannot be read: %v", p, err)
			}
			if len(m) > 0 { // another file system mounted inside: not what the path seemed to hold
				return refused("sandboxReadPaths %s: has a mount point inside (%s); give the paths below it", p, strings.Join(m, " "))
			}
		}
		for d := p; ; d = filepath.Dir(d) { // a bind mount of a protected directory elsewhere is the same directory
			if fi, err := os.Stat(d); err == nil {
				for _, h := range protected {
					if hi, err := os.Stat(h); err == nil && os.SameFile(fi, hi) {
						return refused("sandboxReadPaths %s: %s is %s (your home or the node's files)", p, d, h)
					}
				}
			}
			if d == "/" {
				break
			}
		}
	}
	return nil
}

// protectedDirs are the directories no part of llama-server's root may be in or above: the home directory (as
// named and real) and the node's own directories.
func protectedDirs(nodeDirs []string) []string {
	var out []string
	add := func(d string) {
		if d == "" || d == "/" {
			return
		}
		out = append(out, filepath.Clean(d))
		if r, err := filepath.EvalSymlinks(d); err == nil && r != d {
			out = append(out, r)
		}
	}
	if h, err := os.UserHomeDir(); err == nil {
		add(h)
	}
	for _, d := range nodeDirs {
		add(d)
	}
	return out
}

// loaderBinds are what files need bound: nothing inside /usr or /lib* (the fixed root has it), elsewhere each
// file, or its directory when it holds nothing but llama.cpp's files and is not in or above protected.
func loaderBinds(files, protected []string) []string {
	near := func(d string) bool {
		return slices.ContainsFunc(protected, func(h string) bool { return h != "" && (within(d, h) || within(h, d)) })
	}
	var out []string
	for _, f := range files {
		if slices.ContainsFunc(systemRoots, func(r string) bool { return within(f, r) }) && !within(f, "/usr/local") {
			continue // the fixed root has it (/usr/local is hidden: its files come one by one)
		}
		if d := filepath.Dir(f); dedicatedDir(d) && !near(d) {
			out = append(out, d)
		} else {
			out = append(out, f)
		}
	}
	return out
}

// wholeLoaderDirs are the root's directories bound whole as llama.cpp-only (loaderBinds), not fixed, /etc or
// sandboxReadPaths entries: they are rechecked like the scanned directories.
func wholeLoaderDirs(p sandboxPlan, extra []string) []string {
	var out []string
	for _, r := range p.Root {
		if slices.Contains(rootFixed, r) || slices.Contains(rootEtc, r) || slices.Contains(extra, r) {
			continue
		}
		if fi, err := os.Stat(r); err == nil && fi.IsDir() {
			out = append(out, r)
		}
	}
	return out
}

// boundPaths are all the paths a plan binds into llama-server's root.
func boundPaths(p sandboxPlan) []string {
	// not p.Dir or p.Bin: the directory is only a mount point's parent, the binary is in ReadFiles
	out := append(append(append(append(slices.Clone(p.Root), p.ReadFiles...), p.ReadDirs...), p.Write...), p.Devices...)
	for _, l := range p.madeLinks() {
		out = append(out, l[0])
	}
	return out
}

// usrLocalExtra are the entries below root/usr/local that are neither a bound path (in root) nor a directory on
// the way to one: the empty /usr/local holds only what is bound there (loader files, a llama-server installed in
// /usr/local/bin, its plugins, the node's start helper). An error is a walk that could not read part of it.
func usrLocalExtra(root string, bound []string) ([]string, error) {
	ok := map[string]bool{"/usr/local": true}
	for _, b := range bound {
		if !within(b, "/usr/local") {
			continue
		}
		for d := b; d != "/usr" && d != "/" && d != "."; d = filepath.Dir(d) {
			ok[d] = true
		}
	}
	var extra []string
	var werr error
	base := root + "/usr/local"
	_ = filepath.WalkDir(base, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			if !(path == base && errors.Is(err, os.ErrNotExist)) {
				werr = err
			}
			return nil
		}
		rel := "/usr/local" + strings.TrimPrefix(path, base)
		if !ok[rel] {
			extra = append(extra, rel)
			if e.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if slices.Contains(bound, rel) && e.IsDir() {
			return filepath.SkipDir // a bound directory: its own contents
		}
		if len(extra) >= 8 {
			return filepath.SkipAll
		}
		return nil
	})
	return extra, werr
}

// mountPointsBelow are the mount points of the node's mount namespace inside dir (dir itself excluded); an error
// when the mount table cannot be read (the caller refuses then).
func mountPointsBelow(dir string) ([]string, error) {
	b, err := os.ReadFile(mountInfo)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) > 4 {
			if m := unescapeMount(f[4]); m != dir && within(m, dir) {
				out = append(out, m)
			}
		}
	}
	return out, nil
}

// mountInfo is the node's mount table; tests replace it.
var mountInfo = "/proc/self/mountinfo"

// unescapeMount decodes mountinfo's octal escapes (\040 for a space, \011, \012, \134).
func unescapeMount(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// checkNodeDirsOutside refuses a plan whose root would show one of the node's directories: one inside /usr (as
// named or real) or inside a root path.
func checkNodeDirsOutside(nodeDirs, root []string) error {
	for _, d := range nodeDirs {
		if d == "" {
			continue
		}
		names := []string{filepath.Clean(d)}
		if r, err := filepath.EvalSymlinks(d); err == nil {
			names = append(names, r)
		}
		for _, n := range names {
			if within(n, "/usr") && !within(n, "/usr/local") {
				return refused("the node's directory %s is inside /usr, which llama-server's sandbox shows; move it (AIGW_NODE_HOME)", d)
			}
			for _, r := range root {
				if within(n, r) && !(r == "/usr" && within(n, "/usr/local")) {
					return refused("the node's directory %s is inside %s, which llama-server's sandbox shows; move it or change sandboxReadPaths", d, r)
				}
			}
		}
	}
	return nil
}
