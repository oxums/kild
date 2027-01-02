package container

import (
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/oxums/kild/core/image"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
)

// Image pull progress per workload (Workload.pull): set by the apply while it
// pulls, kept until the workload is deleted so the core sees how it ended.

// setPull records handle's pull. Reports for a handle that was deleted
// meanwhile (a shared pull outlives a cancelled apply) are dropped, unless new.
func (b *backend) setPull(handle string, p *containerv1.ImagePull, isNew bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.pulls[handle]; ok || isNew {
		b.pulls[handle] = p
	}
}

// failPull marks handle's pull failed with err (what, why and the fix: image.Explain).
func (b *backend) failPull(handle string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p := b.pulls[handle]; p != nil && p.Phase != "done" {
		p = proto.Clone(p).(*containerv1.ImagePull)
		p.Phase, p.Error, p.FinishedAtMs = "failed", err.Error(), time.Now().UnixMilli()
		b.pulls[handle] = p
	}
}

// attachPulls sets Workload.pull on the listed workloads (the caller must not hold b.mu).
func (b *backend) attachPulls(ws map[string]*containerv1.Workload) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for h, w := range ws {
		if p := b.pulls[h]; p != nil {
			w.Pull = proto.Clone(p).(*containerv1.ImagePull)
		}
	}
}

// pullOf maps an image service report to the contract's shape.
func pullOf(ref string, start time.Time, p image.Progress) *containerv1.ImagePull {
	out := &containerv1.ImagePull{Ref: ref, StartedAtMs: start.UnixMilli(), Cached: p.Cached}
	switch p.Status {
	case "unpacking":
		out.Phase = "extracting"
	case "done":
		out.Phase, out.FinishedAtMs = "done", time.Now().UnixMilli()
	default: // resolving, downloading
		out.Phase = p.Status
	}
	for _, l := range p.Layers {
		out.Layers = append(out.Layers, &containerv1.PullLayer{Id: l.ID, Status: l.Status, Current: l.Current, Total: l.Total, From: l.From})
	}
	return out
}
