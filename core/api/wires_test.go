package api

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

func wireByPair(ws []WireRef, a, b string) *WireRef {
	for i := range ws {
		if ws[i].A == min(a, b) && ws[i].B == max(a, b) {
			return &ws[i]
		}
	}
	return nil
}

func TestWireViewsSources(t *testing.T) {
	d := testDoc() // API references db (DATABASE_URL) and Web app (HOST)
	seen := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	ws := wireViews(d, []domain.WireTraffic{
		{A: "res_api", B: "res_web", LastSeen: seen},                 // both
		{A: "res_db", B: "res_web", LastSeen: seen},                  // traffic only
		{A: "res_gone", B: "res_web", LastSeen: seen},                // a resource that no longer exists
		{A: "res_api", B: "res_web", LastSeen: seen.Add(-time.Hour)}, // older duplicate: newest wins
	})
	if len(ws) != 3 {
		t.Fatalf("wires %+v", ws)
	}
	vars := wireByPair(ws, "res_api", "res_db")
	if !reflect.DeepEqual(vars.Sources, []string{WireFromVars}) || vars.LastSeen != nil ||
		!reflect.DeepEqual(vars.Refs, []WireVarRef{{From: "res_api", Key: "DATABASE_URL"}}) {
		t.Errorf("vars wire %+v", vars)
	}
	both := wireByPair(ws, "res_api", "res_web")
	if !reflect.DeepEqual(both.Sources, []string{WireFromVars, WireFromTraffic}) || both.LastSeen == nil || !both.LastSeen.Equal(seen) {
		t.Errorf("both wire %+v", both)
	}
	if !reflect.DeepEqual(both.Refs, []WireVarRef{{From: "res_api", Key: "HOST"}}) {
		t.Errorf("both refs %+v", both.Refs)
	}
	traffic := wireByPair(ws, "res_db", "res_web")
	if !reflect.DeepEqual(traffic.Sources, []string{WireFromTraffic}) || len(traffic.Refs) != 0 {
		t.Errorf("traffic wire %+v", traffic)
	}
	if varWires(d)[0].Sources[0] != WireFromVars || len(varWires(d)) != 2 {
		t.Errorf("var wires %+v", varWires(d))
	}
}

