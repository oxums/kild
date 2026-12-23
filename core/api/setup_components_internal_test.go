package api

import (
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/doctor"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/tailscale"
)

// The wizard lists every shipped component under its kind's default: ready extras recommended, those needing
// credentials listed but never recommended, fakes and unknown components never created.
func TestBuildProposals(t *testing.T) {
	defs := []string{"b/railpack", "b/dockerfile", "b/fake", "bc/local", "bc/none", "bc/s3", "c/container", "c/docker", "g/github", "x/new"}
	insts := []*domain.ComponentInstance{{ID: "cmp_rail", Kind: "b", Component: "b/railpack", IsDefault: true}}
	host := doctor.Host{OS: "linux", CgroupV2: true}
	got := map[string]ComponentProposal{}
	var order []string
	for _, p := range buildProposals(defs, insts, host, true, true, nil) {
		got[p.Component] = p
		order = append(order, p.Component)
	}
	if _, ok := got["b/fake"]; ok {
		t.Fatal("b/fake offered")
	}
	if p := got["b/dockerfile"]; p.Default || !p.Recommended || p.NeedsSetup || !p.Available {
		t.Errorf("b/dockerfile: %+v", p)
	}
	if p := got["b/railpack"]; !p.Default || p.Existing != "cmp_rail" || p.Recommended {
		t.Errorf("b/railpack: %+v", p)
	}
	if p := got["bc/s3"]; !p.NeedsSetup || p.Recommended || p.Reason == "" {
		t.Errorf("bc/s3: %+v", p)
	}
	if p := got["x/new"]; !p.NeedsSetup || p.Recommended {
		t.Errorf("unknown x/new: %+v", p)
	}
	if p := got["c/container"]; p.Existing != "agent:container" || p.Recommended {
		t.Errorf("c/container with an agent: %+v", p)
	}
	if order[1] != "b/railpack" || order[2] != "b/dockerfile" { // g/github, then the builder default before its extra
		t.Errorf("order: %v", order)
	}
	for _, p := range buildProposals(defs, nil, host, false, false, nil) {
		if !p.Default && p.Recommended {
			t.Errorf("install_all off still recommends the extra %s", p.Component)
		}
	}
}

// c/microvm says that a server has no KVM before anyone picks it, and can still be added for a node that has it.
func TestMicroVMProposals(t *testing.T) {
	of := func(h doctor.Host) ComponentProposal {
		for _, p := range buildProposals([]string{"c/container", "c/microvm"}, nil, h, true, true, nil) {
			if p.Component == "c/microvm" {
				return p
			}
		}
		t.Fatal("not offered")
		return ComponentProposal{}
	}
	if p := of(doctor.Host{OS: "linux", CgroupV2: true, KVM: true}); !p.Available || p.Recommended || strings.Contains(p.Reason, "no KVM") {
		t.Errorf("with KVM: %+v", p)
	}
	if p := of(doctor.Host{OS: "linux", CgroupV2: true}); !p.Available || p.Recommended || !p.NeedsSetup || !strings.Contains(p.Reason, "no KVM") || !strings.Contains(p.Reason, "modprobe") {
		t.Errorf("without KVM: %+v", p)
	}
	if p := of(doctor.Host{OS: "darwin"}); p.Available || !strings.Contains(p.Reason, "Needs Linux") {
		t.Errorf("on macOS: %+v", p)
	}
}

// n/ts and e/ts use the host's own Tailscale: offered once it is connected, else explained.
func TestTailscaleProposals(t *testing.T) {
	defs := []string{"n/caddy", "n/ts", "e/ts"}
	host := doctor.Host{OS: "linux", CgroupV2: true}
	for _, p := range buildProposals(defs, nil, host, false, true, nil) {
		if (p.Component == "n/ts" || p.Component == "e/ts") && (!p.Available || !p.Recommended || p.NeedsSetup) {
			t.Errorf("connected: %+v", p)
		}
	}
	seen := 0
	for _, p := range buildProposals(defs, nil, host, false, true, tailscale.Missing("tailscale", nil)) {
		if p.Component == "n/ts" || p.Component == "e/ts" {
			seen++
			if p.Available || p.Recommended || !strings.Contains(p.Reason, "--with tailscale") {
				t.Errorf("missing: %+v", p)
			}
		}
	}
	if seen != 2 {
		t.Errorf("listed %d of n/ts, e/ts", seen)
	}
}
