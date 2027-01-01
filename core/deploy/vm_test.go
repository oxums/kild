package deploy_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// The engine's side of virtual machines (D368): there is one machine per
// resource, and nothing but its owner ever takes it or its disk away.

const gib = 1 << 30

// newVMWorld is newWorld with one virtual machine instead of the service.
func newVMWorld(t *testing.T, image string, settings map[string]any) *world {
	t.Helper()
	w := newWorld(t)
	// The test's components are not in the store that the choice of a backend reads.
	must(t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "deploy.instance.vm", w.inst["c"], ""))
	must(t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "vm.off_confirm", 0, ""))
	for k, v := range settings {
		must(t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, v, ""))
	}
	w.vm(image, 2, 20, nil)
	w.boot(nil)
	return w
}

// vm makes the machine's settings those of the environment's newest revision.
func (w *world) vm(image string, cpus, diskGiB int, more map[string]any) {
	w.t.Helper()
	cfg := map[string]any{"cpuLimit": cpus, "memoryLimit": 1 * gib, "sizeBytes": diskGiB * gib}
	for k, v := range more {
		cfg[k] = v
	}
	spec, _ := json.Marshal(map[string]any{"source": map[string]any{"image": image}, "config": cfg})
	w.revise(&domain.Resource{Kind: domain.KindVM, Name: "box", Hostname: "box", Spec: spec})
}

// revise appends a revision in which the resource is r (nil: deleted).
func (w *world) revise(r *domain.Resource) {
	w.t.Helper()
	doc := domain.NewDocument()
	if r != nil {
		doc.Resources[w.resID] = r
	}
	head, err := w.st.GetRevision(w.ctx, w.env.ID, 0)
	must(w.t, err)
	must(w.t, w.st.Tx(w.ctx, func(tx store.Tx) error {
		_, err := tx.AppendRevision(w.ctx, w.env.ID, head.Number, doc, "")
		return err
	}))
	w.doc = doc
}

// machine is the one machine of the resource (nil: none), and fails when there are more.
func (w *world) machine() *containerv1.Workload {
	w.t.Helper()
	c, err := w.spy.HostComponents.Container(w.inst["c"])
	must(w.t, err)
	res, err := c.List(w.ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{deploy.LabelVM: "1"}}))
	must(w.t, err)
	switch len(res.Msg.Workloads) {
	case 0:
		return nil
	case 1:
		return res.Msg.Workloads[0]
	}
	w.t.Fatalf("%d machines, want one: %v", len(res.Msg.Workloads), res.Msg.Workloads)
	return nil
}

func (w *world) up(title string) *domain.Deployment {
	w.t.Helper()
	return w.waitState(w.deploy(title).ID, domain.DeployActive, 15*time.Second)
}

func (w *world) eventually(what string, ok func() bool) {
	w.t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	w.t.Fatalf("never: %s (machine %v)", what, w.machine())
}

// looked waits until the engine has looked at its machines n more times, and so
// has done what it does about what it saw before the last one. Without a running
// machine it only looks every vm.sweep_interval.
func (w *world) looked(n int64) {
	w.t.Helper()
	from := w.spy.vmLists.Load()
	w.eventually("the engine looks at its machines", func() bool { return w.spy.vmLists.Load() >= from+n })
}