func TestContactPairs(t *testing.T) {
	d := testDoc()
	// A literal internal host is a contact too, without a ${{ }} reference.
	d.Resources["res_web"].Variables = map[string]domain.Variable{"CACHE": {Value: "redis://db.internal:6379"}}
	got := contactPairs(d)
	want := [][2]string{{"res_api", "res_db"}, {"res_api", "res_web"}, {"res_web", "res_db"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("pairs %v, want %v", got, want)
	}
}

// Traffic is batched, appears in the view, is announced once, and expires after the TTL.
func TestTrafficRecorderLifecycle(t *testing.T) {
	s, st := newInternal(t)
	ctx := context.Background()
	ws := &domain.Workspace{Name: "Team"}
	must(t, st.CreateWorkspace(ctx, ws, ""))
	p := &domain.Project{WorkspaceID: ws.ID, Name: "shop"}
	must(t, st.CreateProject(ctx, p))
	doc := domain.NewDocument()
	doc.Resources["res_api"] = &domain.Resource{Kind: domain.KindService, Name: "api"}
	doc.Resources["res_web"] = &domain.Resource{Kind: domain.KindService, Name: "web"}
	e := &domain.Environment{ProjectID: p.ID, Name: "production"}
	must(t, st.CreateEnvironment(ctx, e, doc))

	t0 := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
	ttl := setTrafficTTL.Get(s.cfg, config.Instance)

	// Unflushed observations already show in the view (merged from memory).
	s.traffic.observe(e.ID, "res_web", "res_api", 100, t0)
	s.traffic.observe(e.ID, "res_api", "res_web", 40, t0.Add(time.Second))
	rows, err := s.trafficRows(ctx, st, e.ID, t0)
	must(t, err)
	if len(rows) != 1 || rows[0].A != "res_api" || rows[0].BytesAToB != 40 || rows[0].BytesBToA != 100 || !rows[0].LastSeen.Equal(t0.Add(time.Second)) {
		t.Fatalf("pending rows %+v", rows)
	}
	if got := wireViews(doc, rows); len(got) != 1 || got[0].Sources[0] != WireFromTraffic {
		t.Fatalf("traffic-only wire %+v", got)
	}

	var envs []string
	emit := func(envIDs []string) { envs = append(envs, envIDs...) }
	must(t, s.traffic.flush(ctx, t0.Add(2*time.Second), ttl, func(_ store.Tx, ids []string) error { emit(ids); return nil }))
	if !reflect.DeepEqual(envs, []string{e.ID}) {
		t.Fatalf("new pair announced for %v", envs)
	}
	stored, err := st.WireTraffic(ctx, e.ID, t0.Add(-time.Hour))
	must(t, err)
	if len(stored) != 1 || stored[0].BytesAToB != 40 || stored[0].BytesBToA != 100 {
		t.Fatalf("stored %+v", stored)
	}

	// More traffic on a known pair: bytes add up, no announcement.
	envs = nil
	s.traffic.observe(e.ID, "res_api", "res_web", 10, t0.Add(3*time.Second))
	must(t, s.traffic.flush(ctx, t0.Add(4*time.Second), ttl, func(_ store.Tx, ids []string) error { emit(ids); return nil }))
	stored, _ = st.WireTraffic(ctx, e.ID, t0.Add(-time.Hour))
	if len(envs) != 0 || stored[0].BytesAToB != 50 {
		t.Fatalf("second flush: announced %v, stored %+v", envs, stored)
	}

	// Past the TTL without traffic: pruned and announced as gone.
	late := t0.Add(3*time.Second + ttl + time.Second)
	must(t, s.traffic.flush(ctx, late, ttl, func(_ store.Tx, ids []string) error { emit(ids); return nil }))
	if !reflect.DeepEqual(envs, []string{e.ID}) {
		t.Fatalf("expiry announced for %v", envs)
	}
	if stored, _ = st.WireTraffic(ctx, e.ID, time.Time{}); len(stored) != 0 {
		t.Fatalf("expired pair kept: %+v", stored)
	}
	if pairs, _ := s.traffic.pairs(ctx, e.ID, late.Add(-ttl)); len(pairs) != 0 {
		t.Fatalf("live pairs after expiry %v", pairs)
	}
}

func volDoc() *domain.Document {
	d := domain.NewDocument()
	d.Resources["res_api"] = &domain.Resource{Kind: domain.KindService, Name: "API"}
	d.Resources["res_web"] = &domain.Resource{Kind: domain.KindService, Name: "Web"}
	for _, id := range []string{"res_v1", "res_v2", "res_v3", "res_v4"} {
		d.Resources[id] = &domain.Resource{Kind: domain.KindVolume, Name: id}
	}
	return d
}

// Revision events follow the canvas nodes: an attached volume shows on its
// service, so it never arrives as a node of its own (a template staging a
// service with its volume left free-standing duplicates on the canvas).
func TestNodeChanges(t *testing.T) {
	before := volDoc()
	before.Resources["res_web"].Volumes = []domain.VolumeAttachment{{Volume: "res_v3", MountPath: "/old"}}
	after := volDoc()
	after.Resources["res_db"] = &domain.Resource{Kind: domain.KindService, Name: "DB"}
	after.Resources["res_dbdata"] = &domain.Resource{Kind: domain.KindVolume, Name: "db-data", VolumeGroup: "g"}
	after.Resources["res_db"].Volumes = []domain.VolumeAttachment{{Volume: "res_dbdata", MountPath: "/var/lib/postgresql/data"}}
	after.Resources["res_api"].Volumes = []domain.VolumeAttachment{{Volume: "res_v1", MountPath: "/data"}} // attach a free volume
	after.Resources["res_web"].Volumes = []domain.VolumeAttachment{{Volume: "res_v3", MountPath: "/old"}}
	after.Resources["res_v3"].VolumeGroup = "g" // an attached volume changes: its service's card does
	delete(after.Resources, "res_v4")
	got := nodeChanges(before, after)
	want := []nodeChange{
		{"resource.updated", "res_api"},
		{"resource.created", "res_db"},
		{"resource.deleted", "res_v1"},
		{"resource.deleted", "res_v4"},
		{"resource.updated", "res_web"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
	// Detaching brings the volume back as a node.
	if got := nodeChanges(after, before); !slices.Contains(got, nodeChange{"resource.created", "res_v1"}) || slices.Contains(got, nodeChange{"resource.created", "res_v3"}) {
		t.Errorf("detach: %v", got)
	}
}

func TestCheckVolumes(t *testing.T) {
	d := volDoc()
	api := d.Resources["res_api"]
	m := func(id, p string) VolumeMount { return VolumeMount{Volume: id, MountPath: p} }

	got, err := checkVolumes(d, "res_api", api, []VolumeMount{m("res_v1", "/data/"), m("res_v2", " /cache")}, 3)
	must(t, err)
	if !reflect.DeepEqual(got, []domain.VolumeAttachment{{Volume: "res_v1", MountPath: "/data"}, {Volume: "res_v2", MountPath: "/cache"}}) {
		t.Fatalf("cleaned %+v", got)
	}
	bad := map[string][]VolumeMount{
		"over the limit":   {m("res_v1", "/a"), m("res_v2", "/b"), m("res_v3", "/c"), m("res_v4", "/d")},
		"same mount path":  {m("res_v1", "/data"), m("res_v2", "/data/")},
		"relative path":    {m("res_v1", "data")},
		"root":             {m("res_v1", "/")},
		"not a volume":     {m("res_web", "/w")},
		"listed twice":     {m("res_v1", "/a"), m("res_v1", "/b")},
		"unknown resource": {m("res_nope", "/a")},
	}
	for name, mounts := range bad {
		if _, err := checkVolumes(d, "res_api", api, mounts, 3); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	_, err = checkVolumes(d, "res_api", api, []VolumeMount{m("res_v1", "/a"), m("res_v1", "/b")}, 3)
	if err == nil || !strings.Contains(err.Error(), "already attached to this service at /a") {
		t.Errorf("listed twice: %v, want where it is mounted and what to do", err)
	}
	// Single writer: a volume attached elsewhere is refused.
	d.Resources["res_web"].Volumes = []domain.VolumeAttachment{{Volume: "res_v1", MountPath: "/data"}}
	if _, err := checkVolumes(d, "res_api", api, []VolumeMount{m("res_v1", "/data")}, 3); err == nil {
		t.Error("volume attached twice accepted")
	}
	// A volume can't take volumes.
	if _, err := checkVolumes(d, "res_v2", d.Resources["res_v2"], []VolumeMount{m("res_v3", "/x")}, 3); err == nil {
		t.Error("volume on a volume accepted")
	}
	// The document rules agree: duplicate mount paths and double attachment fail validation.
	d.Resources["res_api"].Volumes = []domain.VolumeAttachment{{Volume: "res_v1", MountPath: "/data"}}
	if d.Validate() == nil {
		t.Error("document with a volume on two services validated")
	}
	d.Resources["res_api"].Volumes = []domain.VolumeAttachment{{Volume: "res_v2", MountPath: "/data"}, {Volume: "res_v3", MountPath: "/data"}}
	d.Resources["res_web"].Volumes = nil
	if d.Validate() == nil {
		t.Error("duplicate mount path validated")
	}
}

func TestResizeAndDetach(t *testing.T) {
	d := volDoc()
	v := d.Resources["res_v1"]
	v.Spec = mustJSON(resourceSpec{Config: map[string]any{"sizeBytes": float64(5 << 30)}})
	if volumeSize(v) != 5<<30 {
		t.Fatalf("size %d", volumeSize(v))
	}
	if checkResize(v, map[string]any{"sizeBytes": float64(4 << 30)}) == nil {
		t.Error("shrink accepted")
	}
	must(t, checkResize(v, map[string]any{"sizeBytes": float64(6 << 30)}))
	d.Resources["res_api"].Volumes = []domain.VolumeAttachment{{Volume: "res_v1", MountPath: "/a"}, {Volume: "res_v2", MountPath: "/b"}}
	ps := detachPatches(d, "res_v1")
	if len(ps) != 1 || ps[0].ResourceID != "res_api" || string(ps[0].Value) != `{"volumes":[{"volume":"res_v2","mountPath":"/b"}]}` {
		t.Fatalf("detach %+v %s", ps, ps[0].Value)
	}
}
