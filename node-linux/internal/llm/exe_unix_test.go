// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package llm

import (
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// privateExe re-executes the test binary from a private copy (0700, in a new 0700 directory) when the binary or
// its directory is writable by group or others: go test builds it with 0777 less the umask, so under umask 0002
// both are group-writable, and the tests start the binary as llama-server, code the node refuses then.
func privateExe() {
	if os.Getenv("AIGW_TEST_PRIVATE_EXE") != "" {
		return
	}
	exe, err := os.Executable()
	if err != nil || (!looseMode(exe) && !looseMode(filepath.Dir(exe))) {
		return
	}
	dir, err := os.MkdirTemp("", "llm-test-exe-")
	if err != nil {
		panic(err)
	}
	cp := filepath.Join(dir, filepath.Base(exe))
	if err := copyExe(exe, cp); err != nil {
		os.RemoveAll(dir)
		panic(err)
	}
	os.Setenv("AIGW_TEST_PRIVATE_EXE", dir)
	err = syscall.Exec(cp, append([]string{cp}, os.Args[1:]...), os.Environ())
	os.RemoveAll(dir)
	panic(err)
}

func looseMode(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().Perm()&0o022 != 0
}

func copyExe(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
