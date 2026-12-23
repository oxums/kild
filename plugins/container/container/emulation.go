package container

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/plugins/volume/dir"
)

// Emulation (D12, D91): a workload of a foreign architecture runs under QEMU
// user-mode emulation, which the kernel starts through a binfmt_misc handler.
// The handler must carry the F (fix-binary) flag: the kernel then opens the
// interpreter when it is registered, so it works inside a container's mount
// namespace, where /usr/bin/qemu-*-static does not exist (kernel
// admin-guide/binfmt-misc; Fedora bug 1384615). tonistiigi/binfmt and the
// distributions' qemu-user-static packages register it that way.

// qemuNames are the binfmt_misc handler names per architecture.
var qemuNames = map[containerv1.Architecture]string{
	containerv1.Architecture_ARCHITECTURE_AMD64:   "qemu-x86_64",
	containerv1.Architecture_ARCHITECTURE_ARM64:   "qemu-aarch64",
	containerv1.Architecture_ARCHITECTURE_RISCV64: "qemu-riscv64",
}

// emulator is one registered handler.
type emulator struct {
	Name        string
	Interpreter string
	Enabled     bool
	Fix         bool // F flag
}

// emulators reads the handlers registered under dir (/proc/sys/fs/binfmt_misc).
// Nothing there (another OS, binfmt_misc not mounted): none.
func emulators(binfmtDir string) map[containerv1.Architecture]emulator {
	out := map[containerv1.Architecture]emulator{}
	for a, name := range qemuNames {
		for _, n := range []string{name, name + "-static"} { // Arch and some Fedora releases add -static
			data, err := os.ReadFile(filepath.Join(binfmtDir, n))
			if err != nil {
				continue
			}
			e := parseBinfmt(string(data))
			e.Name = n
			if prev, ok := out[a]; !ok || !usable(prev) {
				out[a] = e
			}
		}
	}
	return out
}

// parseBinfmt reads one /proc/sys/fs/binfmt_misc/<name> file.
func parseBinfmt(text string) emulator {
	var e emulator
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "enabled":
			e.Enabled = true
		case strings.HasPrefix(line, "interpreter "):
			e.Interpreter = strings.TrimSpace(strings.TrimPrefix(line, "interpreter "))
		case strings.HasPrefix(line, "flags:"):
			e.Fix = strings.Contains(strings.TrimPrefix(line, "flags:"), "F")
		}
	}
	return e
}

func usable(e emulator) bool { return e.Enabled && e.Fix }

// archOf is the contract value of an OCI architecture name.
func archOf(name string) containerv1.Architecture {
	for _, a := range []containerv1.Architecture{containerv1.Architecture_ARCHITECTURE_AMD64, containerv1.Architecture_ARCHITECTURE_ARM64, containerv1.Architecture_ARCHITECTURE_RISCV64} {
		if ociArch(a) == name {
			return a
		}
	}
	return containerv1.Architecture_ARCHITECTURE_UNSPECIFIED
}

// installHint is how to register QEMU on this host (hostreq.Qemu, D114); arch is the one missing.
func installHint(string) string { return hostreq.Qemu.Fix() }

