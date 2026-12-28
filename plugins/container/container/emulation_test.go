package container

import (
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/emulation"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/plugins/hostreq"
)

func TestEmulators(t *testing.T) {
	em := emulators("testdata/binfmt")
	if e := em[containerv1.Architecture_ARCHITECTURE_ARM64]; !e.Usable() || e.Interpreter != "/usr/bin/qemu-aarch64-static" {
		t.Errorf("arm64: %+v", e)
	}
	if e := em[containerv1.Architecture_ARCHITECTURE_RISCV64]; !e.Enabled || e.Fix {
		t.Errorf("riscv64 (no F flag): %+v", e)
	}
	if e := em[containerv1.Architecture_ARCHITECTURE_AMD64]; e.Enabled || !e.Fix {
		t.Errorf("amd64 (disabled): %+v", e)
	}
	if len(emulators("testdata/no-such-dir")) != 0 {
		t.Error("a missing binfmt_misc directory must mean no emulators")
	}
}

// TestCheckArch covers each reason a foreign architecture is refused, and
// that an allowed, registered one passes with an "emulated" warning (D91).
func TestCheckArch(t *testing.T) {
	if runtime.GOARCH != "amd64" {
		t.Skip("the testdata handlers are for an amd64 host")
	}
	em := emulators("testdata/binfmt")
	all := []string{"amd64", "arm64", "riscv64"}
	run := func(a containerv1.Architecture, c Config) *componentv1.Diagnostics {
		d := &componentv1.Diagnostics{}
		checkArch(a, c, em, func(p, code, msg string) {
			d.Errors = append(d.Errors, &componentv1.FieldError{Path: p, Code: code, Message: msg})
		},
			func(p, code, msg string) {
				d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: p, Code: code, Message: msg})
			})
		return d
	}
	arm, rv := containerv1.Architecture_ARCHITECTURE_ARM64, containerv1.Architecture_ARCHITECTURE_RISCV64
	for name, tc := range map[string]struct {
		a    containerv1.Architecture
		c    Config
		want string
	}{
		"emulation off":         {arm, Config{EmulatedArchitectures: all}, "kild nodes emulation <machine> add arm64"},
		"not listed":            {arm, Config{Emulation: true, EmulatedArchitectures: []string{"riscv64"}}, "emulatedArchitectures"},
		"no F flag":             {rv, Config{Emulation: true, EmulatedArchitectures: all}, "F (fix-binary)"},
		"no handler registered": {arm, Config{Emulation: true, EmulatedArchitectures: all, BinfmtDir: "/nowhere"}, "no QEMU handler"},
	} {
		e := em
		if tc.c.BinfmtDir == "/nowhere" {
			e = nil
		}
		d := &componentv1.Diagnostics{}
		checkArch(tc.a, tc.c, e, func(p, code, msg string) { d.Errors = append(d.Errors, &componentv1.FieldError{Path: p, Message: msg}) }, func(string, string, string) {})
		if len(d.Errors) != 1 || !strings.Contains(d.Errors[0].Message, tc.want) {
			t.Errorf("%s: %v, want an error naming %q", name, d.Errors, tc.want)
		}
	}
	d := run(arm, Config{Emulation: true, EmulatedArchitectures: all})
	if len(d.Errors) != 0 || len(d.Warnings) != 1 || d.Warnings[0].Code != "emulated" {
		t.Errorf("allowed arm64: errors %v, warnings %v", d.Errors, d.Warnings)
	}
	if d := run(containerv1.Architecture_ARCHITECTURE_AMD64, Config{}); len(d.Errors)+len(d.Warnings) != 0 {
		t.Errorf("native: %v %v", d.Errors, d.Warnings)
	}
	b := newBackend(nil)
	_, _ = b.cfg.Set([]byte(`{"emulation":true,"emulatedArchitectures":["amd64","arm64","riscv64"],"binfmtDir":"testdata/binfmt"}`))
	caps := &containerv1.Capabilities{}
	b.extendCaps(caps)
	if len(caps.EmulatedArchitectures) != 1 || caps.EmulatedArchitectures[0] != arm {
		t.Errorf("emulated_architectures = %v, want [arm64] (riscv64 lacks F, amd64 is native)", caps.EmulatedArchitectures)
	}
	if caps.Checkpoint != containerv1.Checkpoint_CHECKPOINT_UNSPECIFIED {
		t.Errorf("c/container must not claim checkpoints: %v", caps.Checkpoint)
	}
}

// The host check finds QEMU for every architecture this backend emulates, and
// Alpine, which has one package for each, installs them all.
func TestQemuRequirementCoversArchitectures(t *testing.T) {
	apk := ""
	for _, r := range hostreq.Qemu.Recipes {
		if r.ID == "apk" {
			apk = r.Command
		}
	}
	for _, a := range emulation.Archs {
		n := emulation.Binary(a)
		if q := hostreq.Qemu; !slices.Contains(q.Binaries, n) || !slices.Contains(q.Binaries, n+"-static") || !slices.Contains(q.Paths, "/proc/sys/fs/binfmt_misc/"+n) {
			t.Errorf("hostreq.Qemu does not look for %s", n)
		}
		if !strings.Contains(apk, " "+n+" ") {
			t.Errorf("Alpine's recipe does not install %s: %s", n, apk)
		}
	}
}
