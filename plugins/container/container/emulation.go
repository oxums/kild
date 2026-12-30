package container

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/core/emulation"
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
// admin-guide/binfmt-misc; Fedora bug 1384615). Kild's own handlers (D391,
// core/emulation), tonistiigi/binfmt's and the distributions' qemu-user-static
// packages' have it.

// emulator is one registered handler.
type emulator = emulation.Handler

// emulators reads the handlers registered under dir (/proc/sys/fs/binfmt_misc).
// Nothing there (another OS, binfmt_misc not mounted): none.
func emulators(binfmtDir string) map[containerv1.Architecture]emulator {
	out := map[containerv1.Architecture]emulator{}
	for name, h := range emulation.Here(binfmtDir) {
		out[archOf(name)] = h
	}
	return out
}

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
	binfmt := firstNonEmpty(c.BinfmtDir, emulation.Dir)
	switch {
	case !c.Emulation:
		bad("/architecture", "unsupported", fmt.Sprintf("this node is %s, and %s workloads need emulation, which is off on this backend. "+
			"Turn it on for this machine on its page (Settings → Nodes), or with: kild nodes emulation <machine> add %s. Or set the service's architecture to %s",
			hostName, name, name, hostName))
	case !slices.Contains(c.EmulatedArchitectures, name):
		bad("/architecture", "unsupported", fmt.Sprintf("%s is not in this backend's \"Architectures to emulate\" (%s). Add it in its settings (emulatedArchitectures), or set the service's architecture to %s",
			name, strings.Join(c.EmulatedArchitectures, ", "), hostName))
	case !registered:
		bad("/architecture", "unavailable", fmt.Sprintf("emulation is on, but no QEMU handler for %s is registered with the kernel (none in %s). Turn it on on the machine's page (Settings → Nodes), with: kild nodes emulation <machine> add %s, or by hand: %s",
			name, binfmt, name, installHint(name)))
	case !e.Enabled:
		bad("/architecture", "unavailable", fmt.Sprintf("the QEMU handler for %s (%s) is registered but disabled. Enable it: echo 1 | sudo tee %s",
			name, e.Name, filepath.Join(binfmt, e.Name)))
	case !e.Fix:
		bad("/architecture", "unavailable", fmt.Sprintf("the QEMU handler for %s (%s) is registered without the F (fix-binary) flag, so containers cannot find %s inside their own filesystem. "+
			"Turn emulation on on the machine's page (Settings → Nodes), or with: kild nodes emulation <machine> add %s. Kild then registers its own and leaves that one alone",
			name, e.Name, firstNonEmpty(e.Interpreter, "the interpreter"), name))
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
			if a := archOf(n); a != hostArch() && em[a].Usable() {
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
	if b.fl.VM == nil {
		caps.GpuSupport = b.gpus().Support(b.ctx)
		caps.Gpu = caps.GpuSupport.Ready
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
	if b.fl.VM != nil && spec.GetResources().GetGpus() > 0 { // also when somebody wrote "gpu" into its config
		d.Errors = slices.DeleteFunc(d.Errors, func(e *componentv1.FieldError) bool { return e.Path == "/resources/gpus" })
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/resources/gpus", Code: "unsupported", Message: b.id() + " cannot give a GPU to a virtual machine. Run this service on c/container or c/gvisor"})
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
