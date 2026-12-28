package emulation

import (
	"bytes"
	"debug/elf"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/helpers"
)

// entry is how the kernel shows a handler that was registered with line.
func entry(t *testing.T, arch, interpreter, flags string, enabled bool) string {
	t.Helper()
	q := qemu[arch]
	state := "enabled"
	if !enabled {
		state = "disabled"
	}
	hex := func(s string) string {
		return strings.ReplaceAll(strings.Replace(s, "ELF", `\x45\x4c\x46`, 1), `\x`, "")
	}
	return fmt.Sprintf("%s\ninterpreter %s\nflags: %s\noffset 0\nmagic %s\nmask %s\n", state, interpreter, flags, hex(q.magic), hex(q.mask))
}

func put(t *testing.T, dir, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The proof programs are real ones, each for its own processor only.
func TestPrograms(t *testing.T) {
	for arch, want := range map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64, "riscv64": elf.EM_RISCV} {
		f, err := elf.NewFile(bytes.NewReader(program(arch)))
		if err != nil {
			t.Fatalf("%s: %v", arch, err)
		}
		if f.Machine != want || f.Type != elf.ET_EXEC || len(f.Progs) != 1 || f.Entry != f.Progs[0].Vaddr+120 {
			t.Errorf("%s: %+v", arch, f.FileHeader)
		}
		for _, other := range Archs {
			_, matches := parse(entry(t, other, "/x", "F", true))
			if got := matches(program(arch)); got != (arch == other) {
				t.Errorf("a handler for %s takes a program for %s: %v", other, arch, got)
			}
		}
	}
}

// Handlers are found by what they match, whoever named them, and the one that works is preferred.
func TestLook(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "register", "")
	put(t, dir, "status", "enabled\n")
	put(t, dir, "WSLInterop", "enabled\ninterpreter /init\nflags: P\noffset 0\nmagic 4d5a\n")
	put(t, dir, "python3.12", "enabled\ninterpreter /usr/bin/python3.12\nflags: \nextension .pyc\n")
	put(t, dir, "rosetta", entry(t, "amd64", "/media/rosetta/rosetta", "OCF", true))
	put(t, dir, "qemu-aarch64", entry(t, "arm64", "/usr/bin/qemu-aarch64", "OC", true)) // no F
	got := Look(dir)
	if h := got["amd64"]; h.Name != "rosetta" || !h.Usable() || h.Ours() {
		t.Errorf("amd64: %+v", h)
	}
	if h := got["arm64"]; h.Name != "qemu-aarch64" || h.Usable() {
		t.Errorf("arm64: %+v", h)
	}
	if h, ok := got["riscv64"]; ok {
		t.Errorf("riscv64: %+v", h)
	}
	put(t, dir, Name("arm64"), entry(t, "arm64", "/var/lib/kild-agent/qemu/qemu-aarch64", "POCF", true))
	put(t, dir, Name("amd64"), entry(t, "amd64", "/gone", "POCF", false))
	got = Look(dir)
	if h := got["arm64"]; !h.Ours() || !h.Usable() {
		t.Errorf("Kild's own works and the other one does not: %+v", h)
	}
	if h := got["amd64"]; h.Name != "rosetta" {
		t.Errorf("the one that is enabled goes first: %+v", h)
	}
	if len(Look(filepath.Join(dir, "nowhere"))) != 0 {
		t.Error("nothing is registered where there is no list")
	}
}

// Every machine Kild runs on gets an emulator for each of the others.
func TestPinned(t *testing.T) {
	h, ok := helpers.Embedded().Get(Helper)
	if !ok {
		t.Fatal("the manifest has no " + Helper)
	}
	for _, host := range Archs {
		files := h.Platforms["linux/"+host].Files
		for _, guest := range Archs {
			if has := strings.Contains(" "+strings.Join(files, " ")+" ", " "+Binary(guest)+" "); has != (guest != host) {
				t.Errorf("on %s, for %s: %v", host, guest, files)
			}
		}
	}
	if l := line("arm64", "/a/qemu-aarch64"); !strings.HasPrefix(l, ":kild-qemu-aarch64:M:0:") || !strings.HasSuffix(l, ":/a/qemu-aarch64:CFP") || strings.Count(l, ":") != 7 {
		t.Error(l)
	}
}
