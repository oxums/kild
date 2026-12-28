// Package emulation lets a machine run programs of other processors: QEMU's
// user mode emulation, which the kernel starts by itself through binfmt_misc
// (D391). It reads what is registered, registers and removes Kild's own
// handlers, and proves that one works by running a tiny program.
//
// A handler needs the flag F (kernel 4.8): the kernel then opens the emulator
// when it is registered, so a container finds it although its own files do not
// have it (kernel admin-guide/binfmt-misc). Kild's handlers have names of
// their own (kild-qemu-…), so what is Kild's is read from the kernel and never
// guessed, and nothing here touches another one.
package emulation

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// Dir is where the kernel lists handlers.
const Dir = "/proc/sys/fs/binfmt_misc"

const prefix = "kild-qemu-"

// Helper is the pinned QEMU in core/helpers/manifest.json.
const Helper = "qemu"

// Archs are the processors there is an emulator for (GOARCH names).
var Archs = []string{"amd64", "arm64", "riscv64"}

// Others are the processors this machine could emulate: all but its own.
func Others() []string {
	return slices.DeleteFunc(slices.Clone(Archs), func(a string) bool { return a == runtime.GOARCH })
}

// qemu is what QEMU calls a processor, and how a program of one starts: its
// ELF header, and which bits of it count. From QEMU's qemu-binfmt-conf.sh, as
// tonistiigi/binfmt has them.
var qemu = map[string]struct {
	name, magic, mask string
	machine           uint16
	exit42            []byte // exit(42) in this processor's own words
}{
	"amd64": {"x86_64", `\x7fELF\x02\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\x3e\x00`,
		`\xff\xff\xff\xff\xff\xfe\xfe\x00\xff\xff\xff\xff\xff\xff\xff\xff\xfe\xff\xff\xff`, 62,
		[]byte{0xbf, 42, 0, 0, 0, 0xb8, 60, 0, 0, 0, 0x0f, 0x05}}, // mov edi, 42; mov eax, 60; syscall
	"arm64": {"aarch64", `\x7fELF\x02\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\xb7\x00`,
		`\xff\xff\xff\xff\xff\xff\xff\x00\xff\xff\xff\xff\xff\xff\xff\xff\xfe\xff\xff\xff`, 183,
		words(0xd2800540, 0xd2800ba8, 0xd4000001)}, // mov x0, 42; mov x8, 93; svc 0
	"riscv64": {"riscv64", `\x7fELF\x02\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\xf3\x00`,
		`\xff\xff\xff\xff\xff\xff\xff\x00\xff\xff\xff\xff\xff\xff\xff\xff\xfe\xff\xff\xff`, 243,
		words(0x02a00513, 0x05d00893, 0x00000073)}, // li a0, 42; li a7, 93; ecall
}

func words(w ...uint32) (out []byte) {
	for _, x := range w {
		out = binary.LittleEndian.AppendUint32(out, x)
	}
	return out
}

// Binary is the emulator's file name for arch in the pinned archive.
func Binary(arch string) string { return "qemu-" + qemu[arch].name }

// Name is what Kild's own handler for arch is called.
func Name(arch string) string { return prefix + qemu[arch].name }

// program is the smallest program for arch: it ends with exit code 42.
func program(arch string) []byte {
	const base, head = 0x400000, 64 + 56
	q := qemu[arch]
	size := uint64(head + len(q.exit42))
	var b bytes.Buffer
	b.WriteString("\x7fELF\x02\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00")
	flags := uint32(0)
	if arch == "riscv64" {
		flags = 4 // the double float ABI, which every distribution uses
	}
	for _, v := range []any{
		uint16(2), q.machine, uint32(1), uint64(base + head), uint64(64), uint64(0), flags, uint16(64), uint16(56), uint16(1), uint16(64), uint16(0), uint16(0), // the ELF header
		uint32(1), uint32(5), uint64(0), uint64(base), uint64(base), size, size, uint64(0x10000), // one part to load, readable and executable
	} {
		_ = binary.Write(&b, binary.LittleEndian, v)
	}
	b.Write(q.exit42)
	return b.Bytes()
}