// TestVmRollbackKeepsDisk: redeploys, other sizes and a rollback all change the
// same machine; its disk stays, also at a size the older settings do not have.
func TestVmRollbackKeepsDisk(t *testing.T) {
	t.Parallel()
	w := newVMWorld(t, "debian/13/cloud", nil)
	v1 := w.up("v1")
	first := w.machine()
	info, err := w.engine().SnapshotVM(w.ctx, w.env.ID, w.resID, "before-1")
	must(t, err)
	if !info.Clean {
		t.Error("a machine with its guest agent gave a snapshot that is not clean")
	}
	w.vm("debian/13/cloud", 4, 30, nil)
	v2 := w.up("v2")
	w.waitState(v1.ID, domain.DeployRemoved, 10*time.Second)
	if m := w.machine(); m.Handle != first.Handle || m.Vm.DiskBytes != 30*gib || m.Spec.Resources.CpuMillis != 4000 {
		t.Fatalf("after v2: %s, disk %d, %d mCPU; want %s, 30 GiB, 4000", m.Handle, m.Vm.DiskBytes, m.Spec.Resources.CpuMillis, first.Handle)
	}
	var rb *domain.Deployment
	must(t, w.st.Tx(w.ctx, func(tx store.Tx) (err error) {
		rb, err = w.engine().Rollback(w.ctx, tx, v1, "Rollback to v1")
		return err
	}))
	w.waitState(rb.ID, domain.DeployActive, 15*time.Second)
	w.waitState(v2.ID, domain.DeployRemoved, 10*time.Second)
	m := w.machine()
	if m.Handle != first.Handle || m.Vm.DiskBytes != 30*gib || m.Spec.Resources.CpuMillis != 2000 {
		t.Fatalf("after the rollback: %s, disk %d, %d mCPU; want %s, still 30 GiB, 2000", m.Handle, m.Vm.DiskBytes, m.Spec.Resources.CpuMillis, first.Handle)
	}
	if len(m.Vm.Snapshots) != 1 || m.Vm.Snapshots[0].Name != "before-1" {
		t.Errorf("snapshots %v, want before-1 kept", m.Vm.Snapshots)
	}
	must(t, w.engine().RestoreVM(w.ctx, w.env.ID, w.resID, "before-1", nil))
	w.eventually("it runs again after the restore", func() bool { return w.machine().State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING })
}

// TestVmSurvivesCrashes: a server that dies in the middle of a deployment
// leaves one machine with its disk, whatever the step.
func TestVmSurvivesCrashes(t *testing.T) {
	for _, step := range []string{"deploying", "deploying.applied", "draining"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			w := newVMWorld(t, "debian/13/cloud", nil)
			w.up("v1")
			first := w.machine().Handle
			w.kill()
			died := make(chan struct{})
			w.boot(func(_ context.Context, s, _ string) error {
				if s != step {
					return nil
				}
				select {
				case <-died:
				default:
					close(died)
				}
				return errKilled
			})
			w.vm("debian/13/cloud", 3, 20, nil)
			v2 := w.deploy("v2")
			<-died
			w.kill()
			w.boot(nil)
			w.waitState(v2.ID, domain.DeployActive, 15*time.Second)
			if m := w.machine(); m.Handle != first || m.Spec.Resources.CpuMillis != 3000 {
				t.Fatalf("%s with %d mCPU, want %s with 3000", m.Handle, m.Spec.Resources.CpuMillis, first)
			}
		})
	}
}

// TestVmNeverStartsEmpty: a machine that ran and is gone is never made anew.
func TestVmNeverStartsEmpty(t *testing.T) {
	t.Parallel()
	w := newVMWorld(t, "debian/13/cloud", nil)
	v1 := w.up("v1")
	c, err := w.spy.HostComponents.Container(w.inst["c"])
	must(t, err)
	_, err = c.Delete(w.ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: w.machine().Handle}))
	must(t, err)
	if d := w.waitState(v1.ID, domain.DeployCrashed, 15*time.Second); !strings.Contains(d.Message, "never starts an empty one") {
		t.Errorf("message %q", d.Message)
	}
	d := w.waitState(w.deploy("v2").ID, domain.DeployFailed, 15*time.Second)
	if !strings.Contains(d.Message, "ran before") || w.machine() != nil {
		t.Errorf("message %q, machine %v; want a refusal and none", d.Message, w.machine())
	}
}

