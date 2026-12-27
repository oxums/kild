package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/dustin/go-humanize"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/logmark"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// Virtual machines (P4, D368). A "vm" resource has one machine for as long as
// it exists: its disk is the user's data. So where a service's deployment makes
// new containers next to the old ones, a machine's deployment changes the one
// machine in place, and nothing here deletes it but sweepVMs, once its resource
// has been gone for vm.delete_grace. In particular:
//
//   - Its workload is named after the resource, not the deployment, and carries
//     LabelVM instead of LabelManaged: no orphan sweep ever sees it.
//   - A deployment that failed, was replaced or crashed leaves it alone.
//   - A deployment of a machine that ran before never makes a new, empty one
//     (VmSpec.must_exist).
//
// Stopping a machine is pausing its deployment (pause.go), so routes, the
// canvas and a server restart treat it as they treat a paused service.

// LabelVM is "1" on a virtual machine's workload.
const LabelVM = "kild.vm"

// ComponentVM is the component that runs virtual machines; no other kind runs on it.
const ComponentVM = "c/kvm"

// vmInstance is the name c/kvm gets on an agent (one per machine: it is the machine's Incus).
const vmInstance = "kvm"

var (
	setVMInstance = config.NewString("deploy.instance.vm", "",
		config.Desc("Default for virtual machines", "Component instance id new virtual machines are made on when the resource binds none. Empty: the c/kvm this server or its agent runs. "+
			"A machine that exists stays where it was made."),
		config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment), config.IsAdvanced(), config.WidgetOf("instance:"+KindContainer))
	setVMDeleteGrace = config.NewDuration("vm.delete_grace", 7*24*time.Hour, config.GroupOf("Virtual machines"),
		config.Desc("Keep deleted machines for", "A virtual machine whose resource was deleted is shut down at once and its disk is deleted after this long. Until then, taking the deletion back (History → Revert) brings it back with its data."),
		config.UnitOf("ms"), config.Range(0, 365*24*3_600_000))
	setVMRestarts = config.NewInt("vm.max_restarts", 10, config.GroupOf("Virtual machines"),
		config.Desc("Start a machine again at most", "A running virtual machine that goes off without being shut down (its process ended) is started again this many times in a row, with growing pauses (deploy.restart.backoff.base). After that it is marked crashed."),
		config.Range(0, 1000), scoped)
	setVMSweep = config.NewDuration("vm.sweep_interval", time.Minute, config.GroupOf("Virtual machines"),
		config.Desc("Look for deleted machines every", "How often Kild looks for virtual machines whose resource is gone, to shut them down, and to delete them once vm.delete_grace has passed."),
		config.UnitOf("ms"), config.Range(1000, 24*3_600_000), config.IsAdvanced())
	setVMAnswer = config.NewDuration("vm.answer_timeout", 20*time.Second, config.GroupOf("Virtual machines"),
		config.Desc("Wait for an answer about the machines", "How long Kild waits when it asks what runs the virtual machines how they are. After that nothing is known about them: their pages say so, and nothing is started, stopped or deleted."),
		config.UnitOf("ms"), config.Range(1000, 600_000), config.IsAdvanced())
	setVMParallel = config.NewInt("vm.start_together", 4, config.GroupOf("Virtual machines"),
		config.Desc("Start machines together", "How many virtual machines Kild starts at the same time after a restart of the server. The others wait for one of these to be done."),
		config.Range(1, 1000), config.IsAdvanced())
	setVMOffConfirm = config.NewDuration("vm.off_confirm", 5*time.Second, config.GroupOf("Virtual machines"),
		config.Desc("A machine is off after", "How long a virtual machine that nobody shut down has to be off before Kild starts it again. One that restarts from inside is off for a moment too."),
		config.UnitOf("ms"), config.Range(0, 3_600_000), config.IsAdvanced())
	setVMWork = config.NewDuration("vm.work_timeout", 10*time.Minute, config.GroupOf("Virtual machines"),
		config.Desc("Give up on a machine after", "How long Kild waits when it starts, shuts down or deletes one virtual machine by itself. After that it tries again. The other machines never wait for it."),
		config.UnitOf("ms"), config.Range(1000, 24*3_600_000), config.IsAdvanced())
)

// stepVMStart marks a running deployment whose machine is off only for a
// moment: Kild shut it down to start it again, and does that also when this
// server ended in between.
const stepVMStart = "vm-start"

// recordVM is the record of a machine that this database had: only those are
// ever shut down and deleted for a resource that is not there. A machine that
// it never had belongs to another Kild, or to a newer copy of this database.
const recordVM = "vm.machine"

// labelBackup is a machine that was made from a backup and not deployed yet (core/backup.LabelBackup).
const labelBackup = "kild.backup"

// ErrVMIgnored: the system inside did not shut down when it was asked. It runs on.
var ErrVMIgnored = errors.New("the machine did not shut down")

// VMWorkload is the workload id of a vm resource's machine.
func VMWorkload(resID string) string { return resID + "-vm" }

// VMResource is the other way round; ok is false for any other workload.
func VMResource(workload string) (resID string, ok bool) { return strings.CutSuffix(workload, "-vm") }

func isVM(snap *Snapshot) bool {
	return snap != nil && snap.Resource != nil && snap.Resource.Kind == domain.KindVM
}

// replicaID is a replica's workload; a machine's is the same for all its deployments.
func replicaID(d *domain.Deployment, snap *Snapshot, i int) string {
	if isVM(snap) {
		return VMWorkload(d.ResourceID)
	}
	return workloadID(d.ID, i)
}

