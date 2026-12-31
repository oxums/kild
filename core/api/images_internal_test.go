package api

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/deploy"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
)

func TestToNodeImages(t *testing.T) {
	v := toNodeImages([]*agentv1.Image{
		{Ref: "a", SizeBytes: 10, InUse: true},
		{Ref: "b", SizeBytes: 30},
		{Ref: "c", SizeBytes: 20, CreatedAtMs: 1},
		{Ref: "box", SizeBytes: 5, InUse: true, Namespace: "kild-gvisor", Workloads: []string{"sandbox_1", "dep_x"}},
	}, map[string]ImageSandbox{"sandbox_1": {ID: "sandbox_1", Name: "scratch"}}, nil)
	if v.TotalBytes != 65 || v.InUseBytes != 15 || v.UnusedBytes != 50 || v.Unused != 2 {
		t.Fatalf("totals %+v", v)
	}
	if v.Images[0].Ref != "b" || v.Images[3].Ref != "box" || v.Images[1].CreatedAt == "" {
		t.Fatalf("order or time %+v", v.Images)
	}
	if box := v.Images[3]; box.Namespace != "kild-gvisor" || len(box.Sandboxes) != 1 || box.Sandboxes[0].Name != "scratch" {
		t.Fatalf("sandbox image %+v", box)
	}
}

type fakeImages struct {
	list    []*agentv1.Image
	removed []string
	kept    []string // KeepImages
	last    []string // what a full disk makes the agent take
	fail    map[string]error
}

func (f *fakeImages) Images(context.Context) ([]*agentv1.Image, error) { return f.list, nil }
func (f *fakeImages) KeepImages(_ context.Context, refs []string) error {
	f.kept = refs
	return nil
}
func (f *fakeImages) PruneImages(context.Context, time.Duration, bool) (*agentv1.PruneImagesResponse, error) {
	return &agentv1.PruneImagesResponse{Removed: f.last}, nil
}
func (f *fakeImages) RemoveImage(_ context.Context, ref, ns string) error {
	if err := f.fail[ref]; err != nil {
		return err
	}
	f.removed = append(f.removed, ns+"/"+ref)
	return nil
}

func TestPruneImagesProgress(t *testing.T) {
	old := time.Now().Add(-time.Hour).UnixMilli()
	f := &fakeImages{list: []*agentv1.Image{
		{Ref: "used", SizeBytes: 1, InUse: true, CreatedAtMs: old},
		{Ref: "fresh", SizeBytes: 1, CreatedAtMs: time.Now().UnixMilli()},
		{Ref: "a", SizeBytes: 100, CreatedAtMs: old},
		{Ref: "raced", SizeBytes: 50, CreatedAtMs: old},
		{Ref: "box", SizeBytes: 300, CreatedAtMs: old, Namespace: "kild-gvisor"},
	}, fail: map[string]error{"raced": connect.NewError(connect.CodeFailedPrecondition, errors.New("in use"))}}
	var got []ImagePruneProgress
	res, err := pruneImages(context.Background(), f, nil, time.Minute, time.Second, 0, false, func(p ImagePruneProgress) { got = append(got, p) })
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 2 || res.ReclaimedBytes != 400 || len(f.removed) != 2 || f.removed[1] != "kild-gvisor/box" {
		t.Fatalf("removed %+v %v", res, f.removed)
	}
	// one before each image, then done; totals known from the first
	if len(got) != 4 || got[0].Total != 3 || got[0].TotalBytes != 450 || got[0].Current != "a" || got[2].DoneBytes != 150 || got[3].State != "done" || got[3].Done != 3 {
		t.Fatalf("progress %+v", got)
	}

	f.fail["a"] = connect.NewError(connect.CodeUnavailable, errors.New("containerd down"))
	got = nil
	if _, err := pruneImages(context.Background(), f, nil, time.Minute, time.Second, 0, false, func(p ImagePruneProgress) { got = append(got, p) }); err == nil || got[len(got)-1].State != "failed" || got[len(got)-1].Error == "" {
		t.Fatalf("failure: err %v, progress %+v", err, got)
	}

	f.removed = nil
	if res, err := pruneImages(context.Background(), f, nil, time.Minute, time.Second, 0, true, func(ImagePruneProgress) { t.Fatal("dry run sent progress") }); err != nil || len(res.Removed) != 3 || len(f.removed) != 0 {
		t.Fatalf("dry run %+v %v %v", res, err, f.removed)
	}
}