// TestVmStopTimeout: a system that ignores the shutdown runs on, and says so; only force cuts its power.
func TestVmStopTimeout(t *testing.T) {
	t.Parallel()
	const image = "fake/ignores-stop"
	w := newVMWorld(t, image, map[string]any{"vm.sweep_interval": 1000})
	v1 := w.up("v1")
	running := func() {
		t.Helper()
		d, err := w.st.GetDeployment(w.ctx, v1.ID)
		must(t, err)
		if m := w.machine(); m.State != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING || m.Spec.Resources.CpuMillis != 2000 || d.State != domain.DeployActive {
			t.Fatalf("machine %s with %d mCPU, deployment %s; want it to run on unchanged", m.State, m.Spec.Resources.CpuMillis, d.State)
		}
	}
	if _, err := w.engine().StopVM(w.ctx, w.env.ID, w.resID, "Ada", false, nil); !errors.Is(err, deploy.ErrVMIgnored) {
		t.Fatalf("stop: %v, want ErrVMIgnored", err)
	}
	running()
	if err := w.engine().RestartVM(w.ctx, v1, false, nil); !errors.Is(err, deploy.ErrVMIgnored) {
		t.Fatalf("restart: %v, want ErrVMIgnored", err)
	}
	running()
	w.vm(image, 4, 20, nil) // new processors need a restart
	if d := w.waitState(w.deploy("v2").ID, domain.DeployFailed, 15*time.Second); !strings.Contains(d.Message, "did not shut down") {
		t.Errorf("message %q", d.Message)
	}
	running()
	d, err := w.engine().StopVM(w.ctx, w.env.ID, w.resID, "Ada", true, nil)
	must(t, err)
	if m := w.machine(); d.State != domain.DeployPaused || d.Message != "Stopped by Ada" || m.State != containerv1.WorkloadState_WORKLOAD_STATE_EXITED {
		t.Fatalf("forced: deployment %s %q, machine %s", d.State, d.Message, m.State)
	}
	w.looked(2)
	if m := w.machine(); m.State != containerv1.WorkloadState_WORKLOAD_STATE_EXITED {
		t.Fatalf("a stopped machine was started again: %s", m.State)
	}
	_, err = w.engine().ResumeResource(w.ctx, w.env.ID, w.resID, nil)
	must(t, err)
	running()
}

// TestVmShutdownFromInside: `poweroff` inside is a stop like any other, not a crash.
func TestVmShutdownFromInside(t *testing.T) {
	t.Parallel()
	w := newVMWorld(t, "fake/shuts-down", nil)
	d := w.waitState(w.deploy("v1").ID, domain.DeployPaused, 15*time.Second)
	if !strings.HasPrefix(d.Message, "Shut down from inside") {
		t.Errorf("message %q", d.Message)
	}
	w.vm("fake/shuts-down", 4, 20, nil) // a deployment meanwhile does not turn it on
	d = w.waitState(w.deploy("v2").ID, domain.DeployPaused, 15*time.Second)
	if m := w.machine(); !strings.HasPrefix(d.Message, "The machine is off") || m.State != containerv1.WorkloadState_WORKLOAD_STATE_EXITED {
		t.Errorf("a deployment of a machine that is off: %q, machine %s", d.Message, m.State)
	}
	_, err := w.engine().ResumeResource(w.ctx, w.env.ID, w.resID, nil)
	must(t, err)
	w.waitState(d.ID, domain.DeployActive, 10*time.Second)
	if m := w.machine(); m.Spec.Resources.CpuMillis != 4000 {
		t.Errorf("it was started with %d mCPU, want the new 4000", m.Spec.Resources.CpuMillis)
	}
	feed, err := activity.List(w.ctx, w.st, w.proj.ID, "", 0, 100)
	must(t, err)
	var said []string
	for _, it := range feed {
		if it.Kind == activity.DeployPaused || it.Kind == activity.DeployResumed {
			said = append(said, it.Text)
		}
	}
	if got := strings.Join(said, ", "); got != "Started box, box is off, box is off" {
		t.Errorf("the activity feed says, newest first: %s", got)
	}
}