// pickVM finds what runs r's machine: its binding, deploy.instance.vm, the
// server's own c/kvm, the agent's, or the fake backend where that is all there is.
func (e *Engine) pickVM(ctx context.Context, chain config.Chain, r *domain.Resource) (string, string, error) {
	list, err := e.comps.Instances(ctx, KindContainer)
	if err != nil {
		return "", "", err
	}
	if id := r.Bindings[aspects[KindContainer]]; id != "" {
		return id, FromResource, runsVMs(list, id, "the machine's binding (bindings."+aspects[KindContainer]+")")
	}
	if id := setVMInstance.Get(e.cfg, chain); id != "" {
		return id, FromSetting, runsVMs(list, id, "the setting deploy.instance.vm")
	}
	agent, fake := false, ""
	for _, ci := range list {
		switch {
		case OnAgent(ci.ID):
			agent = true
		case !ci.Enabled:
		case ci.Component == ComponentVM:
			return ci.ID, FromOnly, nil
		case ci.Component == "c/fake":
			fake = ci.ID
		}
	}
	if agent {
		return AgentID("", vmInstance), FromOnly, nil
	}
	return fake, FromOnly, nil
}

// runsVMs refuses a backend that is known to run something else. One that is
// not in the list was deleted or is away, and what asks it says so.
func runsVMs(list []*domain.ComponentInstance, id, by string) error {
	_, name, agent := ParseAgentID(id)
	if agent && name != vmInstance || slices.ContainsFunc(list, func(ci *domain.ComponentInstance) bool {
		return ci.ID == id && ci.Component != ComponentVM && ci.Component != "c/fake"
	}) {
		return fmt.Errorf("%w: %s names %s, which runs no virtual machines; only c/kvm does. Clear it, and Kild takes the c/kvm of this server", store.ErrInvalid, by, id)
	}
	return nil
}

// NoVMs explains a machine that nothing here can run.
const NoVMs = "Nothing on this server runs virtual machines yet. Kild uses Incus for them, which an admin installs. " +
	"Add it in Settings → Components → Add → Virtual machines, which lists what this server needs with the exact commands, then deploy again."

// vmClient reaches the backend of a machine's deployment.
func (e *Engine) vmClient(snap *Snapshot) (containerv1connect.ContainerServiceClient, error) {
	id := snap.Bindings[KindContainer]
	if id == "" {
		return nil, connect.NewError(connect.CodeNotFound, errors.New(NoVMs)) //nolint:staticcheck // shown to people as it is
	}
	return e.comps.Container(id)
}

func findVM(ctx context.Context, c containerv1connect.ContainerServiceClient, resID string) (*containerv1.Workload, error) {
	res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelVM: "1", LabelResource: resID}}))
	if err != nil {
		return nil, err
	}
	for _, w := range res.Msg.Workloads {
		if w.WorkloadId == VMWorkload(resID) {
			return w, nil
		}
	}
	return nil, nil
}

// VM is a resource's machine as its backend sees it, for the deployment it is
// on; the workload is nil when the backend has none.
func (e *Engine) VM(ctx context.Context, d *domain.Deployment) (*containerv1.Workload, containerv1connect.ContainerServiceClient, error) {
	snap := ReadSnapshot(d)
	c, err := e.vmClient(&snap)
	if err != nil {
		return nil, nil, err
	}
	w, err := findVM(ctx, c, d.ResourceID)
	return w, c, err
}

// VMBackend reaches the backend that a machine of r is made on, before it has a deployment.
func (e *Engine) VMBackend(ctx context.Context, env *domain.Environment, r *domain.Resource) (containerv1connect.ContainerServiceClient, string, error) {
	id, _, err := e.pickVM(ctx, e.chain(env.ProjectID, env.ID), r)
	if err != nil {
		return nil, "", err
	}
	if id == "" {
		return nil, "", connect.NewError(connect.CodeNotFound, errors.New(NoVMs)) //nolint:staticcheck // shown to people as it is
	}
	c, err := e.comps.Container(id)
	return c, id, err
}

// VMRan reports whether a deployment of the machine was ever live: from then on
// its system and its disk are the user's.
func (e *Engine) VMRan(ctx context.Context, ops store.Ops, envID, resID, except string) (bool, error) {
	list, err := ops.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID,
		States: []domain.DeploymentState{domain.DeployActive, domain.DeployPaused, domain.DeployDraining, domain.DeployRemoved, domain.DeployCrashed}}, store.Page{Limit: 200})
	if err != nil {
		return false, err
	}
	for _, d := range list.Items {
		if d.ID != except && d.Step != stepUnstarted {
			return true, nil
		}
	}
	return false, nil
}

// VMLost reports whether a deleted machine's disk is deleted too, so that
// taking the deletion back does not bring its data back.
func (e *Engine) VMLost(ctx context.Context, ops store.Ops, envID, resID string) (bool, error) {
	if _, err := ops.GetRecord(ctx, recordVM, resID); !errors.Is(err, store.ErrNotFound) {
		return false, err
	}
	return e.VMRan(ctx, ops, envID, resID, "")
}

// vmSpec is what the backend is told. disk 0: leave it.
func (e *Engine) vmSpec(d *domain.Deployment, snap *Snapshot, disk uint64, exists bool, net *containerv1.NetworkJoin) *containerv1.WorkloadSpec {
	cfg := specOf(snap.Resource).Config
	return &containerv1.WorkloadSpec{
		WorkloadId: VMWorkload(d.ResourceID),
		Resources:  &containerv1.Resources{CpuMillis: uint32(cfg.CPULimit * 1000), MemoryBytes: uint64(max(cfg.MemoryLimit, 0))},
		Labels: map[string]string{LabelVM: "1", LabelProject: snap.ProjectID, LabelEnvironment: d.EnvironmentID, LabelResource: d.ResourceID,
			LabelDeployment: d.ID, LabelReplica: "0"},
		Network:      net,
		RuntimeHints: crashHints(cfg),
		Vm:           &containerv1.VmSpec{Image: snap.Image, DiskBytes: disk, CloudInit: cfg.CloudInit, SshKeys: cfg.SSHKeys, StaticAddress: cfg.StaticAddress, MustExist: exists},
	}
}

