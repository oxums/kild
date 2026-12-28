package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"
	"go.yaml.in/yaml/v3"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/iac"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Virtual machines (P4, D368): the resource kind vm, run by c/kvm on an Incus
// that the admin installed. Adding, changing and deleting one goes through the
// changeset as for every resource, and its deployments through the engine
// (core/deploy/vm_seam.go). Here is what only a machine has: starting and
// stopping it now, its snapshots, and what is known about it. Its console is
// the terminal gateway (GET /v1/resources/{id}/shell).

var setVMSnapshotTimeout = config.NewDuration("vm.snapshot_timeout", 10*time.Minute, config.GroupOf("Virtual machines"),
	config.Desc("Snapshot timeout", "How long taking or restoring a snapshot of a virtual machine may take."), config.UnitOf("ms"), config.Range(1000, 24*3_600_000), config.IsAdvanced())

func vmUI(o ...config.Option) []config.Option {
	return append([]config.Option{config.ClientVisible(), config.In(config.ScopeUser), config.IsAdvanced()}, o...)
}

// Settings of the card, the page and the add sheet (web/src/vm). The server
// never reads them. After a change run `bun run gen:settings` in web/.
var (
	_ = config.NewDuration("ui.vm.refresh", 3*time.Second, vmUI(
		config.Desc("Virtual machine refresh", "How often a virtual machine is read again while it starts, stops or sets itself up with cloud-init. Everything else arrives live; 0 means only live updates."),
		config.Range(0, 600_000), config.StepOf(500), config.UnitOf("ms"))...)
	_ = config.NewInt("ui.vm.node_height", 22, vmUI(
		config.Desc("Virtual machine card height", "How much taller a virtual machine's card on the canvas is than a service's: the room for its address."),
		config.Range(0, 120), config.UnitOf("px"))...)
	_ = config.NewString("ui.vm.cpu_sizes", "1, 2, 3, 4, 6, 8, 12, 16, 24, 32, 48, 64", vmUI(
		config.Desc("Processor choices", "The steps of the processor slider when a virtual machine is added, comma separated."))...)
	_ = config.NewString("ui.vm.memory_sizes", "0.5, 1, 2, 3, 4, 6, 8, 12, 16, 24, 32, 48, 64, 96, 128, 192, 256", vmUI(
		config.Desc("Memory choices", "The steps of the memory slider when a virtual machine is added, in GiB, comma separated."))...)
	_ = config.NewString("ui.vm.disk_sizes", "5, 10, 20, 30, 40, 60, 80, 100, 160, 250, 500, 1000, 2000, 4000, 8000", vmUI(
		config.Desc("Disk choices", "The steps of the disk slider when a virtual machine is added, in GiB, comma separated."))...)
)

// VMView is a virtual machine as it is now.
type VMView struct {
	ID            string           `json:"id"`
	EnvironmentID string           `json:"environmentId"`
	State         string           `json:"state" enum:"none,creating,starting,running,stopping,stopped,failed,unknown" doc:"none: it was never deployed. unknown: what runs it does not answer."`
	Message       string           `json:"message,omitempty" doc:"Why it is in that state, and what to do about it."`
	Name          string           `json:"name,omitempty" doc:"The instance's name in Incus."`
	Image         string           `json:"image,omitempty" doc:"The system it was made from."`
	Address       string           `json:"address,omitempty" doc:"Its address on the environment's private network."`
	Hostname      string           `json:"hostname,omitempty" doc:"Its name there: other resources reach it as <hostname>."`
	Agent         bool             `json:"agent" doc:"The guest agent inside answers. Without it, commands do not work and snapshots are as after a power cut."`
	StartedAt     *time.Time       `json:"startedAt,omitempty"`
	DiskBytes     int64            `json:"diskBytes"`
	DiskUsedBytes int64            `json:"diskUsedBytes" doc:"What the disk takes on the server. 0: not known."`
	CloudInit     *VMCloudInit     `json:"cloudInit,omitempty" doc:"What cloud-init did on the first start. Absent: not known yet, or the system has none."`
	Snapshots     []VMSnapshotView `json:"snapshots" nullable:"false" doc:"Newest first."`
	Note          string           `json:"note,omitempty" doc:"What this system needs that differs from the default, such as no Secure Boot."`
}