// TestVmProcessDies: one that goes off by itself is started again, but not for ever.
func TestVmProcessDies(t *testing.T) {
	t.Parallel()
	w := newVMWorld(t, "debian/13/cloud", map[string]any{"vm.max_restarts": 2})
	d := w.up("v1")
	first := w.machine().Handle
	c, err := w.spy.HostComponents.Container(w.inst["c"])
	must(t, err)
	for range 3 { // started again twice, then left off
		w.eventually("it runs", func() bool { return w.machine().State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING })
		_, err := c.Signal(w.ctx, connect.NewRequest(&containerv1.SignalRequest{Handle: first, Signal: "KILL"}))
		must(t, err)
		w.eventually("it went off", func() bool { return w.machine().State != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING })
	}
	if d = w.waitState(d.ID, domain.DeployCrashed, 15*time.Second); !strings.Contains(d.Message, "2 times in a row") {
		t.Errorf("message %q", d.Message)
	}
	if m := w.machine(); m == nil || m.Handle != first {
		t.Fatalf("machine %v, want %s kept", m, first)
	}
}

// TestVmDeleteGrace: a deleted machine is shut down and kept for vm.delete_grace. Taking the deletion back brings the same one back.
func TestVmDeleteGrace(t *testing.T) {
	t.Parallel()
	w := newVMWorld(t, "debian/13/cloud", map[string]any{"vm.sweep_interval": 1000})
	v1 := w.up("v1")
	first := w.machine().Handle
	gone := func() {
		w.revise(nil)
		must(t, w.st.Tx(w.ctx, func(tx store.Tx) error { return w.engine().Teardown(w.ctx, tx, w.env.ID, w.resID) }))
		w.eventually("it is off and marked as given up", func() bool {
			m := w.machine()
			return m == nil || m.State == containerv1.WorkloadState_WORKLOAD_STATE_EXITED && m.Vm.RetiredAtMs > 0
		})
	}
	gone()
	w.waitState(v1.ID, domain.DeployRemoved, 10*time.Second)
	w.looked(2)
	if m := w.machine(); m == nil || m.Handle != first {
		t.Fatalf("machine %v, want %s kept for the grace", m, first)
	}
	w.vm("debian/13/cloud", 2, 20, nil)
	w.up("v2")
	if m := w.machine(); m.Handle != first || m.Vm.RetiredAtMs != 0 {
		t.Fatalf("machine %s (given up at %d), want %s in use", m.Handle, m.Vm.RetiredAtMs, first)
	}
	must(t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "vm.delete_grace", 0, ""))
	gone()
	w.eventually("it is deleted after the grace", func() bool { return w.machine() == nil })
}

// TestVmKeepsItsSystem: another image is refused, and the machine runs on.
func TestVmKeepsItsSystem(t *testing.T) {
	t.Parallel()
	w := newVMWorld(t, "debian/13/cloud", nil)
	w.up("v1")
	first := w.machine()
	w.vm("alpine/3.23/cloud", 2, 20, nil)
	d := w.waitState(w.deploy("v2").ID, domain.DeployFailed, 15*time.Second)
	if want := fmt.Sprintf("made from %s and cannot become %s", "debian/13/cloud", "alpine/3.23/cloud"); !strings.Contains(d.Message, want) {
		t.Errorf("message %q, want %q", d.Message, want)
	}
	if m := w.machine(); m.Handle != first.Handle || m.Vm.Image != "debian/13/cloud" || m.State != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
		t.Fatalf("machine %v", m)
	}
}

// A sleeping environment leaves its machines on, and says so when asked for one.
// Nor does a host that is short of memory ask one, which would keep it from everything else.
func TestVmDoesNotSleep(t *testing.T) {
	w := newVMWorld(t, "debian/13/cloud", map[string]any{"memory.priority.default": "low"})
	w.up("first")
	if order, err := w.eng.PressureOrder(w.ctx, ""); err != nil || len(order) != 0 {
		t.Errorf("short of memory: %v %v", order, err)
	}
	if _, err := w.eng.SleepResource(w.ctx, w.env.ID, w.resID); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("sleep: %v", err)
	}
	if m := w.machine(); m.GetState() != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
		t.Fatalf("the machine is %v", m.GetState())
	}
}

