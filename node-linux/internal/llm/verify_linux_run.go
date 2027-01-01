// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ---- the check of the running process (Linux) ----

// nsNames are the namespaces compared with the node's own.
var nsNames = []string{"user", "mnt", "pid", "net", "ipc", "uts"}

// checksRunning reports whether the sandbox of a started llama-server is checked on the running process (Linux);
// verifyRunning is that check. Tests replace both.
var (
	checksRunning = func(sb *sandboxed) bool { return sandboxGOOS == "linux" && sb.status.Kind != KindNone }
	startSandbox  = (*Server).sandbox
	verifyRunning = verifyLinux
)

// verifyLinux checks the running llama-server pid against what its sandbox should give it, from outside: its
// namespaces differ from the node's, its flags (no new privileges, a system call filter, no capabilities), its
// root file system is read-only, its /dev holds only the API devices and the GPU nodes, its /dev/shm and
// /dev/mqueue are not the host's, and the files in hidden (the node's files, entries of the home and hidden
// directories, /run's sockets) are not visible in its mount namespace. It returns the protections confirmed and
// those found missing; failed are the missing ones that "require" refuses: every gap the check finds, except a
// shared network namespace for a TCP llama-server (which "require" refuses before the start).
func verifyLinux(pid int, sb SandboxStatus, p sandboxPlan, hidden []string) (active, missing, failed []string) {
	proc := fmt.Sprintf("/proc/%d", pid)
	gap := func(m string, fatal bool) {
		missing = append(missing, m)
		if fatal {
			failed = append(failed, m)
		}
	}
	for _, n := range nsNames {
		mine, err1 := os.Readlink("/proc/self/ns/" + n)
		its, err2 := os.Readlink(proc + "/ns/" + n)
		switch {
		case err1 != nil || err2 != nil:
			gap(fmt.Sprintf("own %s namespace: cannot be checked (%v)", n, errors.Join(err1, err2)), true)
		case mine != its:
			label := "own " + n + " namespace (checked)"
			if n == "net" {
				label = "no network: own network namespace (checked)"
			}
			active = append(active, label)
		default:
			gap("own "+n+" namespace: not separate from the node's", n != "net" || sb.Socket)
		}
	}
	b, err := os.ReadFile(proc + "/status")
	f := map[string]string{}
	for _, l := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(l, ":"); ok {
			f[k] = strings.TrimSpace(v)
		}
	}
	if err != nil {
		gap("flags: "+proc+"/status cannot be read: "+err.Error(), true)
	}
	for _, x := range []struct{ key, want, label string }{{"NoNewPrivs", "1", "no new privileges"},
		{"Seccomp", "2", "system call filter"}, {"CapEff", "0000000000000000", "no capabilities"}} {
		switch {
		case err != nil:
		case f[x.key] == x.want:
			active = append(active, x.label+" (checked)")
		default:
			gap(fmt.Sprintf("%s: %s is %q", x.label, x.key, f[x.key]), true)
		}
	}
	if rootReadOnly(proc + "/mountinfo") {
		active = append(active, "file system read-only (checked)")
	} else {
		gap("file system read-only: its root is mounted writable", true)
	}
	// /dev: nothing of the host's but the API devices and the GPU nodes; private shm and mqueue
	devOK := true
	if ents, err := os.ReadDir("/dev"); err == nil {
		for _, e := range ents {
			d := "/dev/" + e.Name()
			if apiDevices[e.Name()] || slices.ContainsFunc(p.Devices, func(g string) bool { return within(d, g) || within(g, d) }) {
				continue
			}
			if _, err := os.Lstat(proc + "/root" + d); err == nil {
				gap(d+" is visible to llama-server", true)
				devOK = false
			}
		}
	}
	if pts, _ := filepath.Glob("/dev/pts/[0-9]*"); len(pts) > 0 {
		for _, t := range pts {
			if _, err := os.Lstat(proc + "/root" + t); err == nil {
				gap(t+" (a terminal) is visible to llama-server", true)
				devOK = false
			}
		}
	}
	if devOK {
		active = append(active, "devices: only the API devices and the GPU nodes (checked)")
	}
	for _, d := range []string{"/dev/shm", "/dev/mqueue"} {
		host, err := os.Stat(d)
		if err != nil {
			continue
		}
		if its, err := os.Stat(proc + "/root" + d); err == nil && os.SameFile(host, its) {
			gap(d+" is the host's", true)
		} else if err == nil {
			active = append(active, "private "+d+" (checked)")
		}
	}
	socks, abstract, relative := socketsReachable(proc+"/root", p.Socket)
	files, unfinished := socketFiles(proc+"/root", p.Socket, walkedDirs(p))
	all := append(slices.Clone(socks), files...)
	slices.Sort(all)
	for _, k := range slices.Compact(all) {
		gap(k+" (a socket) is reachable by llama-server", true)
	}
	for _, d := range unfinished { // what the walk did not see may hold a socket
		gap("the walk for socket files in "+d+" did not finish (8 levels, 20000 entries)", true)
	}
	if relative > 0 { // any local user can bind one: not a reason to stop a model, but said
		gap(fmt.Sprintf("%d sockets of the host were bound by a relative name and cannot be checked", relative), false)
	}
	complete := len(unfinished) == 0
	if len(socks)+len(files) == 0 && complete && relative == 0 {
		active = append(active, "no socket of the host's "+netUnix+" in its root, and no socket file in "+strings.Join(walkedDirs(p), " ")+" (checked)")
	}
	missingBound := 0
	for _, r := range p.Root { // what the allow-list binds is there (a tmpfs did not cover it)
		if _, err := os.Lstat(proc + "/root" + r); err != nil {
			gap(r+" (bound for llama-server) is not in its root", true)
			missingBound++
		}
	}
	if extra, err := usrLocalExtra(proc+"/root", boundPaths(p)); err != nil {
		gap("/usr/local in its root cannot be walked: "+err.Error(), true)
	} else if len(extra) > 0 {
		gap("/usr/local holds more than the paths bound there: "+strings.Join(extra, " "), true)
	} else if missingBound == 0 {
		active = append(active, "the bound loader files are there, /usr/local holds nothing else (checked)")
	}
	if ents, err := os.ReadDir(proc + "/root"); err != nil {
		gap("its root cannot be listed: "+err.Error(), true)
	} else {
		want := rootEntries(p)
		var extra []string
		for _, e := range ents {
			if !want[e.Name()] {
				extra = append(extra, "/"+e.Name())
			}
		}
		if len(extra) > 0 {
			gap("its root has entries outside the allow-list: "+strings.Join(extra, " "), true)
		} else {
			active = append(active, "root: only the allow-list's top-level entries (checked)")
		}
	}
	if !sb.Socket && abstract > 0 { // a shared network namespace reaches the host's abstract sockets
		gap(fmt.Sprintf("%d abstract unix sockets of the host are reachable (TCP mode shares the network namespace)", abstract), false)
	}
	visible := 0
	for _, h := range hidden {
		if _, err := os.Lstat(proc + "/root" + h); err == nil {
			gap(h+" is visible to llama-server", true)
			visible++
		}
	}
	if visible == 0 && len(hidden) > 0 {
		active = append(active, "home directory, /run and the node's files hidden (checked)")
	}
	return active, missing, failed
}