// VMCloudInit is what cloud-init says about itself.
type VMCloudInit struct {
	Status string   `json:"status" enum:"running,done,error,disabled"`
	Errors []string `json:"errors" nullable:"false" doc:"In its own words."`
	Log    string   `json:"log,omitempty" doc:"The end of /var/log/cloud-init-output.log, when it failed."`
}

// VMSnapshotView is one snapshot of a machine's disk.
type VMSnapshotView struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"createdAt"`
	Clean     bool      `json:"clean" doc:"The guest agent held the file systems still while it was taken. False: the disk is as after a power cut, which systems and databases recover from."`
	SizeBytes int64     `json:"sizeBytes" doc:"0: not known."`
}

// VMImageView is a system a machine can be made from.
type VMImageView struct {
	Alias     string `json:"alias" doc:"spec.source.image of a vm resource."`
	OS        string `json:"os"`
	Release   string `json:"release"`
	Variant   string `json:"variant"`
	CloudInit bool   `json:"cloudInit" doc:"It takes SSH keys and cloud-init."`
	SizeBytes int64  `json:"sizeBytes" doc:"To download."`
}

func vmSnapshotView(name string, clean bool, atMs int64, size uint64) VMSnapshotView {
	return VMSnapshotView{Name: name, CreatedAt: time.UnixMilli(atMs).UTC(), Clean: clean, SizeBytes: int64(min(size, 1<<62))} //nolint:gosec // capped
}

var vmStates = map[containerv1.WorkloadState]string{
	containerv1.WorkloadState_WORKLOAD_STATE_PENDING: "creating", containerv1.WorkloadState_WORKLOAD_STATE_CREATING: "creating",
	containerv1.WorkloadState_WORKLOAD_STATE_STARTING: "starting", containerv1.WorkloadState_WORKLOAD_STATE_RUNNING: "running",
	containerv1.WorkloadState_WORKLOAD_STATE_STOPPING: "stopping", containerv1.WorkloadState_WORKLOAD_STATE_EXITED: "stopped",
	containerv1.WorkloadState_WORKLOAD_STATE_FAILED: "failed",
}

func vmView(id, hostname, address string, w *containerv1.Workload) VMView {
	v := VMView{ID: id, State: cmp.Or(vmStates[w.GetState()], "unknown"), Message: w.GetMessage(), Name: w.GetHandle(), Hostname: hostname, Address: address, Snapshots: []VMSnapshotView{}}
	vm := w.GetVm()
	v.Image, v.Agent, v.Note = vm.GetImage(), vm.GetAgent(), vm.GetFirmwareNote()
	v.DiskBytes, v.DiskUsedBytes = int64(min(vm.GetDiskBytes(), 1<<62)), int64(min(vm.GetDiskUsedBytes(), 1<<62)) //nolint:gosec // capped
	if ms := w.GetStartedAtMs(); ms > 0 && v.State == "running" {
		t := time.UnixMilli(ms).UTC()
		v.StartedAt = &t
	}
	if c := vm.GetCloudInit(); c != nil {
		v.CloudInit = &VMCloudInit{Status: c.Status, Errors: append([]string{}, c.Errors...), Log: c.LogTail}
	}
	for _, s := range vm.GetSnapshots() {
		v.Snapshots = append(v.Snapshots, vmSnapshotView(s.Name, s.Clean, s.CreatedAtMs, s.SizeBytes))
	}
	return v
}

// vmProblem explains a call to a machine that did not work.
func vmProblem(err error, title string) error {
	var ce *connect.Error
	switch {
	case errors.Is(err, deploy.ErrVMIgnored):
		return problem(http.StatusConflict, "vm_ignored_stop", "The machine did not shut down",
			"The system inside was asked to shut down and did not in time, so it runs on. Shut it down from inside (sudo poweroff on its console), or force it off: that cuts its power, and what it had not written to its disk is lost. "+
				strings.TrimPrefix(err.Error(), deploy.ErrVMIgnored.Error()+": "))
	case errors.As(err, &ce):
		status := map[connect.Code]int{connect.CodeNotFound: http.StatusNotFound, connect.CodeAlreadyExists: http.StatusConflict, connect.CodeFailedPrecondition: http.StatusConflict,
			connect.CodeInvalidArgument: http.StatusUnprocessableEntity, connect.CodeResourceExhausted: http.StatusConflict}[ce.Code()]
		return problem(cmp.Or(status, http.StatusBadGateway), "vm_failed", title, connectMsg(err))
	}
	return pauseProblem(err, "vm_failed", title)
}

// vmResource is resource for a machine; every other kind is refused.
func (s *Server) vmResource(ctx context.Context, act authz.Action, id string) (*domain.Environment, *domain.Project, *domain.Resource, string, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, nil, nil, "", err
	}
	e, pr, head, r, err := s.resource(ctx, p, act, id)
	if err != nil {
		return nil, nil, nil, "", err
	}
	if r.Kind != domain.KindVM {
		return nil, nil, nil, "", problem(http.StatusBadRequest, "not_a_vm", "Not a virtual machine", fmt.Sprintf("“%s” is a %s. These calls are for resources of kind vm.", r.Name, r.Kind))
	}
	return e, pr, r, domain.NetworkName(head.Document, id), nil
}

// vmNow is the view of a machine, whatever state it and its backend are in.
func (s *Server) vmNow(ctx context.Context, e *domain.Environment, id, hostname string) (VMView, error) {
	d, err := s.deploy.VMDeployment(ctx, e.ID, id)
	if err != nil || d == nil {
		return vmViewOf(e.ID, id, hostname, nil, deploy.VMNow{}), err
	}
	return vmViewOf(e.ID, id, hostname, d, s.deploy.VMsNow(ctx, map[string]*domain.Deployment{id: d})[id]), nil
}

// vmViewOf is the view of a machine on d (nil: it was never deployed).
func vmViewOf(envID, id, hostname string, d *domain.Deployment, now deploy.VMNow) VMView {
	none := VMView{ID: id, EnvironmentID: envID, State: "none", Hostname: hostname, Snapshots: []VMSnapshotView{}}
	switch {
	case d == nil:
		return none
	case now.Err != nil:
		none.State, none.Message = "unknown", "What runs this machine does not answer: "+connectMsg(now.Err)
		return none
	case now.Workload == nil:
		none.Message = d.Message
		return none
	}
	v := vmView(id, hostname, now.IP, now.Workload)
	v.EnvironmentID = envID
	if v.Message == "" && d.State == domain.DeployPaused {
		v.Message = d.Message
	}
	return v
}

var vmNameRe = regexp.MustCompile(`[^a-z0-9]+`)

func (s *Server) registerVMs() {
	s.registerVMDisplay()
	tags := []string{"Virtual machines"}
	type out struct{ Body VMView }

	type imagesIn struct {
		Env string `query:"environment" required:"true" doc:"The environment the machine is for."`
	}
	// These types name schemas in the API, across all of its files: one name used twice renumbers the others.
	type vmImagesOut struct {
		Body struct {
			Items []VMImageView `json:"items" nullable:"false"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-vm-images", Method: http.MethodGet, Path: "/v1/vms/images", Tags: tags,
		Summary: "The systems a virtual machine can be made from", Description: "What the image server offers for this server's processor (component setting imageRemote), read from it at most every imageListMinutes. " +
			"409 vm_unavailable with what to install when this server cannot run virtual machines."},
		func(ctx context.Context, in *imagesIn) (*vmImagesOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.Env)
			if err != nil {
				return nil, s.fail(err)
			}
			c, _, err := s.deploy.VMBackend(ctx, e, &domain.Resource{Kind: domain.KindVM})
			var res *connect.Response[containerv1.ListVmImagesResponse]
			if err == nil {
				res, err = c.ListVmImages(ctx, connect.NewRequest(&containerv1.ListVmImagesRequest{}))
			}
			if err != nil {
				why := connectMsg(err)
				if code := connect.CodeOf(err); code == connect.CodeUnimplemented || code == connect.CodeNotFound {
					why = deploy.NoVMs
				}
				return nil, problem(http.StatusConflict, "vm_unavailable", "This server cannot run virtual machines now", why)
			}
			o := &vmImagesOut{}
			o.Body.Items = make([]VMImageView, 0, len(res.Msg.Images))
			for _, i := range res.Msg.Images {
				o.Body.Items = append(o.Body.Items, VMImageView{Alias: i.Alias, OS: i.Os, Release: i.Release, Variant: i.Variant, CloudInit: i.CloudInit, SizeBytes: int64(min(i.SizeBytes, 1<<62))}) //nolint:gosec // capped
			}
			return o, nil
		})

	type listIn struct {
		Env string `query:"environment" required:"true" doc:"The environment whose machines to list."`
	}
	type vmListOut struct {
		Body struct {
			Items []VMView `json:"items" nullable:"false" doc:"By id. A machine that was never deployed is in it with state none."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-vms", Method: http.MethodGet, Path: "/v1/vms", Tags: tags,
		Summary: "An environment's virtual machines as they are now", Description: "The same as GET /v1/vms/{id}, for all machines in one request."},
		func(ctx context.Context, in *listIn) (*vmListOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.Env)
			if err != nil {
				return nil, s.fail(err)
			}
			head, err := s.st.GetRevision(ctx, e.ID, 0)
			if err != nil {
				return nil, s.fail(err)
			}
			latest, err := s.st.LatestDeployments(ctx, e.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			on := map[string]*domain.Deployment{}
			for id, r := range head.Document.Resources {
				d := latest[id]
				if r == nil || r.Kind != domain.KindVM || d == nil {
					continue
				}
				if d.State != domain.DeployActive && d.State != domain.DeployPaused { // rare: an older one may have it
					if d, err = s.deploy.VMDeployment(ctx, e.ID, id); err != nil {
						return nil, s.fail(err)
					}
				}
				on[id] = d
			}
			now, hosts := s.deploy.VMsNow(ctx, on), domain.EffectiveHostnames(head.Document)
			o := &vmListOut{}
			o.Body.Items = []VMView{}
			for id, r := range head.Document.Resources {
				if r != nil && r.Kind == domain.KindVM {
					o.Body.Items = append(o.Body.Items, vmViewOf(e.ID, id, hosts[id], on[id], now[id]))
				}
			}
			slices.SortFunc(o.Body.Items, func(a, b VMView) int { return strings.Compare(a.ID, b.ID) })
			return o, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-vm", Method: http.MethodGet, Path: "/v1/vms/{id}", Tags: tags,
		Summary: "A virtual machine as it is now", Description: "Its state, address, disk, cloud-init result and snapshots. A `vm.updated` event on the environment's live topic (`env.<id>`) says that something of it changed; its starts and stops are `deployment.updated`."},
		func(ctx context.Context, in *resourceIn) (*out, error) {
			e, _, _, host, err := s.vmResource(ctx, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.vmNow(ctx, e, in.ID, host)
			if err != nil {
				return nil, s.fail(err)
			}
			return &out{v}, nil
		})

	type vmPowerIn struct {
		ID   string `path:"id" doc:"Resource id."`
		Body struct {
			Force bool `json:"force,omitempty" doc:"Cut the power instead of asking the system to shut down. What it had not written to its disk is lost."`
		}
	}
	// after runs do on the machine and answers with how it is then.
	after := func(ctx context.Context, id, action, title string, meta map[string]string, do func(ctx context.Context, e *domain.Environment, r *domain.Resource, rec func(tx store.Tx) error) error) (*out, error) {
		e, pr, r, host, err := s.vmResource(ctx, authz.Deploy, id)
		if err != nil {
			return nil, s.fail(err)
		}
		if meta == nil {
			meta = map[string]string{}
		}
		meta["environment"] = e.ID
		rec := func(tx store.Tx) error {
			return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: action, TargetKind: "resource", TargetID: id, TargetName: r.Name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Meta: meta})
		}
		if err := do(context.WithoutCancel(ctx), e, r, rec); err != nil { // a closed page leaves no machine half restarted
			return nil, s.fail(vmProblem(err, title))
		}
		v, err := s.vmNow(ctx, e, id, host)
		if err != nil {
			return nil, s.fail(err)
		}
		if err := s.st.Tx(ctx, func(tx store.Tx) error {
			return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(e.ID), "vm.updated", id, map[string]string{"id": id, "state": v.State}))
		}); err != nil {
			s.log.Warn("publish machine", "vm", id, "err", err)
		}
		return &out{v}, nil
	}

	huma.Register(s.api, huma.Operation{OperationID: "start-vm", Method: http.MethodPost, Path: "/v1/vms/{id}/start", Tags: tags,
		Summary: "Start a stopped virtual machine", Description: "Answers once it runs. Audited as vm.started."},
		func(ctx context.Context, in *resourceIn) (*out, error) {
			return after(ctx, in.ID, "vm.started", "Could not start it", nil, func(ctx context.Context, e *domain.Environment, _ *domain.Resource, rec func(store.Tx) error) error {
				d, err := s.deploy.VMDeployment(ctx, e.ID, in.ID)
				switch {
				case err != nil:
					return err
				case d == nil:
					return fmt.Errorf("%w: it was never deployed; deploy it (Review → Deploy, or kild up), which makes and starts it", store.ErrConflict)
				case d.State == domain.DeployActive:
					return fmt.Errorf("%w: it runs already", store.ErrConflict)
				case d.State != domain.DeployPaused:
					return fmt.Errorf("%w: its last deployment is %s; deploy it again, which starts the machine with its disk as it is", store.ErrConflict, d.State)
				}
				_, err = s.deploy.ResumeResource(ctx, e.ID, in.ID, func(tx store.Tx, _ *domain.Deployment) error { return rec(tx) })
				return err
			})
		})

	huma.Register(s.api, huma.Operation{OperationID: "stop-vm", Method: http.MethodPost, Path: "/v1/vms/{id}/stop", Tags: tags,
		Summary: "Shut a virtual machine down", Description: "Asks the system inside to shut down and waits (component setting stopTimeout). One that does not listen runs on, and the answer is 409 vm_ignored_stop: " +
			"repeat with force to cut its power. It stays off until it is started. Audited as vm.stopped, or vm.forced_off."},
		func(ctx context.Context, in *vmPowerIn) (*out, error) {
			action := "vm.stopped"
			if in.Body.Force {
				action = "vm.forced_off"
			}
			return after(ctx, in.ID, action, "Could not stop it", nil, func(ctx context.Context, e *domain.Environment, _ *domain.Resource, rec func(store.Tx) error) error {
				p, _ := me(ctx)
				_, err := s.deploy.StopVM(ctx, e.ID, in.ID, p.User.Name, in.Body.Force, func(tx store.Tx, _ *domain.Deployment) error { return rec(tx) })
				return err
			})
		})

	huma.Register(s.api, huma.Operation{OperationID: "restart-vm", Method: http.MethodPost, Path: "/v1/vms/{id}/restart", Tags: tags,
		Summary: "Restart a virtual machine", Description: "Shuts it down as stop does (409 vm_ignored_stop when it does not listen; repeat with force) and starts it again. Answers once it runs. Audited as vm.restarted."},
		func(ctx context.Context, in *vmPowerIn) (*out, error) {
			return after(ctx, in.ID, "vm.restarted", "Could not restart it", map[string]string{"force": fmt.Sprint(in.Body.Force)}, func(ctx context.Context, e *domain.Environment, _ *domain.Resource, rec func(store.Tx) error) error {
				d, err := s.deploy.VMDeployment(ctx, e.ID, in.ID)
				if err != nil {
					return err
				}
				if d == nil {
					return fmt.Errorf("%w: it was never deployed; deploy it first", store.ErrConflict)
				}
				return s.deploy.RestartVM(ctx, d, in.Body.Force, rec)
			})
		})

	type vmSnapIn struct {
		ID   string `path:"id" doc:"Resource id."`
		Body struct {
			Name string `json:"name,omitempty" maxLength:"40" doc:"What it is for: \"before the upgrade\". The date is added. Empty: the date alone."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "snapshot-vm", Method: http.MethodPost, Path: "/v1/vms/{id}/snapshot", Tags: tags, DefaultStatus: http.StatusCreated,
		Summary: "Take a snapshot of a virtual machine's disk", Description: "The machine runs on. With the guest agent its file systems are held still for that moment (clean: true); without it the disk is as after a power cut. " +
			"Snapshots are on the same disk as the machine: for a copy elsewhere, make a backup. Audited as vm.snapshot_taken."},
		func(ctx context.Context, in *vmSnapIn) (*struct{ Body VMSnapshotView }, error) {
			name := strings.Trim(vmNameRe.ReplaceAllString(strings.ToLower(in.Body.Name), "-"), "-")
			name = strings.TrimPrefix(name+"-"+time.Now().UTC().Format("20060102-150405"), "-")
			var info *containerv1.CheckpointInfo
			_, err := after(ctx, in.ID, "vm.snapshot_taken", "Could not take the snapshot", map[string]string{"snapshot": name}, func(ctx context.Context, e *domain.Environment, _ *domain.Resource, rec func(store.Tx) error) error {
				ctx, cancel := context.WithTimeout(ctx, setVMSnapshotTimeout.Get(s.cfg, config.Instance))
				defer cancel()
				var err error
				if info, err = s.deploy.SnapshotVM(ctx, e.ID, in.ID, name); err != nil {
					return err
				}
				return s.st.Tx(ctx, rec)
			})
			if err != nil {
				return nil, err
			}
			return &struct{ Body VMSnapshotView }{vmSnapshotView(name, info.GetClean(), info.GetCreatedAtMs(), info.GetSizeBytes())}, nil
		})

	type snapPath struct {
		ID       string `path:"id" doc:"Resource id."`
		Snapshot string `path:"snapshot" pattern:"^[A-Za-z0-9][A-Za-z0-9-]{1,62}$" doc:"The snapshot's name."`
	}
	type vmRestoreIn struct {
		ID       string `path:"id" doc:"Resource id."`
		Snapshot string `path:"snapshot" pattern:"^[A-Za-z0-9][A-Za-z0-9-]{1,62}$" doc:"The snapshot's name."`
		Body     struct {
			Confirm string `json:"confirm,omitempty" doc:"The machine's name: everything written since the snapshot is lost."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "restore-vm-snapshot", Method: http.MethodPost, Path: "/v1/vms/{id}/snapshots/{snapshot}/restore", Tags: tags,
		Summary: "Put a virtual machine's disk back to a snapshot", Description: "Cuts its power, puts the disk back, and starts it again if it ran. One that takes longer than vm.snapshot_timeout goes on, and the answer is 409 resuming. What was written since the snapshot is lost, so it needs `confirm` with the machine's name. Audited as vm.snapshot_restored."},
		func(ctx context.Context, in *vmRestoreIn) (*out, error) {
			return after(ctx, in.ID, "vm.snapshot_restored", "Could not restore the snapshot", map[string]string{"snapshot": in.Snapshot}, func(ctx context.Context, e *domain.Environment, r *domain.Resource, rec func(store.Tx) error) error {
				if in.Body.Confirm != r.Name {
					return confirmRequired(fmt.Sprintf("Putting “%s” back to %s loses everything written to its disk since, which", r.Name, in.Snapshot), fmt.Sprintf(`{"confirm": %q}`, r.Name))
				}
				ctx, cancel := context.WithTimeout(ctx, setVMSnapshotTimeout.Get(s.cfg, config.Instance))
				defer cancel()
				return s.deploy.RestoreVM(ctx, e.ID, in.ID, in.Snapshot, rec)
			})
		})
	huma.Register(s.api, huma.Operation{OperationID: "delete-vm-snapshot", Method: http.MethodDelete, Path: "/v1/vms/{id}/snapshots/{snapshot}", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Delete a snapshot of a virtual machine", Description: "The machine's disk is not touched. Audited as vm.snapshot_deleted."},
		func(ctx context.Context, in *snapPath) (*empty, error) {
			_, err := after(ctx, in.ID, "vm.snapshot_deleted", "Could not delete the snapshot", map[string]string{"snapshot": in.Snapshot}, func(ctx context.Context, e *domain.Environment, _ *domain.Resource, rec func(store.Tx) error) error {
				if err := s.deploy.DeleteVMSnapshot(ctx, e.ID, in.ID, in.Snapshot); err != nil {
					return err
				}
				return s.st.Tx(ctx, rec)
			})
			return nil, err
		})
}

// ---- what a vm resource may say ----

// vmImageRe is an image server's alias: "debian/13/cloud". Nothing else gets
// through: no other server, no fingerprint, no options.
var vmImageRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*){1,3}$`)

type vmConfig struct {
	SizeBytes     float64  `json:"sizeBytes"`
	SSHKeys       []string `json:"sshKeys"`
	CloudInit     string   `json:"cloudInit"`
	StaticAddress bool     `json:"staticAddress"`
	Placement     any      `json:"placement"`
}

// vmDisk is the size of a machine's disk; vmSchema's default when it says none.
func vmDisk(r *domain.Resource) float64 {
	_, c := vmConfigOf(r)
	return cmp.Or(c.SizeBytes, 20*gib)
}

func vmConfigOf(r *domain.Resource) (image string, c vmConfig) {
	var sp struct {
		Source struct {
			Image string `json:"image"`
		} `json:"source"`
		Config vmConfig `json:"config"`
	}
	_ = json.Unmarshal(r.Spec, &sp) // a malformed spec reads as defaults, as everywhere
	return sp.Source.Image, sp.Config
}

// checkVM checks a vm resource as it would be after a change. was is the one
// whose machine exists (nil: none was made yet): its system stays, and its disk only grows.
func checkVM(next, was *domain.Resource) error {
	image, c := vmConfigOf(next)
	bad := func(code, title, detail string) error {
		return problem(http.StatusUnprocessableEntity, code, title, detail)
	}
	switch {
	case !vmImageRe.MatchString(image):
		return bad("vm_image", "Pick a system for the machine", fmt.Sprintf("%q is not the name of a system. Names look like debian/13/cloud: the system, its version and its variant. GET /v1/vms/images lists them, and so does the picker.", image))
	case next.HA != nil:
		return bad("vm_ha", "A machine cannot be made highly available", "Its disk is on this server only, and one disk never has two machines. What helps: scheduled backups to a bucket (its Backups tab), which restore it on another server; or run the service in containers with replicas.")
	case len(next.Files) > 0:
		return bad("vm_files", "A machine takes no files from Kild", "Kild does not reach into a machine's disk. Write files through its cloud-init (write_files), or copy them over SSH.")
	}
	if c.Placement != nil {
		return bad("vm_placement", "Machines run on the server itself", "Kild does not run virtual machines on other nodes yet. Remove config.placement.")
	}
	for i, k := range c.SSHKeys {
		if got := parseSSHKeys(k); len(got) != 1 || strings.ContainsAny(strings.TrimSpace(k), "\r\n") {
			return bad("vm_ssh_key", "That is not a public SSH key", fmt.Sprintf("Key %d does not start as one does (ssh-ed25519 AAAA…). Copy the line from your .pub file (cat ~/.ssh/id_ed25519.pub); never the private key.", i+1))
		}
	}
	if err := checkCloudInit(c.CloudInit); err != nil {
		return err
	}
	if was == nil {
		return nil
	}
	oldImage, old := vmConfigOf(was)
	made := func(what, how string) error {
		return bad("vm_made", what+" is read once, when the machine is made", fmt.Sprintf("“%s” exists already, with your data on its disk, and Kild never makes it anew. %s", was.Name, how))
	}
	switch {
	case image != oldImage:
		return made("The system", "Upgrade it from inside, or add a second machine with the other system and move over what you need.")
	case strings.TrimSpace(c.CloudInit) != strings.TrimSpace(old.CloudInit):
		return made("Cloud-init", "Make the change on its console or over SSH.")
	case !slices.Equal(c.SSHKeys, old.SSHKeys):
		return made("The list of SSH keys", "Add the key to ~/.ssh/authorized_keys on its console.")
	case c.StaticAddress != old.StaticAddress:
		return made("The static address", "Change the system's network settings on its console.")
	case vmDisk(next) < vmDisk(was):
		return bad("vm_disk_shrink", "A disk only grows", "A smaller disk would cut off data. For a smaller one, add a second machine and move over what you need.")
	}
	return nil
}

// checkCloudInit refuses what cloud-init would ignore without a word.
func checkCloudInit(text string) error {
	if text = strings.TrimSpace(text); text == "" {
		return nil
	}
	bad := func(detail string) error {
		return problem(http.StatusUnprocessableEntity, "vm_cloud_init", "Cloud-init would not read this", detail)
	}
	head, _, _ := strings.Cut(text, "\n")
	head = strings.TrimSpace(head)
	switch {
	case head == "#cloud-config":
		var doc map[string]any
		if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
			return bad("Its YAML is wrong: " + strings.TrimPrefix(err.Error(), "yaml: ") + ". Check the indentation of that line (spaces, never tabs).")
		}
	case strings.HasPrefix(head, "#!"), strings.HasPrefix(head, "#include"), strings.HasPrefix(head, "## template:"), strings.HasPrefix(head, "#cloud-config-archive"),
		strings.HasPrefix(strings.ToLower(head), "content-type: multipart/"):
	default:
		return bad("Its first line has to say what it is: #cloud-config for a YAML document, or #!/bin/sh for a script.")
	}
	return nil
}