// A limit takes the unused images pulled longest ago, and no more than it has to.
func TestPruneImagesToLimit(t *testing.T) {
	at := func(h int) int64 { return time.Now().Add(-time.Duration(h) * time.Hour).UnixMilli() }
	list := []*agentv1.Image{
		{Ref: "large-new", SizeBytes: 500, CreatedAtMs: at(1)},
		{Ref: "runs", SizeBytes: 300, InUse: true, CreatedAtMs: at(9)},
		{Ref: "docker.io/library/sleeps:1", SizeBytes: 100, CreatedAtMs: at(8)},
		{Ref: "middle", SizeBytes: 60, CreatedAtMs: at(5)},
		{Ref: "oldest", SizeBytes: 50, CreatedAtMs: at(7)},
	}
	for limit, want := range map[int64][]string{2000: {}, 1010: {}, 1000: {"oldest"}, 900: {"oldest", "middle"}, 1: {"oldest", "middle", "large-new"}} {
		for _, dry := range []bool{true, false} {
			f := &fakeImages{list: list, last: []string{"never asked for"}}
			res, err := pruneImages(context.Background(), f, []string{"sleeps:1"}, time.Minute, time.Second, limit, dry, func(ImagePruneProgress) {})
			if err != nil || !slices.Equal(res.Removed, want) || !dry && len(f.removed) != len(want) {
				t.Errorf("limit %d, dry %v: %v (removed %v), want %v, %v", limit, dry, res.Removed, f.removed, want, err)
			}
		}
	}
}

// Sleeping services' images stay, by reference in any spelling and by digest; only the agent's
// own look at a full disk takes them.
func TestPruneKeepsNeededImages(t *testing.T) {
	old := time.Now().Add(-time.Hour).UnixMilli()
	list := []*agentv1.Image{
		{Ref: "docker.io/grafana/grafana:latest", Digest: "sha256:1", SizeBytes: 7, CreatedAtMs: old},
		{Ref: "docker.io/library/app:2", Digest: "sha256:2", CreatedAtMs: old},
		{Ref: "docker.io/library/old:1", Digest: "sha256:3", CreatedAtMs: old},
	}
	needs := []deploy.ImageNeed{{Image: "grafana/grafana", ResourceID: "r1", Name: "grafana", State: "sleeping"}, {Image: "sha256:2", ResourceID: "r2", Name: "app", State: "paused"}}
	f := &fakeImages{list: list}
	res, err := pruneImages(context.Background(), f, imageRefs(needs), time.Minute, time.Second, 0, false, func(ImagePruneProgress) {})
	if err != nil || !slices.Equal(res.Removed, []string{"docker.io/library/old:1"}) || len(f.kept) != 2 {
		t.Fatalf("removed %v, told the agent to keep %v, err %v", res.Removed, f.kept, err)
	}
	f = &fakeImages{list: list, last: []string{"docker.io/grafana/grafana:latest"}}
	if res, _ = pruneImages(context.Background(), f, imageRefs(needs), time.Minute, time.Second, 0, false, func(ImagePruneProgress) {}); len(res.Removed) != 2 {
		t.Fatalf("a full disk: removed %v", res.Removed)
	}
	v := toNodeImages(list, nil, needs)
	if v.Unused != 1 || v.InUseBytes != 7 || v.Images[0].NeededBy[0].Name != "grafana" {
		t.Fatalf("listed %+v", v)
	}
}