// netUnix is the node's list of unix sockets (its network namespace's, the host's for a node on the host).
var netUnix = "/proc/self/net/unix"

// socketsReachable are the path sockets in netUnix that exist as sockets in the file system seen at root
// (/proc/<pid>/root), by their names as bound and as they resolve now, other than own; the number of abstract (@)
// sockets in it; and the number bound by a relative name (which cannot be checked).
func socketsReachable(root, own string) (found []string, abstract, relative int) {
	b, err := os.ReadFile(netUnix)
	if err != nil {
		return []string{netUnix + " cannot be read: " + err.Error()}, 0, 0
	}
	seen := map[string]bool{}
	for i, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if i == 0 || len(f) < 8 {
			continue
		}
		path := strings.Join(f[7:], " ")
		switch {
		case strings.HasPrefix(path, "@"):
			abstract++
		case !strings.HasPrefix(path, "/"):
			relative++
		case path == own || seen[path]:
		default:
			seen[path] = true
			names := []string{path}
			if r, err := filepath.EvalSymlinks(path); err == nil && r != path && r != own {
				names = append(names, r) // bound through a symlink: where it is now
			}
			for _, n := range names {
				if fi, err := os.Lstat(root + n); err == nil && fi.Mode()&os.ModeSocket != 0 {
					found = append(found, n)
				}
			}
		}
	}
	slices.Sort(found)
	return slices.Compact(found), abstract, relative
}

// socketFiles walks dirs (in the file system seen at root) for socket files other than own, at most 8 levels and
// 20000 entries; unfinished are the dirs whose walk could not finish.
func socketFiles(root, own string, dirs []string) (found, unfinished []string) {
	n := 0
	for _, d := range dirs {
		base := root + d
		done := true
		err := filepath.WalkDir(base, func(path string, e os.DirEntry, err error) error {
			if err != nil {
				if path == base && errors.Is(err, os.ErrNotExist) {
					return nil // not in its root
				}
				done = false
				return nil
			}
			if n++; n > 20000 {
				done = false
				return filepath.SkipAll
			}
			rel := strings.TrimPrefix(path, root)
			if e.IsDir() && strings.Count(strings.TrimPrefix(rel, d), "/") > 8 {
				done = false
				return filepath.SkipDir
			}
			if e.Type()&os.ModeSocket != 0 && rel != own {
				found = append(found, rel)
			}
			return nil
		})
		if err != nil || !done {
			unfinished = append(unfinished, d)
		}
	}
	return found, unfinished
}

