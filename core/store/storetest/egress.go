package storetest

import (
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// testEgressUsage: hourly rows add up per (project, environment, service,
// hour), rows of an unknown project are dropped, and pruning keeps newer hours (D89).
func testEgressUsage(t *testing.T, s store.Store) {
	_, p, e := newEnv(t, s)
	h := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	row := func(hour time.Time, tx, rx uint64) domain.EgressUsage {
		return domain.EgressUsage{ProjectID: p.ID, EnvironmentID: e.ID, ResourceID: "res_api", Hour: hour, TxBytes: tx, RxBytes: rx}
	}
	must(t, s.RecordEgressUsage(ctx, []domain.EgressUsage{row(h.Add(10*time.Minute), 100, 300), row(h.Add(time.Hour), 5, 6)}))
	must(t, s.RecordEgressUsage(ctx, []domain.EgressUsage{row(h, 50, 60), {ProjectID: "prj_gone", EnvironmentID: "env_x", ResourceID: "res_x", Hour: h, TxBytes: 1}}))
	got, err := s.EgressUsage(ctx, p.ID, h)
	must(t, err)
	if len(got) != 2 || !got[0].Hour.Equal(h) || got[0].TxBytes != 150 || got[0].RxBytes != 360 || got[1].TxBytes != 5 {
		t.Fatalf("usage %+v, want 150/360 at %s then 5/6 an hour later", got, h)
	}
	if other, err := s.EgressUsage(ctx, "prj_gone", h); err != nil || len(other) != 0 {
		t.Fatalf("rows of an unknown project were kept: %+v %v", other, err)
	}
	n, err := s.PruneEgressUsage(ctx, h.Add(time.Hour))
	must(t, err)
	if got, _ := s.EgressUsage(ctx, p.ID, time.Time{}); n != 1 || len(got) != 1 || got[0].TxBytes != 5 {
		t.Fatalf("prune removed %d, left %+v; want the older hour gone", n, got)
	}
	wantErr(t, s.RecordEgressUsage(ctx, []domain.EgressUsage{{Hour: h}}), store.ErrInvalid)
}
