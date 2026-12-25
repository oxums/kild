package api

import (
	"context"
	"testing"

	"github.com/lu2000luk/kild/core/autoupdate"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/scan"
	"github.com/lu2000luk/kild/core/store"
)

// TestBaseWatchOldDeployments: a built service with no base record (built
// before base image watch) is not followed; the watch starts with the next
// build. Left on Project default it notifies even when the project default
// is off; an explicit off stays off.
func TestBaseWatchOldDeployments(t *testing.T) {
	cfg := config.NewResolver(config.NewMemStore(), nil)
	chain := config.Chain{{Scope: config.ScopeInstance}}
	env := &domain.Environment{ID: "e", ProjectID: "p"}
	res := &domain.Resource{Name: "web", Kind: domain.KindService}
	bases := []autoupdate.BaseImage{{Ref: "golang:1.26", Digest: "sha256:1"}}

	if _, ok := baseService(cfg, chain, env, "r", res, updateSpec{}, nil); ok {
		t.Fatal("no base record: not followed yet")
	}
	sv, ok := baseService(cfg, chain, env, "r", res, updateSpec{}, bases)
	if !ok || sv.Policy.Mode != autoupdate.ModeNotify || sv.Policy.Source != autoupdate.SourceBase || len(sv.Bases) != 1 {
		t.Fatalf("project default (off) on a built service notifies: %+v %v", sv, ok)
	}
	var off updateSpec
	off.Config.Mode = autoupdate.ModeOff
	if _, ok := baseService(cfg, chain, env, "r", res, off, bases); ok {
		t.Fatal("an explicit off stays off")
	}
	var auto updateSpec
	auto.Config.Mode = autoupdate.ModeAuto
	if sv, _ := baseService(cfg, chain, env, "r", res, auto, bases); sv.Policy.Mode != autoupdate.ModeAuto {
		t.Fatalf("an explicit mode applies: %+v", sv.Policy)
	}
}

// TestScanReportOfANode: an image that only a node runs is found without
// naming its platform, whatever processors the two have.
func TestScanReportOfANode(t *testing.T) {
	s, st := newInternal(t)
	ctx := context.Background()
	for _, arch := range []string{"amd64", "arm64", "riscv64"} {
		id := scan.ReportID("sha256:"+arch, "linux/"+arch)
		must(t, st.PutRecord(ctx, &store.Record{Kind: scan.KindReport, ID: id, Scope: "image", ScopeID: id, Data: []byte(`{"id":"` + id + `"}`)}))
		if rep, err := s.scanReport(ctx, "sha256:"+arch, ""); err != nil || rep.ID != id {
			t.Errorf("%s: %+v, %v", arch, rep, err)
		}
	}
}
