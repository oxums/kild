package artifact

import (
	"bytes"
	"debug/elf"
	"fmt"
	"io"
	"os"
	"strings"
)

// Binary is what an executable's ELF header says.
type Binary struct {
	Arch        string // GOARCH-style: amd64, arm64, riscv64…
	Static      bool   // no program interpreter
	Interpreter string // e.g. /lib64/ld-linux-x86-64.so.2
	Libc        string // "glibc", "musl" or "" (static)
}

var machines = map[elf.Machine]string{
	elf.EM_X86_64: "amd64", elf.EM_AARCH64: "arm64", elf.EM_RISCV: "riscv64", elf.EM_386: "386",
	elf.EM_ARM: "arm", elf.EM_PPC64: "ppc64le", elf.EM_S390: "s390x", elf.EM_LOONGARCH: "loong64",
}

// forRiscv64 has the Debian 13 version of each default base: riscv64 is official in Debian from 13 on
// (https://www.debian.org/News/2025/20250809), so nothing built on 12 exists for it.
var forRiscv64 = map[string]string{
	"gcr.io/distroless/static-debian12": "gcr.io/distroless/static-debian13",
	"debian:bookworm-slim":              "debian:trixie-slim",
}

// BaseOn is the base image to use on arch: base itself, except for a default that has no build there.
func BaseOn(base, arch string) string {
	if arch == "riscv64" && forRiscv64[base] != "" {
		return forRiscv64[base]
	}
	return base
}

// InspectELF reads an executable's architecture and linkage.
func InspectELF(name string) (*Binary, error) {
	f, err := elf.Open(name)
	if err != nil {
		return nil, fmt.Errorf("%s is not a Linux ELF executable (%s): build it for Linux (GOOS=linux, a *-linux-* Rust target…) or set baseImage to run it with your own image", name, sniff(name))
	}
	defer func() { _ = f.Close() }()
	if f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN {
		return nil, fmt.Errorf("%s is an ELF %s, not an executable", name, f.Type)
	}
	b := &Binary{Arch: machines[f.Machine], Static: true}
	if b.Arch == "" {
		b.Arch = strings.ToLower(strings.TrimPrefix(f.Machine.String(), "EM_"))
	}
	if b.Arch == "riscv64" && f.Class != elf.ELFCLASS64 {
		b.Arch = "riscv32"
	}
	for _, p := range f.Progs {
		if p.Type != elf.PT_INTERP {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(p.Open(), 4096))
		if err != nil {
			return nil, fmt.Errorf("read the program interpreter of %s: %w", name, err)
		}
		b.Static, b.Interpreter = false, string(bytes.TrimRight(data, "\x00"))
		b.Libc = "glibc"
		if strings.Contains(b.Interpreter, "musl") {
			b.Libc = "musl"
		}
	}
	return b, nil
}

// sniff names what a non-ELF file probably is, for the error message.
func sniff(name string) string {
	f, err := os.Open(name)
	if err != nil {
		return err.Error()
	}
	defer func() { _ = f.Close() }()
	head := make([]byte, 4)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	switch {
	case bytes.HasPrefix(head, []byte("#!")):
		return "it is a script"
	case bytes.HasPrefix(head, []byte("MZ")):
		return "it is a Windows executable"
	case bytes.HasPrefix(head, []byte{0xcf, 0xfa, 0xed, 0xfe}), bytes.HasPrefix(head, []byte{0xca, 0xfe, 0xba, 0xbe}):
		return "it is a macOS executable"
	}
	return "unknown file type"
}

// IsELF reports whether a file starts with the ELF magic.
func IsELF(name string) bool {
	f, err := os.Open(name)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	head := make([]byte, 4)
	_, err = io.ReadFull(f, head)
	return err == nil && bytes.Equal(head, []byte(elf.ELFMAG))
}
