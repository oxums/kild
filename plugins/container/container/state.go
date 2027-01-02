package container

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	"google.golang.org/protobuf/proto"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// containerd labels and extensions c/container keeps on each container. They
// are the durable state: everything is re-read from containerd after a restart.
const (
	labelWorkload = "kild.workload-id"
	labelHash     = "kild.spec-hash"
	labelCreated  = "kild.created-ms"
	labelStarted  = "kild.started-ms"
	labelOOM      = "kild.oom"
	labelManaged  = "kild.managed-by" // = the component id (b.id()); List only shows these
	labelUser     = "kild.label."     // + the spec's own label keys
	labelRunAs    = "kild.run-as"     // "uid:gid" the process runs as (Workload.user)
	labelImageCmd = "kild.image-cmd"  // the image's entrypoint+cmd, JSON (Workload.image_command)
	labelStart    = "kild.start"      // startLabel (Workload.start)
	labelHangs    = "kild.hangs"      // the process that did not end when it was killed (endWithGPU)
	extSpec       = "kild.spec"
)

// containerd's container id grammar.
var idGrammar = regexp.MustCompile(`^[A-Za-z0-9]+(?:[._-][A-Za-z0-9]+)*$`)

// handleFor is the stable container id for a workload: readable when the
// workload id fits containerd's grammar, a hash otherwise.
func handleFor(workloadID string) string {
	if len(workloadID) <= 58 && idGrammar.MatchString(workloadID) {
		return "k-" + workloadID
	}
	sum := sha256.Sum256([]byte(workloadID))
	return "k-" + hex.EncodeToString(sum[:10])
}

func specHash(s *containerv1.WorkloadSpec) string {
	if r := s.GetResources(); r != nil && r.MemorySwapBytes != nil || len(s.GetEnvDefaults()) > 0 {
		s = proto.CloneOf(s) // swap is changed while it runs (Update), and the other is only advice: neither makes another workload
		s.EnvDefaults = nil
		if s.Resources != nil {
			s.Resources.MemorySwapBytes = nil
		}
	}
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(s)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:12])
}

func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func labelMs(labels map[string]string, k string) int64 {
	n, _ := strconv.ParseInt(labels[k], 10, 64)
	return n
}

// specOf reads the spec stored on a container.
func specOf(info containers.Container) *containerv1.WorkloadSpec {
	s := &containerv1.WorkloadSpec{}
	if ext, ok := info.Extensions[extSpec]; ok && ext != nil {
		_ = proto.Unmarshal(ext.GetValue(), s)
	}
	if s.WorkloadId == "" {
		s.WorkloadId = info.Labels[labelWorkload]
	}
	if s.Labels == nil {
		for k, v := range info.Labels {
			if rest, ok := strings.CutPrefix(k, labelUser); ok {
				if s.Labels == nil {
					s.Labels = map[string]string{}
				}
				s.Labels[rest] = v
			}
		}
	}
	return s
}

// setSpecExtension stores spec on a container record.
func setSpecExtension(c *containers.Container, spec *containerv1.WorkloadSpec) error {
	a, err := typeurl.MarshalAny(spec)
	if err != nil {
		return err
	}
	if c.Extensions == nil {
		c.Extensions = map[string]typeurl.Any{}
	}
	c.Extensions[extSpec] = a
	return nil
}