// checkVMStage is checkVM for a staged create (cur nil) or update of a machine.
func (s *Server) checkVMStage(ctx context.Context, tx store.Ops, envID, id string, next *domain.Resource) error {
	if next == nil || next.Kind != domain.KindVM {
		return nil
	}
	if len(next.Variables) > 0 || len(next.SharedVariables) > 0 {
		return problem(http.StatusUnprocessableEntity, "vm_variables", "A machine takes no variables", "Nothing inside a virtual machine would read them. Write what it needs in its cloud-init, or on its console.")
	}
	if len(next.Volumes) > 0 {
		return problem(http.StatusUnprocessableEntity, "vm_volumes", "A machine mounts no volumes", "It has a disk of its own. Make that larger in Settings → Resources.")
	}
	var was *domain.Resource
	ran, err := s.deploy.VMRan(ctx, tx, envID, id, "")
	if err != nil {
		return err
	}
	if ran {
		head, err := tx.GetRevision(ctx, envID, 0)
		if err != nil {
			return err
		}
		was = head.Document.Resources[id]
	}
	return checkVM(next, was)
}

// vmProblems is checkVMStage for the machines of a project file.
func (s *Server) vmProblems(ctx context.Context, ops store.Ops, envID string, body *iac.Body, doc *domain.Document) ([]iac.Problem, error) {
	var out []iac.Problem
	for id, r := range doc.Resources {
		if r == nil || r.Kind != domain.KindVM {
			continue
		}
		var pr *Problem
		if err := s.checkVMStage(ctx, ops, envID, id, r); errors.As(err, &pr) {
			key := r.Name
			for k, b := range body.Resources {
				if b != nil && cmp.Or(b.Name, k) == r.Name {
					key = k
				}
			}
			out = append(out, iac.Problem{Path: "/resources/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(key) + "/spec", Message: pr.Title + ". " + pr.Detail})
		} else if err != nil {
			return nil, err
		}
	}
	return out, nil
}
