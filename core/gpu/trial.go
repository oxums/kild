package gpu

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Trial is the end of the checklist: for each maker a container with a GPU,
// started the way a service gets one. There is one at a time.
type Trial struct {
	mu   sync.Mutex
	busy map[string]*run // by maker
}

type run struct {
	done chan struct{}
	said string
	err  error
}

// Try runs what a maker has for it (Vendor.Try) in a container with a GPU of
// that model. remove takes the container away again.
type Try func(ctx context.Context, v Vendor, model string) (said string, remove func(), err error)

// TrialPrefix begins the id of every checklist's container.
const TrialPrefix = "kild-gpu-check-"

// TrialWorkload is the id of a backend's container for a maker.
func TrialWorkload(v Vendor, backend string) string {
	return TrialPrefix + v.Name + "-" + backend
}

// Test answers "Test connection". try is nil when the backend does not run yet.
func (t *Trial) Test(ctx context.Context, h *Host, try Try) *componentv1.TestConfigResponse {
	if d, ok := ctx.Deadline(); ok { // an answer that comes too late is none at all
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, d.Add(-time.Second))
		defer cancel()
	}
	looked := h.Look(ctx)
	s := &State{Steps: slices.Clone(looked.Steps)}
	if looked.none() == "" {
		t.run(ctx, h, s, try)
	}
	why := s.Why()
	return &componentv1.TestConfigResponse{Ok: why == "", Message: cmp.Or(why, "This machine can give its GPUs to services"), Steps: s.Steps}
}

func (t *Trial) run(ctx context.Context, h *Host, s *State, try Try) {
	const id, name = "gpu-test", "Container with a GPU"
	if try == nil {
		s.Skip(id, name, "Save the settings and test again: this backend has to run before it can start a container")
		return
	}
	list := h.List(ctx)
	runs := map[string]*run{}
	for _, v := range h.Vendors { // all of them at once
		free := func(g *containerv1.Gpu) bool { return g.Vendor == v.Name && g.Healthy && g.Holder == "" }
		i := slices.IndexFunc(list, func(g *containerv1.Gpu) bool { return free(g) && !g.ByName })
		if i < 0 {
			i = slices.IndexFunc(list, free)
		}
		var on *containerv1.Gpu
		if i >= 0 {
			on = list[i]
		}
		runs[v.Name] = t.start(ctx, v, on, try)
	}
	for _, v := range h.Vendors {
		id, name := id+"-"+v.Name, name+" of "+v.Title
		x := runs[v.Name]
		if x == nil {
			if slices.ContainsFunc(list, func(g *containerv1.Gpu) bool { return g.Vendor == v.Name && g.Holder == TrialWorkload(v, h.Backend) }) {
				s.Add(id, name, "", &Problem{What: "the container of an earlier test still has the GPU of " + v.Title + ". One that does not even end when it is killed waits for a card that failed",
					Fix: "Test again in a minute. If this stays, restart the machine", Command: "sudo reboot"})
			} else if slices.ContainsFunc(list, func(g *containerv1.Gpu) bool { return g.Vendor == v.Name && g.Healthy }) {
				s.Skip(id, name, "No GPU of "+v.Title+" is free to try it with")
			}
			continue
		}
		select {
		case <-x.done:
			s.Add(id, name, x.said, x.err)
		case <-ctx.Done():
			s.Add(id, name, "The test container is still on its way: its image may have to be downloaded first. Test again in a minute", nil)
			s.Steps[len(s.Steps)-1].State = "warn"
		}
	}
}