// startVM gives the machine the deployment's settings and starts it. msg: why
// it cannot (the caller fails the deployment); the machine is then as before.
func (e *Engine) startVM(ctx context.Context, d *domain.Deployment, snap *Snapshot) (msg string, err error) {
	c, err := e.vmClient(snap)
	if err != nil {
		return connectMsg(err), nil
	}
	var cur *containerv1.Workload
	err = retryUnavailable(ctx, e.retry(snap), func() error { cur, err = findVM(ctx, c, d.ResourceID); return err })
	switch connect.CodeOf(err) {
	case connect.CodeNotFound, connect.CodeUnimplemented: // the agent runs no c/kvm
		return NoVMs, nil
	case connect.CodeFailedPrecondition:
		return connectMsg(err), nil
	}
	if err != nil {
		return "", err
	}
	ran := cur != nil
	if !ran {
		except := d.ID
		if d.State == domain.DeployActive || d.State == domain.DeployPaused { // started again: it ran on this very deployment
			except = ""
		}
		if ran, err = e.VMRan(ctx, e.st, d.EnvironmentID, d.ResourceID, except); err != nil {
			return "", err
		}
		if ran {
			return "This machine ran before, and Incus on this server has no machine of it any more, so Kild does not start an empty one in its place. " +
				"It was deleted with Incus' own tools, the component's project or storage was changed, or its resource was deleted for longer than vm.delete_grace. " +
				"Undo that (sudo incus list --all-projects shows what is there), or restore a backup of it as a new machine (Backups → Restore), and delete this one.", nil
		}
	}
	if was := cur.GetVm().GetImage(); was != "" && was != snap.Image {
		return fmt.Sprintf("This machine was made from %s and cannot become %s: its disk is your data, and Kild does not replace it. "+
			"Set the system back to %s, or add a new virtual machine with the other system and move over what you need.", was, snap.Image, was), nil
	}
	size := uint64(max(specOf(snap.Resource).Config.SizeBytes, 0))
	if has := cur.GetVm().GetDiskBytes(); has >= size && has > 0 { // a rollback, or a history that was reverted
		if has > size && size > 0 {
			e.logs(d.ResourceID, d.ID, "system", fmt.Sprintf("Its disk stays at %s: these settings say %s, and a disk never gets smaller", humanize.IBytes(has), humanize.IBytes(size)))
		}
		size = 0
	}
	net, _, err := e.attachAs(ctx, d, snap, VMWorkload(d.ResourceID), aliasesFor(snap, 0, true), false)
	if err != nil {
		return "", err
	}
	spec := e.vmSpec(d, snap, size, cur != nil, net)
	if cur == nil {
		e.logs(d.ResourceID, d.ID, "system", logmark.Step("Making the machine from "+snap.Image))
	} else {
		e.logs(d.ResourceID, d.ID, "system", logmark.Step("Applying the settings to the machine. Its disk stays as it is"))
	}
	if why := e.validate(ctx, c, spec, nil); why != "" {
		return why, nil
	}
	if err := e.st.PutRecord(ctx, &store.Record{Kind: recordVM, ID: d.ResourceID, Data: json.RawMessage(`{}`)}); err != nil {
		return "", err
	}
	err = retryUnavailable(ctx, e.retry(snap), func() error {
		_, err := c.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: spec}))
		return err
	})
	switch connect.CodeOf(err) {
	case connect.CodeAborted:
		return "The machine has to start again for its new processors or memory, and it did not shut down when it was asked. It runs on with the old ones. " +
			"Shut it down from inside (sudo poweroff on its console), or use Force off in its menu, then deploy again. " + connectMsg(err), nil
	case connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodeNotFound, connect.CodeResourceExhausted:
		return "The machine cannot start: " + connectMsg(err), nil
	}
	return "", err
}

// deployVM is deploy for a virtual machine.
func (e *Engine) deployVM(ctx context.Context, d *domain.Deployment, snap *Snapshot) error {
	defer func() {
		if errors.Is(context.Cause(ctx), errCancelled) {
			if err := e.offUnowned(context.WithoutCancel(ctx), d, snap); err != nil {
				e.log.Warn("shut down a machine whose deployment was cancelled", "resource", d.ResourceID, "err", err)
			}
		}
	}()
	msg, err := e.startVM(ctx, d, snap)
	if err != nil {
		return err
	}
	if err := e.callHook(ctx, "deploying.applied", d.ID); err != nil {
		return err
	}
	to := domain.DeployFailed
	if msg == "" {
		c, err := e.vmClient(snap)
		if err != nil {
			return err
		}
		if to, msg, err = e.waitReady(ctx, c, d, snap, 1); err != nil {
			return err
		}
	}
	if to != domain.DeployActive {
		if _, err := e.fail(ctx, d, to, msg); err != nil {
			return err
		}
		if err := e.offUnowned(ctx, d, snap); err != nil {
			e.log.Warn("shut down a machine that no deployment has", "resource", d.ResourceID, "err", err)
		}
		return nil
	}
	e.logs(d.ResourceID, d.ID, "system", logmark.Step("The machine runs"))
	return e.cutover(ctx, d, snap, "Running")
}

// stopVM shuts the machine down and waits for it. force cuts its power instead.
func (e *Engine) stopVM(ctx context.Context, d *domain.Deployment, snap *Snapshot, force bool) error {
	c, err := e.vmClient(snap)
	if err != nil {
		return err
	}
	w, err := findVM(ctx, c, d.ResourceID)
	if err != nil || w == nil || stopped(w) {
		return err
	}
	if force {
		e.logs(d.ResourceID, d.ID, "system", logmark.Step("Cutting the machine's power"))
	} else {
		e.logs(d.ResourceID, d.ID, "system", logmark.Step("Asking the machine to shut down"))
	}
	_, err = c.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: w.Handle, Force: force}))
	if connect.CodeOf(err) == connect.CodeAborted {
		e.logs(d.ResourceID, d.ID, "stderr", "The machine did not shut down when it was asked. It runs on")
		return fmt.Errorf("%w: %s", ErrVMIgnored, connectMsg(err))
	}
	return err
}

