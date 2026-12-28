package bk

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/core/emulation"
)

// Builds for another processor (D391). BuildKit starts each step with the
// emulator it finds in its PATH as buildkit-qemu-<processor>, inside the step's
// own container (solver/llbsolver/ops/exec_binfmt.go), so nothing is installed
// on the machine and nothing registered with its kernel. An emulator that is
// registered there goes first; the list is read again before every build, as
// probe asks for the workers (control.ListWorkers).

// emulatorFiles are the emulators in BuildKit's release for this machine: one
// for every other processor Kild knows.
func emulatorFiles() (out []string) {
	for _, a := range emulation.Others() {
		out = append(out, emulatorFile(a))
	}
	return out
}

func emulatorFile(arch string) string { return "buildkit-" + emulation.Binary(arch) }

// platformArch is arm64 for linux/arm64/v8.
func platformArch(platform string) string {
	_, a, _ := strings.Cut(platform, "/")
	a, _, _ = strings.Cut(a, "/")
	return a
}

// platforms is what this builder builds for, the machine's own first. The
// setting only narrows it, except for a BuildKit that is not Kild's: nobody
// knows what that one can do.
func (c *Config) platforms() []string {
	all := []string{"linux/" + runtime.GOARCH}
	if c.BuildkitAddress != "" {
		if len(c.Platforms) > 0 {
			return c.Platforms
		}
		return all
	}
	for _, a := range emulation.Others() {
		all = append(all, "linux/"+a)
	}
	if len(c.Platforms) == 0 {
		return all
	}
	return slices.DeleteFunc(all, func(p string) bool { return !slices.Contains(c.Platforms, p) })
}

// notBuilt says why a platform is refused, and what to change.
func (c *Config) notBuilt(platform string) string {
	builds := strings.Join(c.platforms(), ", ")
	if builds == "" {
		builds = "nothing that this machine can make"
	}
	s := platform + " is not built here: this builder builds " + builds + " (platforms setting). Add " + platform + " under Platforms in Settings, Components"
	if c.BuildkitAddress != "" {
		return s + ", if the BuildKit at " + c.BuildkitAddress + " can build it"
	}
	return s + ", or clear that list"
}

// emulates is the processor whose programs a build for platforms runs under
// emulation. "": none, or nobody knows, as the BuildKit is not Kild's.
func (c *Config) emulates(platforms []string) string {
	for _, p := range platforms {
		if a := platformArch(p); a != runtime.GOARCH && c.BuildkitAddress == "" {
			return a
		}
	}
	return ""
}

// Emulators makes sure BuildKit can run programs of arch. A new installation
// has the emulators from the start. One that an older Kild made gets them here,
// next to the files its daemon runs from, which stay as they are.
func (d *Daemon) Emulators(ctx context.Context, c *Config, stateDir, arch string, log func(string)) error {
	if emulation.Here(emulation.Dir)[arch].Usable() {
		return nil // BuildKit takes the kernel's first
	}
	d.emulators.Lock() // one download at a time, and not d.mu: other builds go on meanwhile
	defer d.emulators.Unlock()
	helpers := filepath.Join(c.workDir(stateDir), "helpers")
	d.mu.Lock()
	bin, err := ensureHelper(ctx, c, helpers, helperBuildKit)
	d.mu.Unlock()
	if err != nil || filesThere(bin, []string{emulatorFile(arch)}) {
		return err
	}
	log("fetching BuildKit's emulators, once: this machine has BuildKit from a Kild that did not keep them")
	tmp, err := fetchHelper(ctx, c, helpers, helperBuildKit)
	if err != nil {
		return fmt.Errorf("this build is for %s and needs BuildKit's emulator for it: %w", arch, err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	for _, f := range helperBuildKit.Extra {
		if err := os.Rename(filepath.Join(tmp, f), filepath.Join(bin, f)); err != nil {
			return fmt.Errorf("install %s into %s: %w", f, bin, diskHint(err))
		}
	}
	return nil
}

// crashCodes end a program that a signal ended: illegal instruction, trap,
// abort and segmentation fault.
var crashCodes = regexp.MustCompile(`exit code: (132|133|134|139)\b`)

// qemuCrash is what QEMU says when a program under it ends that way, also where
// a program in between (npm, make) ends with a code of its own. A step on the
// machine's own processor (FROM --platform=$BUILDPLATFORM) never says it, and
// nothing else tells the two apart: BuildKit names a step's processor only in
// builds for several.
const qemuCrash = "qemu: uncaught target signal"

// emulatorCrash explains a step in which QEMU said so.
func emulatorCrash(arch, err string) string {
	how := ""
	if m := crashCodes.FindStringSubmatch(err); m != nil {
		how = " (exit code " + m[1] + ")"
	}
	return fmt.Sprintf("A program crashed under emulation%s: this step ran for %s on this %s machine. That is probably the emulator and not your code. "+
		"Let the build stage run on the machine's own processor, with FROM --platform=$BUILDPLATFORM in the Dockerfile, or build the image on a machine with that processor and deploy it from a registry", how, arch, runtime.GOARCH)
}

// foreignBaseRe is the frontend's warning (InvalidBaseImagePlatform) about an
// image that is not a list of platforms, so that there was nothing to choose.
var foreignBaseRe = regexp.MustCompile(`Base image (\S+) was pulled with platform "([^"]+)", expected "([^"]+)"`)

// foreignBase explains it. BuildKit goes on, and either the first RUN fails
// with an error that names neither, or the image holds programs that do not start.
func foreignBase(warning string) string {
	m := foreignBaseRe.FindStringSubmatch(warning)
	if m == nil {
		return ""
	}
	image, has, want := m[1], platformArch(m[2]), platformArch(m[3])
	if has == "" {
		return "" // it does not say what it is for, as an image of files only
	}
	return fmt.Sprintf("%s has no %s build. Start FROM an image that has one, or set the service's architecture to %s, the only one it is made for. "+
		"If the build only copies files out of it, say so: FROM --platform=%s %s", image, want, has, m[2], image)
}

// OnlyCommon refuses riscv64 for a builder whose own images are made for x86-64 and ARM64 only.
func (j *Job) OnlyCommon(builder string) error {
	if j.Emulates != "riscv64" {
		return nil
	}
	return errors.New(builder + " makes images for amd64 and arm64, not for riscv64. Add a Dockerfile to the repository and set the builder to Dockerfile, or set the service's architecture to one of these")
}

// DotnetWarning is for the log of a build that compiles .NET for the processor arch under emulation.
func DotnetWarning(arch string) string {
	return fmt.Sprintf("warning: this build compiles .NET for %s under emulation, which Microsoft does not support: it can crash or never end. "+
		"Let the SDK run on this machine's own %s processor: FROM --platform=$BUILDPLATFORM for the SDK's stage, and dotnet publish -a $TARGETARCH. "+
		"The guide \"Build and run for other processors\" has the whole Dockerfile", arch, runtime.GOARCH)
}