// A machine is on the deployment that runs, however many newer ones failed.
func TestVmBehindManyFailures(t *testing.T) {
	t.Parallel()
	w := newVMWorld(t, "debian/13/cloud", nil)
	v1 := w.up("v1")
	w.vm("alpine/3.23/cloud", 2, 20, nil) // refused: it keeps its system
	for range 21 {
		w.waitState(w.deploy("v2").ID, domain.DeployFailed, 15*time.Second)
	}
	d, err := w.engine().VMDeployment(w.ctx, w.env.ID, w.resID)
	must(t, err)
	if d == nil || d.ID != v1.ID {
		t.Fatalf("it is said to be on %+v, want %s", d, v1.ID)
	}
	_, err = w.engine().StopVM(w.ctx, w.env.ID, w.resID, "Ada", false, nil)
	must(t, err)
}

// A setting that names what runs containers is refused at once, and not by a container backend that misses an image.
func TestVmOnAnotherBackend(t *testing.T) {
	t.Parallel()
	w := newVMWorld(t, "debian/13/cloud", map[string]any{"deploy.instance.vm": "agent:container"})
	err := w.st.Tx(w.ctx, func(tx store.Tx) error {
		_, err := w.engine().Create(w.ctx, tx, deploy.Request{Project: w.proj, Env: w.env, Doc: w.doc, Revision: 1, Resource: w.resID, Title: "v1"})
		return err
	})
	if !errors.Is(err, store.ErrInvalid) || !strings.Contains(err.Error(), "deploy.instance.vm names agent:container") || !strings.Contains(err.Error(), "only c/kvm does") {
		t.Errorf("%v", err)
	}
}

// Force off does not wait for a restart that waits for the machine to shut down.
func TestVmForceOffWhileBusy(t *testing.T) {
	t.Parallel()
	w := newVMWorld(t, "fake/ignores-stop", nil)
	d := w.up("v1")
	l := w.engine().SleepLock(d.ID)
	l.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := w.engine().StopVM(w.ctx, w.env.ID, w.resID, "Ada", true, nil)
		done <- err
	}()
	w.eventually("its power is cut", func() bool { return w.machine().State == containerv1.WorkloadState_WORKLOAD_STATE_EXITED })
	l.Unlock()
	must(t, <-done)
	w.waitState(d.ID, domain.DeployPaused, 10*time.Second)
}

// other makes a machine that the environment does not have, as a backup or another Kild would.
func (w *world) other(resID string, labels map[string]string) {
	w.t.Helper()
	c, err := w.spy.HostComponents.Container(w.inst["c"])
	must(w.t, err)
	lb := map[string]string{deploy.LabelVM: "1", deploy.LabelResource: resID, deploy.LabelEnvironment: w.env.ID}
	for k, v := range labels {
		lb[k] = v
	}
	_, err = c.Apply(w.ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: &containerv1.WorkloadSpec{WorkloadId: deploy.VMWorkload(resID), Labels: lb,
		Vm: &containerv1.VmSpec{Image: "debian/13/cloud", DiskBytes: 1 << 30}}}))
	must(w.t, err)
}

// refuseVMs has the backend refuse every Apply (nil: it takes them again).
func (w *world) refuseVMs(err error) {
	w.spy.mu.Lock()
	defer w.spy.mu.Unlock()
	w.spy.onApply = nil
	if err != nil {
		w.spy.onApply = func() error { return err }
	}
}

// TestVmUnknownIsLeftAlone: only machines that this database had are deleted.
// One that it never had may be another installation's, or from after the backup
// it was restored from.
func TestVmUnknownIsLeftAlone(t *testing.T) {
	t.Parallel()
	w := newVMWorld(t, "debian/13/cloud", map[string]any{"vm.sweep_interval": 1000, "vm.delete_grace": 0})
	w.other("res_strange", nil)
	w.looked(3)
	if m := w.machine(); m == nil || m.State != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING || m.Vm.RetiredAtMs != 0 {
		t.Fatalf("%v", m)
	}
	must(t, w.st.PutRecord(w.ctx, &store.Record{Kind: "vm.machine", ID: "res_strange", Data: json.RawMessage(`{}`)}))
	w.eventually("the same one, once it is known, is deleted", func() bool { return w.machine() == nil })
}