// StopVM shuts a machine down and keeps it off until it is started again; see PauseResource.
func (e *Engine) StopVM(ctx context.Context, envID, resID, by string, force bool, onTx func(store.Tx, *domain.Deployment) error) (*domain.Deployment, error) {
	return e.pause(ctx, envID, resID, by, force, onTx)
}

// lockCut takes a deployment's lock. With force, for a virtual machine, it does
// not wait for whoever has it, who may be waiting for this very machine to shut
// down: its power is cut first.
func (e *Engine) lockCut(ctx context.Context, d *domain.Deployment, force bool) (unlock func(), err error) {
	l := e.sleep.lock(d.ID)
	if l.TryLock() {
		return l.Unlock, nil
	}
	if snap := ReadSnapshot(d); force && isVM(&snap) {
		if err := e.stopVM(ctx, d, &snap, true); err != nil {
			return nil, err
		}
	}
	return e.lockAwake(ctx, d.ID)
}

// machines lists every machine of a backend, or an environment's. An error
// means that nothing is known about them, never that there are none.
func (e *Engine) machines(ctx context.Context, c containerv1connect.ContainerServiceClient, envID string) ([]*containerv1.Workload, error) {
	ctx, cancel := context.WithTimeout(ctx, setVMAnswer.Get(e.cfg, config.Instance))
	defer cancel()
	want := map[string]string{LabelVM: "1"}
	if envID != "" {
		want[LabelEnvironment] = envID
	}
	res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: want}))
	if err != nil {
		return nil, err
	}
	return res.Msg.Workloads, nil
}

// errVMBusy refuses what a newer deployment would undo, or be undone by.
func (e *Engine) errVMBusy(ctx context.Context, d *domain.Deployment) error {
	busy, err := e.vmBusy(ctx, d)
	if err == nil && busy {
		err = fmt.Errorf("%w: a deployment is changing this machine right now; wait until it is done, or cancel it (Deployments), and try again", store.ErrConflict)
	}
	return err
}

// vmStep notes on a running deployment what is being done with its machine ("": nothing).
func (e *Engine) vmStep(ctx context.Context, d *domain.Deployment, step string) error {
	cur, err := e.st.GetDeployment(ctx, d.ID)
	if err != nil || cur.State != domain.DeployActive || cur.Step == step {
		return err
	}
	cur.Step = step
	return e.st.UpdateDeploymentProgress(ctx, cur)
}

// RestartVM shuts a machine down and starts it again, on the same deployment.
// onOff runs in a transaction once it is off (the API's audit entry).
func (e *Engine) RestartVM(ctx context.Context, d *domain.Deployment, force bool, onOff func(store.Tx) error) (err error) {
	if d.State != domain.DeployActive {
		return fmt.Errorf("%w: it is not running; start it instead", store.ErrConflict)
	}
	e.markRestarting(d.ResourceID, 1)
	defer func() {
		e.markRestarting(d.ResourceID, -1)
		e.publish(context.WithoutCancel(ctx), d)
	}()
	e.publish(ctx, d)
	unlock, err := e.lockCut(ctx, d, force)
	if err != nil {
		return err
	}
	defer unlock()
	if d, err = e.st.GetDeployment(ctx, d.ID); err != nil {
		return err
	}
	if d.State != domain.DeployActive {
		return fmt.Errorf("%w: it was stopped meanwhile; start it instead", store.ErrConflict)
	}
	if err := e.errVMBusy(ctx, d); err != nil {
		return err
	}
	if err := e.vmStep(ctx, d, stepVMStart); err != nil {
		return err
	}
	defer func() { // when this server ends in between, or the start fails, the step stays and superviseVM goes on
		if err == nil || errors.Is(err, ErrVMIgnored) {
			err = errors.Join(err, e.vmStep(ctx, d, ""))
		}
	}()
	snap := ReadSnapshot(d)
	if err := e.stopVM(ctx, d, &snap, force); err != nil {
		return err
	}
	if onOff != nil {
		if err := e.st.Tx(ctx, onOff); err != nil {
			return err
		}
	}
	if busy, err := e.vmBusy(ctx, d); err != nil || busy {
		return err // the newer deployment starts it, with its own settings
	}
	msg, err := e.startVM(ctx, d, &snap)
	if err != nil {
		return err
	}
	if msg == "" {
		c, err := e.vmClient(&snap)
		if err != nil {
			return err
		}
		var to domain.DeploymentState
		if to, msg, err = e.waitReady(ctx, c, d, &snap, 1); err != nil {
			return err
		} else if to == domain.DeployActive {
			msg = ""
		}
	}
	if msg != "" {
		e.logs(d.ResourceID, d.ID, "stderr", msg)
		return fmt.Errorf("%w: %s", ErrStartFailed, msg)
	}
	e.logs(d.ResourceID, d.ID, "system", "Running again")
	return e.st.Tx(ctx, func(tx store.Tx) error {
		return tx.Emit(activity.Event(ctx, snap.ProjectID, activity.Entry{Kind: activity.DeployRestarted, EnvironmentID: d.EnvironmentID,
			ResourceID: d.ResourceID, DeploymentID: d.ID, Revision: d.Revision, Text: "Restarted " + resName(&snap)}))
	})
}

// ---- supervising ----

// vmsOf picks the machines' deployments, by backend. They are copies: the pass
// that reads them goes on beside the one that changes active.
func vmsOf(active map[string]*domain.Deployment) map[string][]*domain.Deployment {
	by := map[string][]*domain.Deployment{}
	for _, d := range active {
		if snap := ReadSnapshot(d); isVM(&snap) {
			c := *d
			by[snap.Bindings[KindContainer]] = append(by[snap.Bindings[KindContainer]], &c)
		}
	}
	return by
}