// start is the test that runs for a maker, or a new one on the given card; nil
// when there is neither.
func (t *Trial) start(ctx context.Context, v Vendor, on *containerv1.Gpu, try Try) *run {
	t.mu.Lock()
	defer t.mu.Unlock()
	if x := t.busy[v.Name]; x != nil || on == nil {
		return x
	}
	x := &run{done: make(chan struct{})}
	if t.busy == nil {
		t.busy = map[string]*run{}
	}
	t.busy[v.Name] = x
	go func() { // the image may have to come first, and that takes longer than an answer may
		var remove func()
		x.said, remove, x.err = try(context.WithoutCancel(ctx), v, on.Model)
		failed := x.err != nil
		if failed { // it is said at once: a container that hangs on its card goes late, or never
			close(x.done)
		}
		remove()
		t.mu.Lock()
		delete(t.busy, v.Name)
		t.mu.Unlock()
		if !failed { // and all is well when the card is free again, too
			close(x.done)
		}
	}()
	return x
}

// Ran is how Vendor.Try ended in the test container.
func (h *Host) Ran(v Vendor, code int, out string) error {
	out = strings.TrimSpace(out)
	switch {
	case code == 0:
		return nil
	case v.Own != nil:
		return &Problem{What: fmt.Sprintf("the test container could not open the card (code %d): %s", code, cmp.Or(out, "it said nothing")), Fix: "The kernel's log usually says why", Command: kernelLog}
	case strings.Contains(out, "Insufficient Permissions"):
		return &Problem{What: "the container may not open the GPU's devices (" + out + "). With SELinux, a rule that is off at first allows it",
			Fix: "Turn it on", Command: "sudo setsebool -P container_use_xserver_devices 1"}
	}
	return &Problem{What: fmt.Sprintf("nvidia-smi ended with code %d in the test container: %s", code, cmp.Or(out, "it said nothing")),
		Fix: "The device file may not fit the driver. Write it again", Command: h.renew()}
}

// Explain adds what helps to a runtime's words about a container with a GPU
// that did not start.
func (h *Host) Explain(err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, nodesDir): // crun before 1.4.3 looks for what it binds as the container's root, whom that folder keeps out
		return &Problem{What: "the container's runtime could not give it the card's device: " + msg,
			Fix: "crun can do that for a container with a user namespace from version 1.4.3 on (crun --version), and Ubuntu 22.04 has an older one. Install a newer crun, or set the runtime to runc in the settings of this backend"}
	case strings.Contains(msg, "disallowed driver capabilities"): // gVisor
		return &Problem{What: "the image wants to use the GPU for more than calculating, and gVisor gives no more than that: " + msg,
			Fix: "Give the service the variable NVIDIA_DRIVER_CAPABILITIES with the value compute,utility, or run it on c/container"}
	case strings.Contains(msg, "nvidia-smi") && (strings.Contains(msg, "not found") || strings.Contains(msg, "no such file")):
		return &Problem{What: "the test container has no nvidia-smi that it can run: " + msg,
			Fix: "NVIDIA's programs need glibc, so an Alpine image does not work: choose another one (gpuTestImage). If it is another image, the device file has no nvidia-smi in it. Write it again", Command: h.renew()}
	case strings.Contains(msg, "CDI device"), strings.Contains(msg, "nvidia-cdi-hook"), strings.Contains(msg, "nvidia-ctk"), strings.Contains(msg, "hook"):
		return &Problem{What: "NVIDIA's toolkit could not prepare the container for its GPU: " + msg,
			Fix: "Mostly the device file does not fit the driver any more. Write it again, then deploy again", Command: h.renew()}
	}
	return err
}

// renew is the command that writes the device file in use again.
func (h *Host) renew() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.last == nil || h.last.file == "" {
		return renew("/etc/cdi/nvidia.yaml")
	}
	return renew(h.last.file)
}

var errNoAnswer = &Problem{What: "the GPUs of this machine have not answered yet. With several cards of NVIDIA that can take some seconds",
	Fix: "If this stays, a card that failed hangs its driver. The kernel's log says more", Command: kernelLog}

// Pending reports whether a reason of Support says that nothing is known yet,
// which is neither a yes nor a no.
func Pending(reason string) bool { return strings.Contains(reason, errNoAnswer.What) }