// describe builds the contract's view of a container from containerd.
func (b *backend) describe(ctx context.Context, c containerd.Container) (*containerv1.Workload, error) {
	info, err := c.Info(ctx, containerd.WithoutRefreshedMetadata)
	if err != nil {
		return nil, err
	}
	paused := ""
	if cp := info.Labels[labelCheckpointed]; cp != "" {
		paused = "paused: saved as checkpoint " + cp + " (Restore resumes it)"
	}
	spec := specOf(info)
	w := &containerv1.Workload{
		Handle: c.ID(), WorkloadId: spec.WorkloadId, Spec: spec,
		CreatedAtMs: labelMs(info.Labels, labelCreated), StartedAtMs: labelMs(info.Labels, labelStarted),
		OomKilled: info.Labels[labelOOM] == "1", State: containerv1.WorkloadState_WORKLOAD_STATE_PENDING, User: info.Labels[labelRunAs],
		ImageCommand: decodeImageCmd(info.Labels[labelImageCmd]), Start: startInfo(info.Labels[labelStart]),
	}
	if w.CreatedAtMs == 0 {
		w.CreatedAtMs = ms(info.CreatedAt)
	}
	task, err := c.Task(ctx, nil)
	switch {
	case errdefs.IsNotFound(err):
		if w.StartedAtMs != 0 {
			w.State, w.Message = containerv1.WorkloadState_WORKLOAD_STATE_EXITED, "the workload's process is gone (the node rebooted or it was removed outside Kild)"
			if paused != "" { // its checkpoint is still there
				w.Message = paused
			}
		}
	case err != nil:
		return nil, err
	default:
		st, err := task.Status(ctx)
		if err != nil {
			return nil, err
		}
		switch st.Status {
		case containerd.Running, containerd.Paused, containerd.Pausing:
			w.State = containerv1.WorkloadState_WORKLOAD_STATE_RUNNING
			if at := labelMs(info.Labels, labelPaused); at != 0 && st.Status == containerd.Paused {
				w.PausedAtMs, w.Wanted = at, b.wanted(c.ID(), task.Pid())
			}
			if w.StartedAtMs == 0 { // launch did not write down yet that it runs, and since when; it publishes once it did
				w.State = containerv1.WorkloadState_WORKLOAD_STATE_STARTING
			}
		case containerd.Created:
			w.State = containerv1.WorkloadState_WORKLOAD_STATE_STARTING
		case containerd.Stopped:
			w.State, w.ExitCode, w.FinishedAtMs = containerv1.WorkloadState_WORKLOAD_STATE_EXITED, int32(st.ExitStatus), ms(st.ExitTime) //nolint:gosec // exit codes fit
			// The exit event, which writes the label, may still be on its way.
			if b.fl.VM != nil && !w.OomKilled {
				end, _ := b.fl.VM.Ended(c.ID())
				w.OomKilled = end.OOM
			}
			if w.OomKilled {
				w.Message = "killed: out of memory (raise the memory limit)"
			}
			if paused != "" {
				w.Message = paused
			}
		default: // its shim did not answer: not known, which is not the same as failed
			w.State, w.Message = containerv1.WorkloadState_WORKLOAD_STATE_UNSPECIFIED, "containerd reports the task in state "+string(st.Status)
		}
	}
	if w.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING && hangs(info.Labels, task) {
		w.State, w.Message = containerv1.WorkloadState_WORKLOAD_STATE_STOPPING, errHangs.Error()
	}
	b.mu.Lock()
	if b.stopping[c.ID()] && w.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
		w.State = containerv1.WorkloadState_WORKLOAD_STATE_STOPPING
	}
	if p := b.probes[c.ID()]; p != nil && w.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
		w.Health = p.current()
	}
	b.mu.Unlock()
	return w, nil
}

// load finds a managed container by handle.
func (b *backend) load(ctx context.Context, cl *containerd.Client, handle string) (containerd.Container, error) {
	c, err := cl.LoadContainer(ctx, handle)
	if err != nil {
		return nil, err
	}
	labels, err := c.Labels(ctx)
	if err != nil {
		return nil, err
	}
	if labels[labelManaged] != b.id() {
		return nil, errdefs.ErrNotFound // someone else's container in our namespace: never touch it
	}
	return c, nil
}

// encodeImageCmd is the label value for an image's own command: "" when it
// has none or it is too long for a label (terminals then fall back).
func encodeImageCmd(cmd []string) string {
	if len(cmd) == 0 {
		return ""
	}
	b, err := json.Marshal(cmd)
	if err != nil || len(b) > 2048 {
		return ""
	}
	return string(b)
}

func decodeImageCmd(v string) []string {
	var cmd []string
	if v != "" {
		_ = json.Unmarshal([]byte(v), &cmd)
	}
	return cmd
}
