package api

import (
	"testing"

	"github.com/lu2000luk/kild/core/doctor"
	"github.com/lu2000luk/kild/core/domain"
)

// The wizard lists every shipped component under its kind's default: ready extras recommended, those needing
// credentials listed but never recommended, fakes and unknown components never created.
func TestBuildProposals(t *testing.T) {
	defs := []string{"b/railpack", "b/dockerfile", "b/fake", "bc/local", "bc/none", "bc/s3", "c/container", "c/docker", "g/github", "x/new"}
	insts := []*domain.ComponentInstance{{ID: "cmp_rail", Kind: "b", Component: "b/railpack", IsDefault: true}}
	host := doctor.Host{OS: "linux", CgroupV2: true}
	got := map[string]ComponentProposal{}
	var order []string
	for _, p := range buildProposals(defs, insts, host, true, true) {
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
	for _, p := range buildProposals(defs, nil, host, false, false) {
		if !p.Default && p.Recommended {
			t.Errorf("install_all off still recommends the extra %s", p.Component)
		}
	}
}