// checkArch refuses an architecture this backend cannot run, naming the
// missing switch or host piece and the fix; an emulated one is a warning.
func checkArch(a containerv1.Architecture, c Config, em map[containerv1.Architecture]emulator, bad, warn func(p, code, msg string)) {
	host := hostArch()
	if a == containerv1.Architecture_ARCHITECTURE_UNSPECIFIED || a == host {
		return
	}
	name, hostName := ociArch(a), ociArch(host)
	if name == "" {
		bad("/architecture", "unsupported", fmt.Sprintf("unknown architecture %s: use amd64, arm64 or riscv64", a))
		return
	}
	e, registered := em[a]
	binfmt := filepath.Join(firstNonEmpty(c.BinfmtDir, "/proc/sys/fs/binfmt_misc"), qemuNames[a])
	switch {
	case !c.Emulation:
		bad("/architecture", "unsupported", fmt.Sprintf("this node is %s, and %s workloads need emulation, which is off on this backend. "+
			"Turn on \"Allow emulation\" in its settings (Settings → Components, emulation), after registering QEMU: %s. Or set the service's architecture to %s",
			hostName, name, installHint(name), hostName))
	case !slices.Contains(c.EmulatedArchitectures, name):
		bad("/architecture", "unsupported", fmt.Sprintf("%s is not in this backend's \"Architectures to emulate\" (%s). Add it in its settings (emulatedArchitectures), or set the service's architecture to %s",
			name, strings.Join(c.EmulatedArchitectures, ", "), hostName))
	case !registered:
		bad("/architecture", "unavailable", fmt.Sprintf("emulation is on, but no QEMU handler for %s is registered with the kernel (%s is missing). Register one: %s",
			name, binfmt, installHint(name)))
	case !e.Enabled:
		bad("/architecture", "unavailable", fmt.Sprintf("the QEMU handler for %s (%s) is registered but disabled. Enable it: echo 1 | sudo tee %s",
			name, e.Name, filepath.Join(filepath.Dir(binfmt), e.Name)))
	case !e.Fix:
		bad("/architecture", "unavailable", fmt.Sprintf("the QEMU handler for %s (%s) is registered without the F (fix-binary) flag, so containers cannot find %s inside their own filesystem. "+
			"Re-register it: docker run --privileged --rm tonistiigi/binfmt --uninstall %s && docker run --privileged --rm tonistiigi/binfmt --install %s",
			name, e.Name, firstNonEmpty(e.Interpreter, "the interpreter"), e.Name, name))
	default:
		warn("/architecture", "emulated", fmt.Sprintf("%s runs emulated on this %s node (QEMU user mode): expect it several times slower, and programs that use unusual system calls may fail", name, hostName))
	}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// extendCaps adds emulation, checkpoints and the flavor's changes.
func (b *backend) extendCaps(caps *containerv1.Capabilities) {
	c := b.cfg.Get()
	if c.Emulation {
		em := emulators(c.BinfmtDir)
		for _, n := range c.EmulatedArchitectures {
			if a := archOf(n); a != hostArch() && usable(em[a]) {
				caps.EmulatedArchitectures = append(caps.EmulatedArchitectures, a)
			}
		}
	}
	if b.fl.Checkpoints {
		caps.Checkpoint = containerv1.Checkpoint_CHECKPOINT_MEMORY
	}
	if b.fl.ExecFiles {
		caps.Files = true
	}
	if b.fl.Capabilities != nil {
		b.fl.Capabilities(caps)
	}
}

// validateSpec is validate plus restore_from and the flavor's own checks.
func (b *backend) validateSpec(spec *containerv1.WorkloadSpec) *componentv1.Diagnostics {
	d := validate(spec, *b.cfg.Get())
	if spec == nil {
		return d
	}
	if r := spec.RestoreFrom; r != "" {
		switch {
		case !b.fl.Checkpoints:
			d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/restoreFrom", Code: "unsupported",
				Message: b.id() + " cannot start a workload from a checkpoint (capabilities.checkpoint is NONE). Use c/gvisor or c/microvm for sandboxes"})
		case !idGrammar.MatchString(r):
			d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/restoreFrom", Code: "pattern", Message: "a checkpoint id is letters, digits, '.', '_' and '-'"})
		}
	}
	if b.fl.VM == nil {
		if spec.GetSnapshot().GetHold() {
			d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/snapshot/hold", Code: "unsupported", Message: b.id() + " cannot keep a workload ready before it starts (capabilities.warm_pool is not set). Use c/microvm"})
		}
		if spec.Nested != nil { // it gets every capability: only a kernel of its own makes that safe
			d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/nested", Code: "unsupported", Message: b.id() + " does not run workloads that make containers themselves: they share this machine's kernel. Use c/microvm"})
		}
	}
	if b.fl.Validate != nil {
		b.fl.Validate(spec, d)
	}
	return d
}

// allVolumeRoots are the directories volumes are looked up in, v/dir's first.
func allVolumeRoots(c Config) []string {
	return append([]string{c.VolumeRoot}, c.VolumeRoots...)
}

// volumeRootFor is the first root holding volume id (v/dir's when none does,
// so the error names it).
func volumeRootFor(c Config, id string) string {
	for _, r := range allVolumeRoots(c) {
		if r == "" || !filepath.IsAbs(r) {
			continue
		}
		if st, err := os.Stat(dir.DataPath(r, id)); err == nil && st.IsDir() {
			return r
		}
	}
	return c.VolumeRoot
}