// TestVmRestoredWaitsForItsChangeset: a machine from a backup stays for as long
// as the change that adds it can still be deployed, and goes when that is discarded.
func TestVmRestoredWaitsForItsChangeset(t *testing.T) {
	t.Parallel()
	w := newVMWorld(t, "debian/13/cloud", map[string]any{"vm.sweep_interval": 1000, "vm.delete_grace": 0})
	cs, err := w.st.OpenChangeset(w.ctx, w.env.ID, "")
	must(t, err)
	r := &store.Restore{ID: domain.NewID("rst"), Purpose: "restore", BackupID: "bkp_1", TargetEnvironmentID: w.env.ID, TargetResourceID: w.resID, State: store.RestoreReady}
	must(t, w.st.CreateRestore(w.ctx, r))
	w.other("res_restored", map[string]string{"kild.backup": r.ID})
	kept := func(when string) {
		t.Helper()
		w.looked(3)
		if m := w.machine(); m == nil || m.Vm.RetiredAtMs != 0 {
			t.Fatalf("%s: %v", when, m)
		}
	}
	kept("not added yet")
	r.State, r.ChangesetID = store.RestoreSwapped, cs.ID
	must(t, w.st.UpdateRestore(w.ctx, r))
	kept("in a draft")
	must(t, w.st.DiscardChangeset(w.ctx, cs.ID))
	w.eventually("it is given up", func() bool { return w.machine().Vm.RetiredAtMs > 0 })
}

// TestVmStartAfterItVanished: Start and Restart do not make an empty machine either.
func TestVmStartAfterItVanished(t *testing.T) {
	t.Parallel()
	w := newVMWorld(t, "debian/13/cloud", map[string]any{"vm.sweep_interval": 1000})
	d := w.up("v1")
	_, err := w.engine().StopVM(w.ctx, w.env.ID, w.resID, "Ada", false, nil)
	must(t, err)
	c, err := w.spy.HostComponents.Container(w.inst["c"])
	must(t, err)
	_, err = c.Delete(w.ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: w.machine().Handle}))
	must(t, err)
	if _, err := w.engine().ResumeResource(w.ctx, w.env.ID, w.resID, nil); err == nil {
		t.Error("started")
	}
	w.looked(2)
	if m := w.machine(); m != nil {
		t.Fatalf("an empty machine was made in its place for %s: %v", d.ID, m)
	}
}

// TestVmStorageFull: a deployment whose machine finds no room fails at once, with the reason.
func TestVmStorageFull(t *testing.T) {
	t.Parallel()
	w := newVMWorld(t, "debian/13/cloud", nil)
	w.refuseVMs(connect.NewError(connect.CodeResourceExhausted, errors.New("incus' storage is full")))
	if d := w.waitState(w.deploy("v1").ID, domain.DeployFailed, 15*time.Second); !strings.Contains(d.Message, "storage is full") {
		t.Errorf("message %q", d.Message)
	}
}

// TestVmRebootIsNoCrash: one that is off for less than vm.off_confirm is not started by Kild.
func TestVmRebootIsNoCrash(t *testing.T) {
	t.Parallel()
	w := newVMWorld(t, "debian/13/cloud", map[string]any{"vm.off_confirm": 60_000})
	d := w.up("v1")
	c, err := w.spy.HostComponents.Container(w.inst["c"])
	must(t, err)
	_, err = c.Signal(w.ctx, connect.NewRequest(&containerv1.SignalRequest{Handle: w.machine().Handle, Signal: "KILL"}))
	must(t, err)
	w.eventually("it is off", func() bool { return w.machine().State != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING })
	w.looked(3)
	d, err = w.st.GetDeployment(w.ctx, d.ID)
	must(t, err)
	if m := w.machine(); d.State != domain.DeployActive || d.Attempt != 0 || m.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
		t.Errorf("deployment %s, attempt %d, machine %s", d.State, d.Attempt, m.State)
	}
}

