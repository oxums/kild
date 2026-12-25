package doctor

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func riscvProbe(helpers ...string) *Probe {
	p := fakeProbe(map[string]string{"proc/cpuinfo": "processor\t: 0\nuarch\t: sifive,u74-mc\n"})
	p.GOARCH = "riscv64"
	p.Helper = func(n string) bool { return slices.Contains(helpers, n) }
	return p
}

// Every part that does not work says why and what to use instead, and amd64
// and arm64 are not asked at all.
func TestParts(t *testing.T) {
	for _, arch := range most {
		p := fakeProbe(nil)
		p.GOARCH = arch
		if p.Parts() != nil || p.Host("").Missing("c/gvisor") != "" {
			t.Errorf("%s has a list of parts", arch)
		}
		if _, ok := byID(p.Run(context.Background(), Options{Groups: []string{GroupHost}, Limits: LimitsFrom(nil)}))["host.parts"]; ok {
			t.Errorf("%s has the row", arch)
		}
	}
	p := riscvProbe("caddy", "buildkit", "syft")
	r := p.Run(context.Background(), Options{Groups: []string{GroupHost}, Limits: LimitsFrom(nil)})
	c := byID(r)["host.parts"]
	if c.Status != Warn || c.Fix == "" || len(c.Parts) != len(parts) || r.Host.CPUModel != "sifive,u74-mc" {
		t.Fatalf("%+v, CPU %q", c, r.Host.CPUModel)
	}
	for i, s := range parts {
		canMiss := len(s.arch) > 0 || len(s.helpers) > 0
		if canMiss != (s.why != "" && s.instead != "") {
			t.Errorf("%s: what can be missing needs both a reason and an alternative", s.title)
		}
		if !c.Parts[i].Works && c.Parts[i].Detail == "" {
			t.Errorf("%s is missing without a word", s.title)
		}
	}
	h := p.Host("")
	for id, missing := range map[string]bool{"c/container": false, "b/dockerfile": false, "c/gvisor": true, "c/microvm": true, "v/image": true, "o/victoria": true, "f/deno": true, "f/wasm": true, "b/railpack": true} {
		if (h.Missing(id) != "") != missing {
			t.Errorf("%s: %q", id, h.Missing(id))
		}
	}
	if !strings.Contains(h.Missing("c/gvisor"), "Use c/container") {
		t.Error(h.Missing("c/gvisor"))
	}
	for arch, missing := range map[string]bool{"amd64": false, "arm64": false, "riscv64": true, "": false} { // a node that never said is not judged
		if (MissingOn(arch, "c/gvisor") != "") != missing || MissingOn(arch, "c/container") != "" {
			t.Errorf("a node with %q: %q", arch, MissingOn(arch, "c/gvisor"))
		}
	}
	// Pinning a build switches the part on by itself.
	if why := riscvProbe("victoria-logs", "victoria-metrics", "victoria-traces").Host("").Missing("o/victoria"); why != "" {
		t.Errorf("with builds: %s", why)
	}
}

// A program somebody built and installed counts, and so does one the settings name by its path.
func TestPartsOwnProgram(t *testing.T) {
	p := riscvProbe()
	p.LookPath = func(f string) (string, error) {
		if f == "workerd" {
			return "/usr/local/bin/workerd", nil
		}
		return "", errors.New("not found")
	}
	h := p.Host("")
	if h.Missing("f/workerd") != "" {
		t.Error("an installed workerd does not count")
	}
	for _, x := range []struct {
		id       string
		settings map[string]any
		refused  bool
	}{
		{"f/deno", nil, true},
		{"f/deno", map[string]any{"binary": "deno"}, true}, // the form sends its default
		{"f/deno", map[string]any{"binary": "/opt/deno/deno"}, false},
		{"o/victoria", map[string]any{"logsSha256": ""}, true},
		{"o/victoria", map[string]any{"logsSha256": "ab"}, false},
		{"c/gvisor", map[string]any{"binary": "/opt/runsc", "runsc": "/opt/runsc"}, true},
		{"c/container", nil, false},
	} {
		if why := h.Refuse(x.id, x.settings); (why != "") != x.refused {
			t.Errorf("%s %v: %q", x.id, x.settings, why)
		}
	}
}
