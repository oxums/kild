package fake

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// A pretend warm pool (D359), as c/microvm has it, with warmPool on: held
// workloads, templates, what a start came from, and the reasons not to use one.
// A warm-up command that contains "fail" fails, and one with "hang" takes too long.

const (
	coldStart = containerv1.StartSource_START_SOURCE_COLD
	warmStart = containerv1.StartSource_START_SOURCE_SNAPSHOT
	heldStart = containerv1.StartSource_START_SOURCE_HELD
)

func (c *Config) hostKey() string { return "Fake CPU, Linux " + c.Kernel }

func (c *Config) warmPool() *containerv1.WarmPool {
	if !c.WarmPool {
		return nil
	}
	return &containerv1.WarmPool{HostKey: c.hostKey(), BuildKey: c.Guest}
}

func owner(s *containerv1.WorkloadSpec) string {
	return cmp.Or(s.GetLabels()["kild.sandbox.environment"], s.GetLabels()["kild.environment"])
}

// unfit is why a workload cannot go on from this checkpoint's memory.
func (c *checkpoint) unfit(cfg *Config, spec *containerv1.WorkloadSpec) error {
	switch {
	case c.Owner != owner(spec):
		return errors.New("it belongs to another environment")
	case c.HostKey != cfg.hostKey() && !spec.GetSnapshot().GetFilesOnly():
		return fmt.Errorf("it was saved on %s, and this machine is now %s", c.HostKey, cfg.hostKey())
	case c.Template && len(spec.Mounts) > 0:
		return errors.New("a workload with volumes cannot start from a template")
	}
	return nil
}

// begin decides what a workload starts from and how long that takes. from is
// nil after it when that is not the checkpoint. b.mu is held.
func (b *backend) begin(w *workload, spec *containerv1.WorkloadSpec, from *checkpoint, c *Config) (*checkpoint, error) {
	w.Source, w.Note, w.Broken = 0, "", ""
	if !c.WarmPool {
		return from, nil
	}
	w.Source = int32(coldStart)
	use := spec.GetSnapshot()
	if use.GetHold() {
		if up := strings.Join(use.Warmup, " "); strings.Contains(up, "fail") {
			w.Broken = "the warm-up command ended with exit code 1: npm: not found"
		} else if strings.Contains(up, "hang") {
			w.Broken = "the warm-up command took longer than its limit"
		}
	}
	if spec.RestoreFrom == "" {
		return nil, nil
	}
	err := fmt.Errorf("the snapshot %s is not on this node any more", spec.RestoreFrom)
	if from != nil {
		err = from.unfit(c, spec)
	}
	switch {
	case err == nil && use.GetFilesOnly():
		return from, nil
	case err == nil:
		w.Source, w.PullMs, w.StartMs = int32(warmStart), 0, min(w.StartMs, 30)
		return from, nil
	case use.GetOrCold():
		w.Note = err.Error()
		return nil, nil
	}
	return nil, connect.NewError(connect.CodeFailedPrecondition, err)
}

// claim starts a workload in the one that waits for it.
func (b *backend) claim(w *workload, spec *containerv1.WorkloadSpec, now time.Time) bool {
	st, _ := w.state(now)
	if !w.spec.GetSnapshot().GetHold() || spec.GetSnapshot().GetHold() || st != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING || owner(w.spec) != owner(spec) ||
		!proto.Equal(w.spec.Resources, spec.Resources) || w.spec.GetNetwork().GetNetnsPath() != spec.GetNetwork().GetNetnsPath() || len(spec.Mounts) > 0 {
		return false
	}
	w.spec, w.Source, w.CreatedMs, w.PullMs, w.StartMs = cloneSpec(spec), int32(heldStart), now.UnixMilli(), 0, 0
	return true
}

func (b *backend) TendTemplates(_ context.Context, req *connect.Request[containerv1.TendTemplatesRequest]) (*connect.Response[containerv1.TendTemplatesResponse], error) {
	c := b.cfg.Get()
	if !c.WarmPool {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("c/fake has no templates while warmPool is off"))
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	res := &containerv1.TendTemplatesResponse{}
	named := map[string]bool{}
	for _, t := range req.Msg.Templates {
		named[t.CheckpointId] = true
		cp := b.checkpoints[t.CheckpointId]
		if cp == nil {
			continue
		}
		s := &containerv1.TemplateState{CheckpointId: cp.ID, SizeBytes: cp.SizeBytes, Copies: t.Copies}
		if cp.HostKey != c.hostKey() {
			s.Error = "it was saved on " + cp.HostKey
		}
		for _, w := range b.workloads {
			if st, _ := w.state(time.Now()); w.spec.RestoreFrom == cp.ID && st == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
				s.InUse++
			}
		}
		res.Templates = append(res.Templates, s)
	}
	for id, cp := range b.checkpoints {
		if cp.Template && !named[id] {
			delete(b.checkpoints, id)
			_ = os.RemoveAll(b.checkpointFiles(id))
		}
	}
	return connect.NewResponse(res), b.save()
}
