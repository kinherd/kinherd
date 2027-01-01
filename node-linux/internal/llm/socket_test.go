// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"testing"
)

// writeELF writes a minimal ELF file that links needed (looked for next to it) and holds text.
func writeELF(t *testing.T, path, text string, needed ...string) string {
	t.Helper()
	str := []byte("\x00$ORIGIN\x00")
	dyn := []elf.Dyn64{{Tag: int64(elf.DT_RUNPATH), Val: 1}}
	for _, n := range needed {
		dyn = append(dyn, elf.Dyn64{Tag: int64(elf.DT_NEEDED), Val: uint64(len(str))})
		str = append(append(str, n...), 0)
	}
	dyn = append(dyn, elf.Dyn64{Tag: int64(elf.DT_NULL)})
	const hdr, sec = 64, 64
	dynOff := uint64(hdr + len(str))
	dynLen := uint64(16 * len(dyn))
	h := elf.Header64{Type: uint16(elf.ET_DYN), Machine: uint16(elf.EM_X86_64), Version: 1, Shoff: dynOff + dynLen,
		Ehsize: hdr, Shentsize: sec, Shnum: 3, Shstrndx: 1}
	copy(h.Ident[:], []byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)})
	var b bytes.Buffer
	for _, v := range []any{h, str, dyn, []elf.Section64{{},
		{Type: uint32(elf.SHT_STRTAB), Off: hdr, Size: uint64(len(str)), Addralign: 1},
		{Type: uint32(elf.SHT_DYNAMIC), Off: dynOff, Size: dynLen, Link: 1, Addralign: 1, Entsize: 16}}, []byte(text)} {
		if err := binary.Write(&b, binary.LittleEndian, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, b.Bytes(), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// A llama.cpp built with shared libraries has the help text in a library the llama-server launcher links. A
// library left over in the directory says nothing about this llama-server, and neither does one that is not
// llama.cpp's or not pinned.
func TestTakesSocket(t *testing.T) {
	for _, x := range []struct {
		name                  string
		bin, common, leftover string // the text each file holds
		links                 string // what the launcher links
		unpinned              bool
		want                  bool
	}{
		{name: "static build", bin: fakeHelp, want: true},
		{name: "static build without sockets", bin: "--host HOST"},
		{name: "shared build", common: fakeHelp, links: "libllama-server-impl.so", want: true},
		{name: "shared build without sockets", common: "--host HOST", links: "libllama-server-impl.so"},
		{name: "leftover library", bin: "--host HOST", leftover: fakeHelp},
		{name: "leftover next to a shared build", common: "--host HOST", leftover: fakeHelp, links: "libllama-server-impl.so"},
		{name: "not pinned", common: fakeHelp, links: "libllama-server-impl.so", unpinned: true},
		{name: "not libllama", common: "--host HOST", links: "libggml-help.so"},
	} {
		t.Run(x.name, func(t *testing.T) {
			d, err := filepath.EvalSymlinks(tempDir(t))
			if err != nil {
				t.Fatal(err)
			}
			var needed []string
			if x.links != "" {
				needed = []string{x.links}
			}
			bin := writeELF(t, filepath.Join(d, "llama-server"), x.bin, needed...)
			writeELF(t, filepath.Join(d, "libllama-server-impl.so"), "", "libllama-common.so")
			writeELF(t, filepath.Join(d, "libllama-common.so"), x.common)
			writeELF(t, filepath.Join(d, "libllama-old.so"), x.leftover)
			writeELF(t, filepath.Join(d, "libggml-help.so"), fakeHelp)
			libs, _, err := runtimeFiles(bin)
			if err != nil || len(libs) != 4 {
				t.Fatalf("pinned %v %v", libs, err)
			}
			var ws []Watch
			for _, l := range libs {
				if !x.unpinned {
					ws = append(ws, Watch{Role: "library " + filepath.Base(l), Path: l})
				}
			}
			if got := takesSocket(bin, ws); got != x.want {
				t.Errorf("%v, want %v", got, x.want)
			}
		})
	}
}

// Only a socket of this user passes: no symlink to one, no other file, nothing missing.
func TestOwnSocket(t *testing.T) {
	d, err := os.MkdirTemp("", "gs") // short: socket paths are limited to about 100 bytes
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(d)
	sock := filepath.Join(d, "s")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := OwnSocket(sock); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(d, "l")
	if err := os.Symlink(sock, link); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(d, "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{link, file, filepath.Join(d, "missing")} {
		if OwnSocket(p) == nil {
			t.Errorf("%s accepted", p)
		}
	}
}