// superviseVMs keeps running machines running, and tells of those that were
// shut down from inside. A backend that does not answer changes nothing: Incus
// keeps its machines while it restarts, and so does Kild.
func (e *Engine) superviseVMs(ctx context.Context, by map[string][]*domain.Deployment) {
	// each works on one machine beside the others, and not twice at a time: one that hangs holds up only itself.
	each := func(key string, work func(context.Context)) {
		if _, busy := e.vmWork.LoadOrStore(key, true); busy {
			return
		}
		e.wg.Go(func() {
			defer e.vmWork.Delete(key)
			ctx, cancel := context.WithTimeout(ctx, setVMWork.Get(e.cfg, config.Instance))
			defer cancel()
			work(ctx)
		})
	}
	for id, ds := range by {
		c, err := e.comps.Container(id)
		if err != nil {
			continue
		}
		list, err := e.machines(ctx, c, "")
		if err != nil {
			continue
		}
		ws := map[string]*containerv1.Workload{}
		for _, w := range list {
			ws[w.WorkloadId] = w
		}
		for _, d := range ds {
			each(d.ID, func(one context.Context) {
				if err := e.superviseVM(one, d, ws[VMWorkload(d.ResourceID)]); err != nil && ctx.Err() == nil {
					e.log.Warn("supervise machine", "deployment", d.ID, "err", err)
				}
			})
		}
	}
	if time.Since(e.vmSwept) >= setVMSweep.Get(e.cfg, config.Instance) {
		e.vmSwept = time.Now()
		e.sweepVMs(ctx, by, each)
	}
}

func (e *Engine) superviseVM(ctx context.Context, d *domain.Deployment, w *containerv1.Workload) error {
	if w != nil && !stopped(w) {
		e.vmOff.Delete(d.ID)
		if d.Attempt > 0 && time.Since(d.UpdatedAt) > setRestartReset.Get(e.cfg, e.chain("", d.EnvironmentID)) {
			cur := *d
			cur.Attempt, cur.Message = 0, "Running"
			return e.st.UpdateDeploymentProgress(ctx, &cur)
		}
		if d.Step == stepVMStart && !e.Restarting(d.ResourceID) { // it was never shut down, or runs again
			return e.vmStep(ctx, d, "")
		}
		return nil
	}
	e.mu.Lock()
	_, stepping := e.running[d.ID]
	e.mu.Unlock()
	l := e.sleep.lock(d.ID)
	if stepping || e.Restarting(d.ResourceID) || !l.TryLock() {
		return nil // somebody is stopping or starting it right now
	}
	defer l.Unlock()
	// The list is from before the lock: whoever had it may have started or stopped it since.
	d, err := e.st.GetDeployment(ctx, d.ID)
	if err != nil || d.State != domain.DeployActive {
		return err
	}
	if w, _, err = e.VM(ctx, d); err != nil || w != nil && !stopped(w) {
		return err
	}
	if busy, err := e.vmBusy(ctx, d); err != nil || busy {
		return err // a newer deployment is giving it other limits
	}
	snap := ReadSnapshot(d)
	reason := w.GetVm().GetStopReason()
	switch {
	case w == nil:
		_, err := e.fail(ctx, d, domain.DeployCrashed, "Incus has no machine of this resource any more: somebody deleted it with Incus' own tools, or the component's project was changed. "+
			"Kild never starts an empty one in its place. See what is there with `sudo incus list --all-projects`, or restore a backup of it as a new machine (Backups → Restore).")
		return err
	case w.State == containerv1.WorkloadState_WORKLOAD_STATE_FAILED:
		_, err := e.fail(ctx, d, domain.DeployCrashed, firstOf(w.Message, "The machine failed, and Incus did not say why. Look at its log: sudo incus info --show-log --project kild "+w.Handle))
		return err
	case d.Step == stepVMStart: // this server ended while it restarted the machine, or put its disk back
	case reason == containerv1.VmStopReason_VM_STOP_REASON_GUEST, reason == containerv1.VmStopReason_VM_STOP_REASON_ASKED:
		msg := "Shut down from inside. Start it when you need it again."
		if reason == containerv1.VmStopReason_VM_STOP_REASON_ASKED {
			msg = "Stopped"
		}
		if _, err := e.transition(ctx, d, domain.DeployPaused, stepPreDeployed, msg); err != nil && !errors.Is(err, store.ErrConflict) {
			return err
		}
		e.logs(d.ResourceID, d.ID, "system", logmark.Step(msg))
		return nil
	default: // this server restarted, or the machine's process died; or it restarts from inside, and is back in a moment
		since, _ := e.vmOff.LoadOrStore(d.ID, time.Now())
		if time.Since(since.(time.Time)) < setVMOffConfirm.Get(e.cfg, config.Instance) {
			return nil
		}
	}
	chain := e.chain(snap.ProjectID, d.EnvironmentID)
	delay := setBackoffBase.Get(e.cfg, chain) << min(d.Attempt, 30)
	if limit := setBackoffMax.Get(e.cfg, chain); delay > limit || delay < 0 {
		delay = limit
	}
	if d.Attempt > 0 && time.Since(d.UpdatedAt) < delay {
		return nil
	}
	if d.Attempt >= setVMRestarts.Get(e.cfg, chain) {
		_, err := e.fail(ctx, d, domain.DeployCrashed, fmt.Sprintf("The machine went off, or could not be started, %d times in a row. Its disk is as it was. Last: %s. "+
			"See more with `sudo incus info --show-log --project kild %s` on the server, then deploy it again.", d.Attempt, strings.TrimSuffix(firstOf(d.Message, "nothing was said"), "."), w.Handle))
		return err
	}
	if n := e.vmStarting.Add(1); int(n) > setVMParallel.Get(e.cfg, config.Instance) {
		e.vmStarting.Add(-1)
		return nil // the next pass looks again
	}
	defer e.vmStarting.Add(-1)
	e.logs(d.ResourceID, d.ID, "system", logmark.Step("The machine is off, and nobody shut it down (this server restarted, its process ended, or it did not come back from a restart): starting it again"))
	cur := *d
	cur.Attempt++
	cur.Message = fmt.Sprintf("Started again after it went off (%d)", cur.Attempt)
	if err := e.st.UpdateDeploymentProgress(ctx, &cur); err != nil {
		return err
	}
	msg, err := e.startVM(ctx, &cur, &snap)
	switch {
	case err != nil:
		return err
	case msg != "": // it may pass by itself, as a storage pool that is not there yet after a restart of the server
		e.logs(d.ResourceID, d.ID, "stderr", "It did not start, and is tried again: "+msg)
		cur.Message = msg
	default:
		e.vmOff.Delete(d.ID)
		cur.Step = ""
	}
	return e.st.UpdateDeploymentProgress(ctx, &cur)
}