// walkedDirs are the parts of llama-server's root that no distribution package fills: the root's directories
// outside /usr and /lib* (dedicated llama.cpp directories, sandboxReadPaths) and the scanned llama.cpp
// directories. /usr/local is not in the root (an empty tmpfs; the loader's files there come one by one).
func walkedDirs(p sandboxPlan) []string {
	var out []string
	for _, r := range append(slices.Clone(p.Root), p.ReadDirs...) {
		if fi, err := os.Stat(r); err == nil && fi.IsDir() && !slices.ContainsFunc(systemRoots, func(s string) bool { return within(r, s) && !within(r, "/usr/local") }) {
			out = append(out, r)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// rootEntries are the top-level names llama-server's root may have: those of its allow-list and own paths, the
// API file systems, /tmp, and what systemd creates (run, var).
func rootEntries(p sandboxPlan) map[string]bool {
	ok := map[string]bool{"proc": true, "sys": true, "dev": true, "tmp": true, "run": true, "var": true}
	paths := append(append(append(append(append(slices.Clone(p.Root), p.ReadDirs...), p.ReadFiles...), p.Write...), p.Devices...), p.Dir)
	for _, l := range p.RootLinks {
		paths = append(paths, l[0])
	}
	for _, x := range paths {
		if t := strings.SplitN(strings.TrimPrefix(x, "/"), "/", 2)[0]; t != "" {
			ok[t] = true
		}
	}
	return ok
}

// apiDevices are the /dev entries every sandbox may have (systemd's PrivateDevices=, bwrap's --dev).
var apiDevices = map[string]bool{"null": true, "zero": true, "full": true, "random": true, "urandom": true, "tty": true,
	"ptmx": true, "pts": true, "shm": true, "mqueue": true, "fd": true, "stdin": true, "stdout": true, "stderr": true,
	"core": true, "hugepages": true, "log": true, "char": true}

// rootReadOnly reports whether the "/" mount in mountinfo, and /tmp, /run and /var/tmp when they are mounts of
// their own, are read-only.
func rootReadOnly(mountinfo string) bool {
	b, err := os.ReadFile(mountinfo)
	if err != nil {
		return false
	}
	ro := map[string]bool{}
	for _, l := range strings.Split(string(b), "\n") { // the last mount at a point is the one on top
		f := strings.Fields(l)
		if len(f) > 5 && slices.Contains([]string{"/", "/tmp", "/run", "/var/tmp"}, f[4]) {
			ro[f[4]] = slices.Contains(strings.Split(f[5], ","), "ro")
		}
	}
	if len(ro) == 0 || !ro["/"] {
		return false
	}
	for _, v := range ro {
		if !v {
			return false
		}
	}
	return true
}

// hiddenProbes are paths a sandboxed llama-server must not see: the node's files (pins, the API key, the env
// file) and a few files of each of its directories (nodeDirs: config.json, the identity, …), entries of the home
// directory and of every hidden directory that are not on the way to a path it may see, /run/user/<uid>, and
// /run's system sockets (D-Bus, systemd, docker).
func hiddenProbes(nodeFiles, nodeDirs []string, p sandboxPlan) []string {
	seen := append(append(append(append(slices.Clone(p.ReadFiles), p.ReadDirs...), p.Write...), p.Dir), p.Devices...)
	for _, r := range p.Root { // only the root's non-system entries (sandboxReadPaths, llama.cpp dirs) count as seen
		if !slices.ContainsFunc(systemRoots, func(sr string) bool { return within(r, sr) && !within(r, "/usr/local") }) && !slices.Contains(rootEtc, r) {
			seen = append(seen, r)
		}
	}
	seen = slices.DeleteFunc(seen, func(s string) bool { return s == "" })
	onPath := func(h string) bool {
		return slices.ContainsFunc(seen, func(s string) bool { return within(s, h) || within(h, s) })
	}
	var out []string
	add := func(f string) {
		if f != "" && exists(f) && !onPath(f) && !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	for _, f := range nodeFiles { // always probed: the node's own files must never be in the root
		if f != "" && exists(f) && !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	entries := func(dir string, n int) {
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			if n == 0 {
				return
			}
			if h := filepath.Join(dir, e.Name()); !onPath(h) {
				add(h)
				n--
			}
		}
	}
	for _, d := range nodeDirs {
		entries(d, 4)
	}
	if home, err := os.UserHomeDir(); err == nil {
		if real, err := filepath.EvalSymlinks(home); err == nil {
			entries(real, 3)
		}
	}
	for _, h := range hiddenDirs(nodeDirs...) { // places with users' files and daemon sockets: none of it is in the root
		entries(h, 2)
	}
	add(fmt.Sprintf("/run/user/%d", os.Getuid()))
	for _, f := range []string{"/run/dbus", "/run/systemd", "/run/docker.sock", "/var/run/docker.sock", "/var/snap/lxd"} {
		add(f)
	}
	return out
}