// Handler is one entry of binfmt_misc that starts an emulator.
type Handler struct {
	Name        string
	Interpreter string
	Enabled     bool
	Fix         bool // flag F: containers find the emulator
}

// Usable reports whether containers can use it.
func (h Handler) Usable() bool { return h.Enabled && h.Fix }

// Ours reports whether Kild registered it.
func (h Handler) Ours() bool { return strings.HasPrefix(h.Name, prefix) }

// Look reads the handlers registered under dir, by processor. They are found by
// what they match and not by name, as each distribution, Docker, Rosetta and
// box64 name theirs differently. A usable one goes first, then Kild's own.
// Nothing there (another system, binfmt_misc not mounted): none.
func Look(dir string) map[string]Handler {
	out := map[string]Handler{}
	list, _ := os.ReadDir(dir)
	for _, f := range list {
		if f.Name() == "register" || f.Name() == "status" {
			continue
		}
		text, err := os.ReadFile(filepath.Join(dir, f.Name())) //nolint:gosec // the kernel's own list
		if err != nil {
			continue
		}
		h, matches := parse(string(text))
		h.Name = f.Name()
		for _, a := range Archs {
			if was, ok := out[a]; matches(program(a)) && (!ok || rank(h) > rank(was)) {
				out[a] = h
			}
		}
	}
	return out
}

func rank(h Handler) (n int) {
	if h.Usable() {
		n = 2
	}
	if h.Ours() {
		n++
	}
	return n
}

// parse reads one entry, and says which programs it takes.
func parse(text string) (h Handler, matches func(program []byte) bool) {
	var magic, mask []byte
	offset := 0
	for line := range strings.Lines(text) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch key {
		case "enabled":
			h.Enabled = true
		case "interpreter":
			h.Interpreter = value
		case "flags:":
			h.Fix = strings.Contains(value, "F")
		case "offset":
			offset, _ = strconv.Atoi(value)
		case "magic":
			magic, _ = hex.DecodeString(value)
		case "mask":
			mask, _ = hex.DecodeString(value)
		}
	}
	return h, func(p []byte) bool {
		if len(magic) == 0 || offset < 0 || offset+len(magic) > len(p) {
			return false // for a file name's ending, or for more than a header
		}
		for i, m := range magic {
			bits := byte(0xff)
			if i < len(mask) {
				bits = mask[i]
			}
			if (p[offset+i]^m)&bits != 0 {
				return false
			}
		}
		return true
	}
}

// line is what registers Kild's handler. C: a setuid program such as sudo in a
// container keeps its rights. P: a program sees the name it was started with,
// which this build of QEMU expects.
func line(arch, interpreter string) string {
	q := qemu[arch]
	return fmt.Sprintf(":%s:M:0:%s:%s:%s:CFP", Name(arch), q.magic, q.mask, interpreter)
}

// Why a machine cannot emulate. The agent sends one of these, and the server
// has the words and the command for each: nothing a node says becomes a command.
const (
	NotLinux  = "not_linux"
	NotRoot   = "not_root"
	Container = "container"  // the kernel belongs to the machine around it
	NoKernel  = "no_kernel"  // no binfmt_misc in this kernel
	ReadOnly  = "read_only"  // binfmt_misc cannot be written to
	OldKernel = "old_kernel" // before 4.8: no flag F
	Refused   = "refused"    // the kernel said no for another reason
	Download  = "download"
	Proof     = "proof" // registered, and the program did not run
)

// Problem is why emulation could not be turned on.
type Problem struct {
	Code string
	Err  error
}

func (p *Problem) Error() string {
	if p.Err == nil {
		return p.Code
	}
	return p.Err.Error()
}
func (p *Problem) Unwrap() error { return p.Err }