// vmBusy: another deployment of the machine is on its way.
func (e *Engine) vmBusy(ctx context.Context, d *domain.Deployment) (bool, error) {
	list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID,
		States: []domain.DeploymentState{domain.DeployDeploying}}, store.Page{Limit: 1})
	return err == nil && len(list.Items) > 0, err
}

// vmGone reports whether nothing refers to a machine any more: its environment
// is gone, or its newest document has no such resource, and nothing of it runs.
func (e *Engine) vmGone(ctx context.Context, envID, resID string) (bool, error) {
	list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID,
		States: []domain.DeploymentState{domain.DeployQueued, domain.DeployWaiting, domain.DeployBuilding, domain.DeployDeploying, domain.DeployActive, domain.DeployPaused}}, store.Page{Limit: 1})
	if err != nil || len(list.Items) > 0 {
		return false, err
	}
	if _, err := e.st.GetEnvironment(ctx, envID); errors.Is(err, store.ErrNotFound) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	head, err := e.st.GetRevision(ctx, envID, 0)
	if err != nil {
		return false, err // never on a guess
	}
	return head.Document == nil || head.Document.Resources[resID] == nil, nil
}

// retireVM shuts down a machine whose resource is gone. Its disk stays for vm.delete_grace.
func (e *Engine) retireVM(ctx context.Context, c containerv1connect.ContainerServiceClient, w *containerv1.Workload, networks ...string) error {
	if _, err := c.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: w.Handle, Retire: true})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
		return err
	}
	for _, id := range networks { // its address and names are free again
		if n, err := e.comps.Network(id); err == nil {
			res, err := n.ListAttachments(ctx, connect.NewRequest(&networkv1.ListAttachmentsRequest{NetworkId: w.GetSpec().GetLabels()[LabelEnvironment]}))
			if err != nil {
				continue // the network went with its environment, or takes it back itself
			}
			for _, a := range res.Msg.Attachments {
				if a.WorkloadId == w.WorkloadId {
					_, _ = n.Detach(ctx, connect.NewRequest(&networkv1.DetachRequest{AttachmentId: a.Id}))
				}
			}
		}
	}
	return nil
}

// leaveVM is stopWorkloads for a machine: a deployment that ends leaves it
// alone, unless the resource is gone with it, or nothing has it any more.
func (e *Engine) leaveVM(ctx context.Context, d *domain.Deployment, snap *Snapshot) error {
	gone, err := e.vmGone(ctx, d.EnvironmentID, d.ResourceID)
	if err != nil {
		return err
	}
	if !gone {
		return e.offUnowned(ctx, d, snap)
	}
	w, c, err := e.VM(ctx, d)
	if err != nil || w == nil {
		return nil // sweepVMs does it when the backend answers again
	}
	e.logs(d.ResourceID, d.ID, "system", logmark.Step(fmt.Sprintf("Shutting the machine down. Its disk is deleted in %s", humanizeFor(setVMDeleteGrace.Get(e.cfg, config.Instance)))))
	return e.retireVM(ctx, c, w, snap.Bindings[KindNetwork])
}

// offUnowned shuts a machine down when no deployment has it any more and its
// resource stays: its first deployment failed or was cancelled while the machine
// was made, its environment's lifetime ended, or its preview was closed. It
// would run on otherwise with nobody to look after it.
func (e *Engine) offUnowned(ctx context.Context, d *domain.Deployment, snap *Snapshot) error {
	if owned, err := e.vmOwned(ctx, d.EnvironmentID, d.ResourceID); err != nil || owned {
		return err // it goes on with that one
	}
	err := e.stopVM(ctx, d, snap, false)
	if errors.Is(err, ErrVMIgnored) && d.State == domain.DeployDraining {
		err = e.stopVM(ctx, d, snap, true)
	}
	return err
}

// vmOwned reports whether a deployment has the machine of a resource, or is
// about to; without is a state that does not count, beside draining.
func (e *Engine) vmOwned(ctx context.Context, envID, resID string, without ...domain.DeploymentState) (bool, error) {
	list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID, Unfinished: true}, store.Page{Limit: 100})
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(list.Items, func(d *domain.Deployment) bool { return d.State != domain.DeployDraining && !slices.Contains(without, d.State) }), nil
}

func humanizeFor(d time.Duration) string {
	if d >= 48*time.Hour {
		return fmt.Sprintf("%d days", int(d.Hours())/24)
	}
	return d.String()
}

// sweepVMs shuts down machines whose resource is gone, and deletes them once
// they have been off for vm.delete_grace. It is the only place where Kild
// deletes a machine. by holds the backends that run one, each runs work on one.
func (e *Engine) sweepVMs(ctx context.Context, by map[string][]*domain.Deployment, each func(key string, work func(context.Context))) {
	ids := map[string]bool{}
	for id := range by {
		ids[id] = true
	}
	if id, _, err := e.pickVM(ctx, e.chain("", ""), &domain.Resource{}); err == nil && id != "" {
		ids[id] = true
	}
	networks, _ := e.comps.Instances(ctx, KindNetwork)
	var nets []string
	for _, n := range networks {
		nets = append(nets, n.ID)
	}
	grace := setVMDeleteGrace.Get(e.cfg, config.Instance)
	for id := range ids {
		c, err := e.comps.Container(id)
		if err != nil {
			continue
		}
		list, err := e.machines(ctx, c, "")
		if err != nil {
			continue // not set up, or it does not answer
		}
		for _, w := range list {
			each(w.Handle, func(ctx context.Context) { e.sweepVM(ctx, c, w, grace, nets) })
		}
	}
}