// TestVmRefusedStartIsTriedAgain: after a restart of the server the storage may
// come later than Kild. That is one attempt, and not the end.
func TestVmRefusedStartIsTriedAgain(t *testing.T) {
	t.Parallel()
	w := newVMWorld(t, "debian/13/cloud", nil)
	d := w.up("v1")
	c, err := w.spy.HostComponents.Container(w.inst["c"])
	must(t, err)
	w.refuseVMs(connect.NewError(connect.CodeFailedPrecondition, errors.New("the storage pool is not there yet")))
	_, err = c.Signal(w.ctx, connect.NewRequest(&containerv1.SignalRequest{Handle: w.machine().Handle, Signal: "KILL"}))
	must(t, err)
	w.eventually("the first attempt is noted", func() bool {
		d, err = w.st.GetDeployment(w.ctx, d.ID)
		return err == nil && d.Attempt > 0 && strings.Contains(d.Message, "not there yet")
	})
	w.refuseVMs(nil)
	w.eventually("it runs", func() bool { return w.machine().State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING })
	if d, err = w.st.GetDeployment(w.ctx, d.ID); err != nil || d.State != domain.DeployActive {
		t.Errorf("%v, %v", d, err)
	}
}

// TestVmDeletionTakenBack: the next deletion counts from its own day, also when
// the machine was not deployed in between.
func TestVmDeletionTakenBack(t *testing.T) {
	t.Parallel()
	w := newVMWorld(t, "debian/13/cloud", map[string]any{"vm.sweep_interval": 1000})
	w.up("v1")
	w.revise(nil)
	must(t, w.st.Tx(w.ctx, func(tx store.Tx) error { return w.engine().Teardown(w.ctx, tx, w.env.ID, w.resID) }))
	w.eventually("given up", func() bool { return w.machine().Vm.RetiredAtMs > 0 })
	// A deployment that waits, as for an approval, does not have it yet.
	must(t, w.st.CreateDeployment(w.ctx, &domain.Deployment{EnvironmentID: w.env.ID, ResourceID: w.resID, State: domain.DeployWaiting}))
	w.vm("debian/13/cloud", 2, 20, nil)
	w.eventually("wanted again", func() bool { return w.machine().Vm.RetiredAtMs == 0 })
	if m := w.machine(); m.State != containerv1.WorkloadState_WORKLOAD_STATE_EXITED {
		t.Errorf("%v", m)
	}
}

// A changed Internet access policy reaches a machine that runs, and does not restart it.
// Not parallel: deploy.EgressPolicy is one for the process.
func TestVmGetsChangedEgress(t *testing.T) {
	var allow atomic.Value
	allow.Store("203.0.113.0/24")
	old := deploy.EgressPolicy
	t.Cleanup(func() { deploy.EgressPolicy = old }) // after the engine has stopped: newWorld's cleanup comes first
	deploy.EgressPolicy = func(context.Context, string, string, *domain.Resource) (*networkv1.EgressPolicy, error) {
		return &networkv1.EgressPolicy{Allowlist: true, AllowCidrs: []string{allow.Load().(string)}}, nil
	}
	w := newVMWorld(t, "debian/13/cloud", nil)
	w.up("first")
	started := w.machine().GetStartedAtMs()
	allow.Store("198.51.100.0/24")
	w.eng.EgressChanged()
	nc, err := w.spy.Network(w.inst["net"])
	must(t, err)
	w.eventually("the machine has the new policy", func() bool {
		res, err := nc.ListAttachments(w.ctx, connect.NewRequest(&networkv1.ListAttachmentsRequest{}))
		must(t, err)
		return len(res.Msg.Attachments) == 1 && res.Msg.Attachments[0].WorkloadId == deploy.VMWorkload(w.resID) &&
			slices.Equal(res.Msg.Attachments[0].GetEgress().GetAllowCidrs(), []string{"198.51.100.0/24"})
	})
	if now := w.machine().GetStartedAtMs(); now != started {
		t.Fatalf("the machine was restarted: %v, then %v", started, now)
	}
}
