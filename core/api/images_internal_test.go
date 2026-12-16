package api

import (
	"testing"

	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
)

func TestToNodeImages(t *testing.T) {
	v := toNodeImages([]*agentv1.Image{
		{Ref: "a", SizeBytes: 10, InUse: true},
		{Ref: "b", SizeBytes: 30},
		{Ref: "c", SizeBytes: 20, CreatedAtMs: 1},
	})
	if v.TotalBytes != 60 || v.InUseBytes != 10 || v.UnusedBytes != 50 || v.Unused != 2 {
		t.Fatalf("totals %+v", v)
	}
	if v.Images[0].Ref != "b" || v.Images[2].Ref != "a" || v.Images[1].CreatedAt == "" {
		t.Fatalf("order or time %+v", v.Images)
	}
}