// vmKnown reports whether this database had the machine w, whose resource it
// does not have, and is done with it. No answer is an error, never "gone".
func (e *Engine) vmKnown(ctx context.Context, w *containerv1.Workload) (known, done bool, err error) {
	lb := w.GetSpec().GetLabels()
	missing := func(err error) (bool, bool, error) {
		if errors.Is(err, store.ErrNotFound) {
			return false, false, nil
		}
		return err == nil, err == nil, err
	}
	if lb[labelBackup] == "" {
		_, err := e.st.GetRecord(ctx, recordVM, lb[LabelResource])
		return missing(err)
	}
	// Made from a backup: it waits for as long as somebody can still add or deploy it.
	r, err := e.st.GetRestore(ctx, lb[labelBackup])
	if err != nil {
		return missing(err)
	}
	if !r.Terminal() {
		return true, false, nil
	}
	if r.State == store.RestoreSwapped && r.ChangesetID != "" {
		cs, err := e.st.GetChangeset(ctx, r.ChangesetID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return true, false, err
		}
		return true, err != nil || cs.State != domain.ChangesetDraft, nil
	}
	return true, true, nil
}

func (e *Engine) sweepVM(ctx context.Context, c containerv1connect.ContainerServiceClient, w *containerv1.Workload, grace time.Duration, nets []string) {
	lb := w.GetSpec().GetLabels()
	if lb[LabelResource] == "" || w.WorkloadId != VMWorkload(lb[LabelResource]) {
		return
	}
	gone, err := e.vmGone(ctx, lb[LabelEnvironment], lb[LabelResource])
	if err != nil {
		return
	}
	at := w.GetVm().GetRetiredAtMs()
	if gone {
		known, done, err := e.vmKnown(ctx, w)
		if err != nil {
			return
		}
		if !known {
			if _, told := e.vmUnknown.LoadOrStore(w.Handle, true); !told {
				e.log.Warn("a virtual machine is left alone: this Kild never had it. It is another installation's, or from after the backup that this database was restored from. "+
					"If nobody needs it, delete it with its disk: sudo incus delete --force --project <the component's project> "+w.Handle, "handle", w.Handle, "resource", lb[LabelResource], "environment", lb[LabelEnvironment])
			}
			return
		}
		gone = done
	}
	if !gone {
		if at != 0 && stopped(w) { // the deletion was taken back: the next one counts from its own day
			// A deployment takes the mark off itself, and may have started the machine since w was listed. One that
			// waits (for an approval: days) does not yet, and a second deletion would count from the old mark.
			if owned, err := e.vmOwned(ctx, lb[LabelEnvironment], lb[LabelResource], domain.DeployWaiting); err != nil || owned {
				return
			}
			if _, err := c.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: w.Handle})); err != nil {
				e.log.Warn("keep a machine whose deletion was taken back (tried again)", "handle", w.Handle, "err", err)
			}
		}
		return
	}
	if lb[labelBackup] != "" { // restored from a backup and then left out
		grace = max(grace, 7*24*time.Hour)
	}
	switch {
	case at == 0:
		e.log.Info("shutting down a machine whose resource is gone", "handle", w.Handle, "resource", lb[LabelResource], "deleted_in", grace)
		if err := e.retireVM(ctx, c, w, nets...); err != nil {
			e.log.Warn("shut down a machine whose resource is gone (tried again)", "handle", w.Handle, "err", err)
		}
	case time.Since(time.UnixMilli(at)) >= grace:
		e.log.Info("deleting a machine whose resource is gone", "handle", w.Handle, "resource", lb[LabelResource], "since", time.UnixMilli(at))
		if _, err := c.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: w.Handle})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
			e.log.Warn("delete a machine whose resource is gone (tried again)", "handle", w.Handle, "err", err)
		} else if err := e.st.DeleteRecord(ctx, recordVM, lb[LabelResource]); err != nil && !errors.Is(err, store.ErrNotFound) {
			e.log.Warn("forget a deleted machine", "handle", w.Handle, "err", err)
		}
	}
}

// ---- snapshots ----

// vmOf is the machine of a resource's newest live or stopped deployment.
func (e *Engine) vmOf(ctx context.Context, envID, resID string) (*domain.Deployment, *containerv1.Workload, containerv1connect.ContainerServiceClient, error) {
	d, err := e.VMDeployment(ctx, envID, resID)
	if err != nil {
		return nil, nil, nil, err
	}
	if d == nil {
		return nil, nil, nil, fmt.Errorf("%w: it was never deployed, so there is no machine yet; deploy it first", store.ErrConflict)
	}
	w, c, err := e.VM(ctx, d)
	if err == nil && w == nil {
		err = fmt.Errorf("%w: Incus has no machine of it on this server; its deploy logs say more", store.ErrConflict)
	}
	return d, w, c, err
}

// VMDeployment is the deployment a machine is on, running or stopped; else the
// last one, which failed or crashed. nil: it was never deployed.
func (e *Engine) VMDeployment(ctx context.Context, envID, resID string) (*domain.Deployment, error) {
	for _, states := range [][]domain.DeploymentState{{domain.DeployActive, domain.DeployPaused}, nil} { // any number of failed ones may be newer
		list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID, States: states}, store.Page{Limit: 1})
		if err != nil {
			return nil, err
		}
		if len(list.Items) > 0 {
			return list.Items[0], nil
		}
	}
	return nil, nil
}

// VMNow is a machine as its backend and its network see it.
type VMNow struct {
	Workload *containerv1.Workload // nil: the backend has none
	IP       string                // "": not attached, or the network does not answer
	Err      error                 // the backend does not answer
}

// VMsNow looks up the machines of one environment, by resource, given the
// deployment each is on. It asks every backend and every network once.
func (e *Engine) VMsNow(ctx context.Context, ds map[string]*domain.Deployment) map[string]VMNow {
	type asked struct {
		byID map[string]*containerv1.Workload
		err  error
	}
	backends, networks, out := map[string]asked{}, map[string]map[string]string{}, make(map[string]VMNow, len(ds))
	for id, d := range ds {
		snap := ReadSnapshot(d)
		b, n := snap.Bindings[KindContainer], snap.Bindings[KindNetwork]
		if _, ok := backends[b]; !ok {
			a := asked{byID: map[string]*containerv1.Workload{}}
			c, err := e.vmClient(&snap)
			if err == nil {
				var list []*containerv1.Workload
				list, err = e.machines(ctx, c, d.EnvironmentID)
				for _, w := range list {
					a.byID[w.WorkloadId] = w
				}
			}
			a.err = err
			backends[b] = a
		}
		if _, ok := networks[n]; !ok && n != "" {
			networks[n], _ = e.attachments(ctx, n) // without it the address is not known, as while it is off
		}
		out[id] = VMNow{Workload: backends[b].byID[VMWorkload(id)], Err: backends[b].err, IP: networks[n][VMWorkload(id)]}
	}
	return out
}

// checkpointID is a machine's snapshot in the container contract.
func checkpointID(w *containerv1.Workload, name string) string { return w.Handle + "." + name }

// SnapshotVM saves the machine's disk under name. It runs on meanwhile.
func (e *Engine) SnapshotVM(ctx context.Context, envID, resID, name string) (*containerv1.CheckpointInfo, error) {
	d, w, c, err := e.vmOf(ctx, envID, resID)
	if err != nil {
		return nil, err
	}
	res, err := c.Checkpoint(ctx, connect.NewRequest(&containerv1.CheckpointRequest{Handle: w.Handle, CheckpointId: checkpointID(w, name), LeaveRunning: true}))
	if err != nil {
		return nil, err
	}
	e.logs(d.ResourceID, d.ID, "system", logmark.Step("Snapshot "+name+" taken"))
	return res.Msg.Checkpoint, nil
}

// RestoreVM puts the machine's disk back to a snapshot. What was written since
// is lost, and so is what runs: its power is cut. A machine that ran runs again.
// onDone runs in a transaction once the disk is back, or when ctx ended while
// that goes on (the API's audit entry).
func (e *Engine) RestoreVM(ctx context.Context, envID, resID, name string, onDone func(store.Tx) error) error {
	d, w, c, err := e.vmOf(ctx, envID, resID)
	if err != nil {
		return err
	}
	keep := context.WithoutCancel(ctx) // what is noted is noted, however long it took
	e.markRestarting(resID, 1)
	defer func() {
		e.markRestarting(resID, -1)
		e.publish(keep, d)
	}()
	e.publish(ctx, d)
	l := e.sleep.lock(d.ID)
	l.Lock()
	defer l.Unlock()
	if d, err = e.st.GetDeployment(ctx, d.ID); err != nil { // it may have been stopped or started since
		return err
	}
	if err := e.errVMBusy(ctx, d); err != nil {
		return err
	}
	if err := e.vmStep(ctx, d, stepVMStart); err != nil {
		return err
	}
	noted := func() error {
		if onDone == nil {
			return nil
		}
		return e.st.Tx(keep, onDone)
	}
	e.logs(resID, d.ID, "system", logmark.Step("Putting the disk back to the snapshot "+name))
	if _, err := c.Restore(ctx, connect.NewRequest(&containerv1.RestoreRequest{Handle: w.Handle, CheckpointId: checkpointID(w, name)})); err != nil {
		if ctx.Err() != nil { // the step stays: superviseVM starts it once the disk is back
			e.logs(resID, d.ID, "system", "Putting the disk back takes long. It goes on, and the machine starts after it")
			return errors.Join(fmt.Errorf("%w: the disk is still being put back to %s. That goes on, and the machine starts after it if it ran; its deploy logs show the progress", ErrStillStarting, name), noted())
		}
		why := "The snapshot " + name + " was not restored: " + connectMsg(err)
		e.logs(resID, d.ID, "stderr", why)
		if d.State == domain.DeployActive {
			if now, _, lerr := e.VM(ctx, d); lerr == nil && now != nil && stopped(now) { // its disk may be half written: it stays off
				if _, terr := e.transition(ctx, d, domain.DeployPaused, stepPreDeployed, why); terr != nil {
					e.log.Warn("restore machine", "deployment", d.ID, "err", terr)
				}
			} else if serr := e.vmStep(ctx, d, ""); serr != nil {
				e.log.Warn("restore machine", "deployment", d.ID, "err", serr)
			}
		}
		return err
	}
	e.logs(resID, d.ID, "system", "The disk is as it was in "+name)
	if err := noted(); err != nil {
		return err
	}
	if d.State != domain.DeployActive {
		return nil
	}
	if busy, err := e.vmBusy(ctx, d); err != nil || busy {
		return err // the newer deployment starts it
	}
	snap := ReadSnapshot(d)
	msg, err := e.startVM(keep, d, &snap)
	if err == nil && msg != "" {
		err = fmt.Errorf("%w: %s", ErrStartFailed, msg)
	}
	if err != nil {
		return err // the step stays, so it is tried again
	}
	return e.vmStep(keep, d, "")
}

// DeleteVMSnapshot removes a snapshot; the machine's disk is not touched.
func (e *Engine) DeleteVMSnapshot(ctx context.Context, envID, resID, name string) error {
	_, w, c, err := e.vmOf(ctx, envID, resID)
	if err != nil {
		return err
	}
	_, err = c.DeleteCheckpoint(ctx, connect.NewRequest(&containerv1.DeleteCheckpointRequest{CheckpointId: checkpointID(w, name)}))
	return err
}
