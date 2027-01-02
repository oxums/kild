package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/dustin/go-humanize"

	"github.com/oxums/kild/core/activator"
	"github.com/oxums/kild/core/activity"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/hostmem"
	"github.com/oxums/kild/core/logmark"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/store"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	"github.com/oxums/kild/gen/kild/container/v1/containerv1connect"
	networkv1 "github.com/oxums/kild/gen/kild/network/v1"
)

// deploy starts the replicas, waits for them to be healthy and cuts over.
// Re-running it after a crash is safe: Apply and Attach are idempotent per
// workload id, so it picks up the replicas that already exist.
func (e *Engine) deploy(ctx context.Context, d *domain.Deployment, snap *Snapshot) error {
	if d.State == domain.DeployDeploying {
		if snap.Back != nil { // it went from node to node, and gives them back (place_nodes.go)
			return e.goBack(ctx, d, snap)
		}
		if waits, err := e.waitsForUpdate(ctx, d); waits || err != nil {
			return err
		}
	}
	if held, err := e.holdIfPaused(ctx, d, snap); held || err != nil { // the service is paused: built, not started (pause.go)
		return err
	}
	// A point in time, where wanted (travel_seam.go).
	e.beforeStart(ctx, d, snap)
	if isolate(snap) { // runs on its function runner (function_seam.go)
		return e.deployIsolate(ctx, d, snap)
	}
	if isVM(snap) {
		return e.deployVM(ctx, d, snap)
	}
	if refused, err := e.settleForeign(ctx, d, snap); err != nil { // a backend that is a cluster of its own (foreign.go)
		return err
	} else if refused != "" {
		_, err := e.fail(ctx, d, domain.DeployFailed, refused)
		return err
	}
	cfg := specOf(snap.Resource).Config
	if strings.TrimSpace(cfg.CronSchedule) != "" {
		if err := e.settleHeaps(ctx, d, snap); err != nil { // what its programs are told (memory_runtimes.go)
			return err
		}
		return e.schedule(ctx, d, snap)
	}
	c, err := e.comps.Container(snap.Bindings[KindContainer])
	if err != nil {
		return err
	}
	n := e.releaseReplicas(ctx, d, snap, cfg.replicas()) // a canary starts with its share (release_machine.go)
	if n > 1 && len(snap.Volumes) > 0 {                  // before what serves now is stopped for it
		_, err := e.fail(ctx, d, domain.DeployFailed, fmt.Sprintf("This service has %d replicas and the volume %s, but only one replica may write a volume. "+
			"Set replicas to 1 in the service's settings, or detach the volume, and deploy again.", n, snap.Volumes[0].Name))
		return err
	}
	if cfg.places().Each && len(snap.Volumes) > 0 {
		_, err := e.fail(ctx, d, domain.DeployFailed, fmt.Sprintf("This service runs on each node and has the volume %s, but a volume is on one node only. "+
			"Choose that one node in the service's settings (Replicas), or detach the volume, and deploy again.", snap.Volumes[0].Name))
		return err
	}
	set := func() []int { // the replicas that start now
		if e.rooted(snap) {
			return e.replicaSet(d.ID, cfg) // replicas.go
		}
		return e.firstN(d.ID, n)
	}
	placed := func() (bool, error) { // which machine each replica runs on (place.go); false: it waits for one
		held, err := e.place(ctx, d, snap, n)
		if err == nil && held != "" {
			err = e.holdForNode(ctx, d, held)
		}
		return held == "", err
	}
	if ok, err := placed(); err != nil || !ok { // before anything of what serves now is stopped
		return err
	}
	if err := e.settleHeaps(ctx, d, snap); err != nil {
		return err
	}
	d, ok, err := e.preDeploy(ctx, d, snap)
	if err != nil || !ok {
		return err
	}
	old, was, err := e.goesFrom(ctx, d, snap)
	if err != nil {
		return err
	}
	if old != nil || d.State == domain.DeployDeploying && len(e.liveOf(d.ID)) > 0 {
		return e.rollNodes(ctx, c, d, snap, was, old) // place_nodes.go
	}
	// A volume cannot be mounted twice: stop the previous deployment first (docs/03 "Volumes force stop-before-start").
	// Nor can two have one GPU, and there may be no other.
	makeRoom := func() error {
		cards, err := e.cardsFromOld(ctx, d, snap)
		if err != nil || len(snap.Volumes) == 0 && !cards {
			return err
		}
		return e.stopPrevious(ctx, d, snap, cards)
	}
	if err := makeRoom(); err != nil {
		return err
	}
	if msg, err := e.startReplicas(ctx, c, d, snap, set(), false); err != nil || msg != "" {
		if msg != "" {
			_, ferr := e.fail(ctx, d, domain.DeployFailed, msg)
			return ferr
		}
		return err
	}
	if err := e.callHook(ctx, "deploying.applied", d.ID); err != nil {
		return err
	}
	e.sayHealth(d, snap)
	to, msg, err := e.waitReady(ctx, c, d, snap, set())
	for errors.Is(err, errNodeLost) { // a machine went away while its replica started
		e.logs(d.ResourceID, d.ID, "system", logmark.Step(sentence(err.Error())+": placing its replicas again"))
		if ok, err := placed(); err != nil || !ok {
			return err
		}
		if err := makeRoom(); err != nil {
			return err
		}
		if msg, err := e.startReplicas(ctx, c, d, snap, set(), false); err != nil {
			return err
		} else if msg != "" {
			_, err := e.fail(ctx, d, domain.DeployFailed, msg)
			return err
		}
		to, msg, err = e.waitReady(ctx, c, d, snap, set())
	}
	if err != nil {
		return err
	}
	if to != domain.DeployActive {
		e.cleanup(context.WithoutCancel(ctx), d, snap)
		_, err := e.failOn(ctx, d, snap.Node, to, msg)
		return err
	}
	if cfg.HealthcheckPath != "" && snap.Port > 0 && snap.Resource.Kind == domain.KindService {
		e.logs(d.ResourceID, d.ID, "system", "Health check passed")
	}
	e.logs(d.ResourceID, d.ID, "system", logmark.Step("Healthy: switching traffic to this deployment"))
	if err := e.callHook(ctx, "deploying.healthy", d.ID); err != nil {
		return err
	}
	if err := e.goLive(ctx, d, snap); err != nil { // rolling cutover, or a blue-green or canary release (D196)
		return err
	}
	e.fetchStandby(d, snap)
	return nil
}

// sayHealth says in the log what the start of d waits for.
func (e *Engine) sayHealth(d *domain.Deployment, snap *Snapshot) {
	cfg := specOf(snap.Resource).Config
	if cfg.HealthcheckPath != "" && snap.Port > 0 && snap.Resource.Kind == domain.KindService {
		e.logs(d.ResourceID, d.ID, "system", logmark.Health(e.healthTimeout(snap), 0, fmt.Sprintf("Waiting for %s on port %d to answer 200 (up to %s)", cfg.HealthcheckPath, snap.Port, e.healthTimeout(snap))))
	} else if cfg.HealthcheckCommand != "" {
		e.logs(d.ResourceID, d.ID, "system", logmark.Health(e.healthTimeout(snap), 0, fmt.Sprintf("Waiting for its health command to pass (up to %s)", e.healthTimeout(snap))))
	}
}

func (e *Engine) callHook(ctx context.Context, step, id string) error {
	if e.hook == nil {
		return nil
	}
	return e.hook(ctx, step, id)
}

// validate asks the backend for errors before anything starts (contract Validate).
func (e *Engine) validate(ctx context.Context, c containerv1connect.ContainerServiceClient, spec *containerv1.WorkloadSpec, login *containerv1.ImageAuth) string {
	res, err := c.Validate(ctx, connect.NewRequest(&containerv1.ValidateRequest{Spec: spec, ImageAuth: login}))
	if err != nil {
		return "" // Apply reports it
	}
	var msgs, plain []string
	for _, d := range res.Msg.GetDiagnostics().GetErrors() {
		msgs, plain = append(msgs, strings.TrimSpace(d.Path+": "+d.Message)), append(plain, d.Message)
	}
	if len(msgs) == 0 {
		return ""
	}
	if spec.Vm != nil { // its messages are for people, and the paths are the contract's
		return "The machine cannot start with these settings: " + strings.Join(plain, "; ") + ". Deploy again after that."
	}
	return "The container backend cannot run this service: " + strings.Join(msgs, "; ") + ". Change the setting named above and deploy again."
}

// attach joins a workload to the environment's private network (replica
// >= 0: under the service's hostname aliases; a cron run: none) and returns
// where the backend joins it, and the attachment id.
func (e *Engine) attach(ctx context.Context, d *domain.Deployment, snap *Snapshot, wid string, replica int) (*containerv1.NetworkJoin, string, error) {
	if replica >= 0 {
		e.lb.forget(wid) // a (re)started replica is judged afresh
	}
	return e.attachAs(ctx, d, snap, wid, e.namesOf(d, snap, replica, true), false)
}

// attachAs is attach with explicit aliases (Attach is idempotent per workload and updates them). shut: with shutOut
// instead of the project's policy.
func (e *Engine) attachAs(ctx context.Context, d *domain.Deployment, snap *Snapshot, wid string, aliases []string, shut bool) (*containerv1.NetworkJoin, string, error) {
	if snap.Foreign && len(aliases) > 0 {
		return &containerv1.NetworkJoin{Hostname: snap.Hostname}, "", nil // the cluster's DNS answers for the name (foreign.go)
	}
	id := snap.Bindings[KindNetwork]
	if id == "" {
		return nil, "", nil // no network component: the backend's default networking
	}
	node, err := e.nodeFor(wid) // its machine's own network, and way out (place.go)
	if err != nil {
		return nil, "", err
	}
	ctx = OnNode(ctx, node)
	n, err := e.comps.Network(e.instanceFor(wid, id))
	if err != nil {
		return nil, "", err
	}
	cfg := specOf(snap.Resource).Config
	var egress *networkv1.EgressPolicy
	if shut {
		egress = shutOut
	} else if EgressPolicy != nil { // seam: allow-lists and egress paths (core/egress, D89)
		if egress, err = EgressPolicy(ctx, snap.ProjectID, d.EnvironmentID, snap.Resource); err != nil {
			return nil, "", err
		}
	}
	var nw *networkv1.Network
	var att *networkv1.Attachment
	attach := func() error {
		ens, err := n.EnsureNetwork(ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{
			Id: d.EnvironmentID, ProjectId: snap.ProjectID, EnvironmentId: d.EnvironmentID, Ipv4: true}}))
		if err != nil {
			return err
		}
		nw = ens.Msg.Network
		req := &networkv1.AttachRequest{NetworkId: d.EnvironmentID, WorkloadId: wid, Aliases: aliases, Kind: networkv1.AttachmentKind_ATTACHMENT_KIND_NETNS, Egress: egress,
			PreferLocal: snap.Resource.InHA(domain.HAProxy, domain.HAReader)}
		if cfg.IngressLimit > 0 || cfg.EgressLimit > 0 {
			req.Limits = &networkv1.Limits{IngressBps: uint64(max(cfg.IngressLimit, 0)), EgressBps: uint64(max(cfg.EgressLimit, 0))}
		}
		res, err := n.Attach(ctx, connect.NewRequest(req))
		if err == nil {
			att = res.Msg.Attachment
			e.egress.note(wid, egressKey(egress))
			if snap.Hostname != "" {
				e.lb.called(wid, aliases)
			}
		}
		return err
	}
	if moving(ctx) != "" { // a move has its own tries, and the service is down meanwhile: do not wait out the budget on a machine that died
		err = attach()
	} else {
		err = retryUnavailable(ctx, e.retry(snap), attach)
	}
	if err != nil {
		return nil, "", err
	}
	if att.GetNetnsPath() == "" {
		return nil, at(node, att.GetId()), nil // a backend that takes a tap or a foreign attachment: nothing to join here
	}
	// The seam between net/* and c/*: the attachment exists before the
	// workload, which joins its namespace and resolves through the gateway.
	join := &containerv1.NetworkJoin{NetnsPath: att.GetNetnsPath()}
	if nw.GetDns() != "" {
		join.DnsServers = []string{nw.GetDns()}
	} else {
		for _, gw := range []string{nw.GetGatewayIpv4(), nw.GetGatewayIpv6()} {
			if gw != "" {
				join.DnsServers = append(join.DnsServers, gw)
			}
		}
	}
	if snap.Hostname != "" {
		join.Hostname = snap.Hostname
	}
	return join, at(node, att.GetId()), nil
}

// waitReady polls the replicas until all run and pass their health check,
// one exits or fails, or the health check timeout passes. snap.Node is then
// the machine of the replica that failed, or that was not ready. set are the
// indexes of those it waits for; others are not its business (snap.watch).
func (e *Engine) waitReady(ctx context.Context, c containerv1connect.ContainerServiceClient, d *domain.Deployment, snap *Snapshot, set []int) (domain.DeploymentState, string, error) {
	n := len(set) - e.waiting(d.ID, set) // they start when there is a machine for them
	other := func(w *containerv1.Workload) bool {
		i, err := strconv.Atoi(w.Spec.GetLabels()[LabelReplica])
		return w.Spec.GetLabels()[LabelCron] != "" || err == nil && !slices.Contains(set, i)
	}
	timeout, prep := e.healthTimeout(snap)+snap.back, e.prepareTimeout(snap)
	// Pulling and preparing an image is not part of the health check: its
	// timeout starts once every replica runs.
	prepDeadline, deadline := time.Now().Add(prep), time.Time{}
	cfg := specOf(snap.Resource).Config
	every, started, lastNote := e.progressEvery(snap), time.Now(), time.Now()
	most := e.progressMax(snap)
	ready, running := 0, 0
	said := "" // what the backend says of a replica that does not run yet
	pw := e.watchPull(d, snap)
	defer e.endPull(d, snap, pw.t)
	pulling, stage := false, ""
	moved, was := time.Now(), "" // when it last got further
	snap.Node = ""
	if e.fleet.On() {
		if all := e.nodesOf(d.ID); len(all) == 1 {
			snap.Node = all[0]
		}
	}
	for {
		res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelDeployment: d.ID}}))
		if err != nil && !unavailable(err) {
			return "", "", err
		}
		if err == nil {
			if len(res.Msg.Workloads) == 0 && d.State != domain.DeployPaused { // removed while they started. After a pause none comes back, and how they ended may go unseen
				if cur, err := e.st.GetDeployment(ctx, d.ID); err == nil && cur.State == domain.DeployPaused {
					return domain.DeployPaused, "The service was paused before it ran again", nil
				} else if err == nil && d.State == domain.DeployActive && cur.State != domain.DeployActive {
					return cur.State, "Another deployment took over before it ran again", nil
				}
			}
			if snap.watch != nil {
				byID := map[string]*containerv1.Workload{}
				for _, w := range res.Msg.Workloads {
					if w.Spec.GetLabels()[LabelCron] == "" {
						byID[w.WorkloadId] = w
					}
				}
				if why := snap.watch(byID); why != "" {
					return domain.DeployCrashed, why, nil
				}
			}
			res.Msg.Workloads = slices.DeleteFunc(res.Msg.Workloads, other)
			var pulls []*containerv1.ImagePull
			creating := false
			for _, w := range res.Msg.Workloads {
				if w.Pull != nil {
					pulls = append(pulls, w.Pull)
				}
				creating = creating || w.State == containerv1.WorkloadState_WORKLOAD_STATE_CREATING
			}
			pulling, stage = e.observePull(d, pw, pulls, time.Now()), ""
			if st, ok := pw.t.state(); ok && st.Phase == PullDone {
				stage = stageStarting
				if creating {
					stage = stageCreating
				}
			}
			ready, running, said = 0, 0, ""
			late := false
			for _, w := range res.Msg.Workloads {
				if e.fleet.On() && (!late || stopped(w)) { // the first that is not ready, or the one that failed
					node, _ := on(w.Handle)
					snap.Node = nodeName(node)
					late = w.State != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING || w.Health == containerv1.Health_HEALTH_UNHEALTHY || w.Health == containerv1.Health_HEALTH_STARTING
				}
				if Silent(w) {
					if err := e.lostNode(w); err != nil {
						return "", "", err
					}
				}
				switch w.State {
				case containerv1.WorkloadState_WORKLOAD_STATE_PENDING, containerv1.WorkloadState_WORKLOAD_STATE_CREATING:
					said = firstOf(said, w.Message)
				case containerv1.WorkloadState_WORKLOAD_STATE_FAILED:
					if st, ok := pw.t.state(); ok && st.Phase == PullFailed {
						return domain.DeployFailed, "Could not pull " + st.Image + ": " + firstOf(st.Error, w.Message), nil // the backend's message says how to fix it
					}
					if w.Message != "" { // the backend's message says what failed and how to fix it
						return domain.DeployFailed, "Could not start: " + strings.TrimSuffix(w.Message, ".") + ".", nil
					}
					return domain.DeployFailed, "Could not start: the backend reported a failure without saying why. Check the deploy logs above, the image name and that the registry is reachable.", nil
				case containerv1.WorkloadState_WORKLOAD_STATE_EXITED:
					if isVM(snap) {
						return domain.DeployCrashed, "The machine went off while it started. Start it again with its console open to see why (its menu → Console).", nil
					}
					e.readLogs(ctx, snap.Bindings[KindContainer], w) // its own lines first, then what is said about them
					said := e.lastWords(ctx, c, d, snap, w)          // before cleanup deletes it with its output
					if w.OomKilled {
						return domain.DeployCrashed, oomText(w, cfg.MemoryLimit) + " while starting." + said + " Raise memoryLimit (or Kill at) in Settings → Resources.", nil
					}
					if hint := e.permHintFor(ctx, c, w, snap); hint != "" {
						return domain.DeployCrashed, fmt.Sprintf("Exited with code %d while starting.%s", w.ExitCode, hint), nil
					}
					return domain.DeployCrashed, fmt.Sprintf("Exited with code %d while starting.%s Check the deploy logs above; %s is the usual cause.", w.ExitCode, said, exitCause(snap)), nil
				case containerv1.WorkloadState_WORKLOAD_STATE_RUNNING:
					running++
					if w.Health == containerv1.Health_HEALTH_HEALTHY || w.Health == containerv1.Health_HEALTH_UNSPECIFIED {
						ready++
					}
				}
			}
			if running >= n && deadline.IsZero() {
				deadline = time.Now().Add(timeout)
			}
			switch st, _ := pw.t.state(); {
			case pulling && st.Phase != PullResolving: // resolving may turn out to be here already
				e.wakeStep(ctx, d, activator.StepPull, st.DoneBytes, st.TotalBytes)
			case running >= n:
				e.wakeStep(ctx, d, activator.StepHealth, 0, 0)
			case !pulling:
				e.wakeStep(ctx, d, activator.StepStart, 0, 0)
			}
			if ready >= n && e.listening(ctx, d, snap, set, timeout-time.Until(deadline)) {
				return domain.DeployActive, "", nil
			}
			if now := fmt.Sprint(running, ready, pulling, stage); now != was {
				moved, was = time.Now(), now
			}
		}
		if deadline.IsZero() {
			if time.Now().After(prepDeadline) {
				if isVM(snap) {
					return domain.DeployFailed, fmt.Sprintf("The machine was not made within %s (Incus was still downloading its system, or writing it to the disk). The download goes on: deploy again in a while. "+
						"On a slow connection, raise deploy.start.prepare_timeout in Settings → Deploy.", prep), nil
				}
				if st, ok := pw.t.state(); ok && pulling {
					return domain.DeployFailed, fmt.Sprintf("The image was still being pulled after %s (%s of %s %s). The registry or this server's connection is slow: "+
						"raise deploy.start.prepare_timeout in Settings → Deploy, or pull it on the server ahead of time (`kild agent images pull %s` with c/container, `docker pull %s` with c/docker) and deploy again.",
						prep, humanize.Bytes(st.DoneBytes), humanize.Bytes(st.TotalBytes), st.Phase, st.Image, st.Image), nil
				}
				if said != "" && snap.Foreign { // no machine of the cluster has room, a volume that cannot be made...
					return domain.DeployFailed, fmt.Sprintf("It did not start within %s: %s. If it only needs longer, raise deploy.start.prepare_timeout in Settings → Deploy.", prep, strings.TrimSuffix(said, ".")), nil
				}
				return domain.DeployFailed, fmt.Sprintf("The image was not ready to start within %s (still pulling it or preparing its files). "+
					"Check the deploy logs above for the slow step, or raise deploy.start.prepare_timeout in Settings → Deploy.", prep), nil
			}
		} else if time.Now().After(deadline) {
			if cfg.HealthcheckPath != "" && snap.Port > 0 {
				return domain.DeployFailed, fmt.Sprintf("Health check failed: %s on port %d did not answer 200 within %s. Make the app listen on $PORT (%d) and answer 200 there, "+
					"or change healthcheckPath or healthcheckTimeout in Settings → Deploy.", cfg.HealthcheckPath, snap.Port, timeout, snap.Port), nil
			}
			if cfg.HealthcheckCommand != "" {
				return domain.DeployFailed, fmt.Sprintf("Health check failed: its health command (%s) did not pass within %s. Check the deploy logs for why it isn't ready, "+
					"or change healthcheckCommand or healthcheckTimeout in Settings.", cfg.HealthcheckCommand, timeout), nil
			}
			if ready >= n { // a function's container runs, its server does not answer yet (listening)
				return domain.DeployFailed, fmt.Sprintf("The function did not listen on port %d within %s. Its logs say what it waits for; make its start faster, or raise the start limit of its language in Settings → Components → Source functions, "+
					"or healthcheckTimeout in Settings → Deploy for this function alone.", snap.Port, timeout), nil
			}
			return domain.DeployFailed, fmt.Sprintf("The service did not start within %s. Raise healthcheckTimeout in Settings → Deploy if it needs longer.", timeout), nil
		}
		if every > 0 && time.Since(lastNote) >= every {
			lastNote, every = time.Now(), nextGap(every, most)
			healthLeft := time.Duration(0)
			if !deadline.IsZero() {
				healthLeft = time.Until(deadline)
			}
			if !pulling { // a pull shows its own progress (the deployment's pull card)
				note := waitNote(running, ready, n, time.Since(started), time.Until(prepDeadline), healthLeft, cfg.HealthcheckPath, snap.Port, stage)
				if !deadline.IsZero() {
					note = logmark.Health(healthLeft, timeout, note) // the bar carries on from the line before
				}
				e.logs(d.ResourceID, d.ID, "system", logmark.Step(note)) // no-op when Health marked it
			}
		}
		// A tenth of the wait so far: a quick start is seen at once, a slow one costs few reads.
		if !sleep(ctx, min(e.poll(snap), max(setPollFirst.Get(e.cfg, config.Instance), time.Since(moved)/10))) {
			return "", "", ctx.Err()
		}
	}
}

func bytesStr(b float64) string {
	if b <= 0 {
		return "none"
	}
	return fmt.Sprintf("%.0f MiB", b/(1<<20))
}

// cutover makes d the serving deployment: Active, and every other serving
// deployment of the resource Draining with its stop scheduled after the
// overlap, in one transaction; then the routes follow.
func (e *Engine) cutover(ctx context.Context, d *domain.Deployment, snap *Snapshot, msg string) error {
	overlap := e.overlap(snap, d.EnvironmentID)
	msg = e.firstListen(ctx, d, snap, msg) // a process that runs is not an app that answers yet
	err := e.st.Tx(ctx, func(tx store.Tx) error {
		if _, err := e.transitionTx(ctx, tx, d, domain.DeployActive, "", msg); err != nil {
			return err
		}
		list, err := tx.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID,
			States: []domain.DeploymentState{domain.DeployActive, domain.DeploySleeping, domain.DeployPaused}}, store.Page{Limit: 100})
		if err != nil {
			return err
		}
		for _, o := range list.Items {
			if o.ID != d.ID {
				if err := e.retire(ctx, tx, o, overlap, "Replaced by "+d.ID); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := e.syncRoutes(ctx, ""); err != nil {
		e.log.Warn("routes after cutover (the route loop retries)", "deployment", d.ID, "err", err)
		e.routes.request()
	}
	return nil
}

// stopPrevious drains the resource's serving deployments now, without
// overlap (for services with volumes). One without a volume is not in the way:
// it serves until the new one does, as for any other service. cards: one with a
// GPU is, since the new one waits for it.
func (e *Engine) stopPrevious(ctx context.Context, d *domain.Deployment, snap *Snapshot, cards bool) error {
	list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID,
		States: []domain.DeploymentState{domain.DeployActive, domain.DeploySleeping, domain.DeployPaused, domain.DeployDraining}}, store.Page{Limit: 100})
	if err != nil {
		return err
	}
	what, why := "volume", "This service has a volume"
	if len(snap.Volumes) == 0 {
		what, why = "GPU", "No other GPU is free for the new version"
	}
	said := false
	for _, o := range list.Items {
		if was := ReadSnapshot(o); o.ID == d.ID || len(was.Volumes) == 0 && (!cards || e.gpuOf(&was).Count == 0) { // the first: a paused deployment being resumed
			continue
		}
		if !said {
			said = true
			e.logs(d.ResourceID, d.ID, "system", logmark.Step(why+": stopping the previous deployment before starting the new one (a short gap is expected)"))
		}
		if o.State != domain.DeployDraining {
			if err := e.st.Tx(ctx, func(tx store.Tx) error { return e.retire(ctx, tx, o, 0, "Stopping before "+d.ID+" ("+what+")") }); err != nil {
				return err
			}
			if o, err = e.st.GetDeployment(ctx, o.ID); err != nil {
				return err
			}
		}
		if err := e.drain(ctx, o); err != nil {
			return err
		}
	}
	return nil
}

// drainJob stops a replaced deployment once its overlap ended.
func (e *Engine) drainJob(ctx context.Context, job *domain.Job) error {
	a, err := parseArgs(job)
	if err != nil {
		return err
	}
	ctx = store.WithActor(ctx, "system")
	d, err := e.st.GetDeployment(ctx, a.DeploymentID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return e.drain(ctx, d)
}

// drain takes d out of the routes, waits for the router to settle, stops
// its workloads (SIGTERM, then SIGKILL after the grace period), deletes them
// and marks it Removed. Each part is idempotent. One that workflow runs still
// need is put to rest instead (hold.go).
func (e *Engine) drain(ctx context.Context, d *domain.Deployment) error {
	if d.State.Terminal() {
		return nil
	}
	if Kept(d) { // hold.go
		if stop, err := e.down(ctx, d.EnvironmentID, d.ResourceID); err != nil || stop == nil {
			return err
		}
		return e.restOld(ctx, d.EnvironmentID, d.ResourceID)
	}
	if d.State != domain.DeployDraining {
		var err error
		if d, err = e.transition(ctx, d, domain.DeployDraining, stepStopping, "Stopping"); err != nil {
			return err
		}
	}
	snap := ReadSnapshot(d)
	e.stopWake(ctx, d.ID) // it would start what is stopped here
	if err := e.callHook(ctx, "draining", d.ID); err != nil {
		return err
	}
	again := d.Step == stepFinishing
	if d.Step != stepStopping && d.Step != stepEnding && !again {
		step, msg, said := stepStopping, msgStopping, "Out of the routes: no new requests reach this deployment; stopping it"
		if e.keepable(&snap) {
			step, msg, said = stepFinishing, msgFinishing, "Out of the routes: no new requests reach this deployment. The workflow steps that run in it may end"
		}
		if ok, err := e.setStep(ctx, d, step, msg); err != nil {
			return err
		} else if !ok { // another drain of it was faster
			if d, err = e.st.GetDeployment(ctx, d.ID); err != nil {
				return err
			}
			return e.drain(ctx, d)
		}
		if err := e.syncRoutes(ctx, firstOf(snap.Bindings[KindIngress], "-")); err != nil {
			// Never SIGTERM a deployment the router may still send requests to.
			return fmt.Errorf("take %s out of the routes: %w", d.ID, err)
		}
		e.logs(d.ResourceID, d.ID, "system", logmark.Step(said))
		if !sleep(ctx, setSettle.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID))) {
			return ctx.Err()
		}
	} else if err := e.syncRoutes(ctx, firstOf(snap.Bindings[KindIngress], "-")); err != nil {
		return fmt.Errorf("take %s out of the routes: %w", d.ID, err) // resumed after a crash: make sure first
	}
	if err := e.callHook(ctx, "draining.unrouted", d.ID); err != nil {
		return err
	}
	if d.Step == stepFinishing {
		if ends, err := e.finish(ctx, d, &snap, again); err != nil || !ends {
			return err
		}
	}
	if err := e.stopWorkloads(ctx, d, &snap, nil); err != nil {
		return err
	}
	e.dropKept(ctx, d, &snap)
	said := "Stopped"
	if d.Step == stepEnding {
		said = "Removed: no workflow run needs this version any more"
	}
	if _, err := e.transition(ctx, d, domain.DeployRemoved, "", "Stopped"); err != nil && !errors.Is(err, store.ErrConflict) {
		return err
	}
	e.logs(d.ResourceID, d.ID, "system", said)
	e.releaseRemoved(ctx, d)
	return nil
}

// stopWorkloads stops and deletes a deployment's workloads (those matching
// keep are left), then detaches them from the network.
func (e *Engine) stopWorkloads(ctx context.Context, d *domain.Deployment, snap *Snapshot, keep func(*containerv1.Workload) bool) (err error) {
	if isVM(snap) {
		return e.leaveVM(ctx, d, snap) // its disk is the user's data (vm_seam.go)
	}
	if snap.Bindings[KindContainer] == "" {
		return nil
	}
	kept, err := e.stopThem(ctx, d, snap, keep)
	if err != nil {
		return err
	}
	if err := e.detach(ctx, d, snap, keep == nil); err != nil {
		return afterStopError{err}
	}
	if keep == nil {
		e.sleep.dropFrozen(d.ID)
	}
	if err := e.forgetPlaces(ctx, d.ID, func(wid string) bool { return kept[wid] || e.keepsCards(d, snap) }); err != nil {
		return afterStopError{err}
	}
	return nil
}

// stopThem is the part of stopWorkloads that ends processes: their names on the
// network and their places stay. kept are those it left.
func (e *Engine) stopThem(ctx context.Context, d *domain.Deployment, snap *Snapshot, keep func(*containerv1.Workload) bool) (kept map[string]bool, err error) {
	cid := snap.Bindings[KindContainer]
	c, err := e.comps.Container(cid)
	if err != nil {
		return nil, err
	}
	grace := e.stopGrace(d, snap)
	kept = map[string]bool{}
	runs := map[string]bool{}
	list := func() ([]*containerv1.Workload, error) {
		res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelDeployment: d.ID}}))
		if err != nil {
			return nil, err
		}
		var out []*containerv1.Workload
		for _, w := range res.Msg.Workloads {
			switch {
			case keep != nil && keep(w):
				kept[w.WorkloadId] = true
			case runs[w.WorkloadId]:
			case !Silent(w): // else its machine does it when it is back: nothing puts the workload there any more (place_lost.go)
				out = append(out, w)
			}
		}
		return out, nil
	}
	e.sleep.hurry(d.ID, 1) // nobody takes memory from it while it ends (memory_move.go)
	defer e.sleep.hurry(d.ID, -1)
	ws, err := list()
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(ws, func(w *containerv1.Workload) bool { return w.PausedAtMs != 0 }) {
		if out := e.inSwapOf(ctx, d.ID, cid); out > 0 { // what it does to end well (a dump, a last flush) needs that back first
			grace += e.comesBack(out)
			e.logs(d.ResourceID, d.ID, "system", fmt.Sprintf("Gets up to %s to stop, since %s of its memory is in swap", shortDur(grace.Round(time.Second)), hostmem.Size(out)))
		}
	}
	// One that cannot be stopped does not keep the others from it, nor from being cleaned
	// up: when the deployment runs on after this, one that is there and ended has crashed.
	var failed error
	for _, w := range ws {
		if !stopped(w) {
			if _, err := c.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: w.Handle, GracePeriodMs: uint32(grace.Milliseconds())})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
				failed, runs[w.WorkloadId] = err, true
			}
		}
	}
	ws = slices.DeleteFunc(ws, func(w *containerv1.Workload) bool { return runs[w.WorkloadId] })
	refused := false
	defer func() {
		if err != nil && !refused {
			err = afterStopError{err}
		}
	}()
	if ws, err = e.awaitEnd(ctx, snap, grace, ws, list); err != nil {
		return nil, err
	}
	e.readLogs(ctx, cid, ws...)
	for _, w := range ws {
		if _, err := c.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: w.Handle})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
			return nil, err
		}
		if err := e.releaseMounts(ctx, snap, w); err != nil {
			return nil, err
		}
	}
	if failed != nil {
		refused = true
		return nil, failed
	}
	return kept, nil
}

// awaitEnd waits for ws, which were told to stop, to end, and returns how they
// are then. The backend kills them after the grace period; it waits a little past it.
func (e *Engine) awaitEnd(ctx context.Context, snap *Snapshot, grace time.Duration, ws []*containerv1.Workload, list func() ([]*containerv1.Workload, error)) ([]*containerv1.Workload, error) {
	deadline := time.Now().Add(grace + 4*e.poll(snap))
	for slices.ContainsFunc(ws, func(w *containerv1.Workload) bool { return !stopped(w) }) && time.Now().Before(deadline) && sleep(ctx, e.poll(snap)) {
		var err error
		if ws, err = list(); err != nil {
			return nil, err
		}
	}
	return ws, nil
}

// afterStopError is what went wrong in stopWorkloads after a stop was accepted: all of it has ended or is about to, or a part of it.
type afterStopError struct{ error }

func (e afterStopError) Unwrap() error { return e.error }

func stopped(w *containerv1.Workload) bool {
	return w.State == containerv1.WorkloadState_WORKLOAD_STATE_EXITED || w.State == containerv1.WorkloadState_WORKLOAD_STATE_FAILED
}

// ending reports whether a workload has ended or was told to.
func ending(w *containerv1.Workload) bool {
	return stopped(w) || w.State == containerv1.WorkloadState_WORKLOAD_STATE_STOPPING
}

// detach removes the deployment's network attachments (all of them, or only the cron runs').
func (e *Engine) detach(ctx context.Context, d *domain.Deployment, snap *Snapshot, all bool) error {
	if !all {
		return nil
	}
	return e.detachThese(ctx, d, snap, func(wid string) bool { return strings.HasPrefix(wid, d.ID+"-") })
}

// cleanup removes what a failed deployment started (best effort; the
// supervisor deletes anything left as an orphan).
func (e *Engine) cleanup(ctx context.Context, d *domain.Deployment, snap *Snapshot) (gone bool) {
	err := e.stopWorkloads(ctx, d, snap, nil)
	if err != nil {
		e.log.Warn("clean up failed deployment", "deployment", d.ID, "err", err)
	}
	return err == nil
}

// ---- restart ----

// setRestartAtOnce is for restarts somebody asked for; a replica that failed is restarted by itself.
var setRestartAtOnce = config.NewInt("deploy.restart.at_once", 1,
	config.Desc("Restart replicas at once", "How many replicas of a service restart at the same time when somebody restarts it. The others answer meanwhile. As many as it has: all at once, which is faster and has a gap."),
	config.Range(1, 1000), scoped)

// restartJob gives a running deployment fresh processes: each replica is
// stopped and applied again from its spec, then must become healthy.
func (e *Engine) restartJob(ctx context.Context, job *domain.Job) error {
	a, err := parseArgs(job)
	if err != nil {
		return err
	}
	ctx = store.WithActor(ctx, "system")
	d, err := e.st.GetDeployment(ctx, a.DeploymentID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	e.markRestarting(d.ResourceID, 1)
	e.askedRestart(d.ResourceID, false)
	defer func() {
		e.markRestarting(d.ResourceID, -1)
		e.askedRestart(d.ResourceID, false) // loadRestarts may have been slower than this job
		ctx := context.WithoutCancel(ctx)
		if cur, err := e.st.GetDeployment(ctx, d.ID); err == nil {
			d = cur // with what its app said meanwhile (listen.go)
		}
		e.publish(ctx, d)
	}()
	if d.State != domain.DeployActive {
		return nil
	}
	snap := ReadSnapshot(d)
	if isVM(&snap) {
		if err := e.RestartVM(ctx, d, false, nil); err != nil {
			e.logs(d.ResourceID, d.ID, "stderr", "Not restarted: "+err.Error()+". Use Restart in the machine's menu, which can also force it off")
		}
		return nil
	}
	e.logs(d.ResourceID, d.ID, "system", logmark.Step("Restart requested: stopping (SIGTERM)"))
	if err := e.restartReplicas(ctx, d, &snap); err != nil {
		return err
	}
	if cur, err := e.st.GetDeployment(ctx, d.ID); err == nil && cur.State != domain.DeployActive {
		return nil // it was paused meanwhile: it did not restart
	}
	return e.st.Tx(ctx, func(tx store.Tx) error {
		return tx.Emit(activity.Event(ctx, snap.ProjectID, activity.Entry{Kind: activity.DeployRestarted, EnvironmentID: d.EnvironmentID,
			ResourceID: d.ResourceID, DeploymentID: d.ID, Revision: d.Revision, Text: "Restarted " + resName(&snap)}))
	})
}

// answering is a container backend without the workloads that did not answer
// when a restart began. A machine that is lost later is seen: its replica is
// given another one (place_lost.go) once the restart does not wait for it.
type answering struct {
	containerv1connect.ContainerServiceClient
	silent map[string]bool // workload ids
	hung   map[string]bool // left out of this restart (renew)
}

func (a answering) List(ctx context.Context, r *connect.Request[containerv1.ListRequest]) (*connect.Response[containerv1.ListResponse], error) {
	res, err := a.ContainerServiceClient.List(ctx, r)
	if err == nil {
		res.Msg.Workloads = slices.DeleteFunc(res.Msg.Workloads, func(w *containerv1.Workload) bool { return a.hung[w.WorkloadId] || a.silent[w.WorkloadId] && Silent(w) })
	}
	return res, err
}

// replicasThere are a deployment's replicas as their backend has them, by workload id.
func replicasThere(ctx context.Context, c containerv1connect.ContainerServiceClient, depID string) (map[string]*containerv1.Workload, error) {
	res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelDeployment: depID}}))
	if err != nil {
		return nil, err
	}
	out := map[string]*containerv1.Workload{}
	for _, w := range res.Msg.Workloads {
		if w.Spec.GetLabels()[LabelCron] == "" {
			out[w.WorkloadId] = w
		}
	}
	return out, nil
}

// restartReplicas gives a deployment's replicas new processes and waits until
// they are ready. Those that are not ready go first, since nobody misses them.
// Then deploy.restart.at_once of the others at a time, each out of the routes
// before it is told to stop and ready again before the next one goes, so that a
// service with several replicas answers all the time. If one does not come
// back, the ones that are left run on.
func (e *Engine) restartReplicas(ctx context.Context, d *domain.Deployment, snap *Snapshot) error {
	cfg := specOf(snap.Resource).Config
	if cfg.CronSchedule != "" || isolate(snap) {
		return nil // no process that stays
	}
	c, err := e.comps.Container(snap.Bindings[KindContainer])
	if err != nil {
		return err
	}
	byID, err := replicasThere(ctx, c, d.ID)
	if err != nil {
		return err
	}
	silent := map[string]bool{}
	hung := map[string]bool{}
	c = answering{c, silent, hung}
	var up, down []int
	for _, i := range e.replicaSet(d.ID, cfg) {
		wid := workloadID(d.ID, i)
		switch w := byID[wid]; {
		case w != nil && Silent(w):
			silent[wid] = true
			e.logs(d.ResourceID, d.ID, "stderr", fmt.Sprintf("%s was not restarted: its node does not answer (%s)", replicaName(w), w.Message))
		case ready(w):
			up = append(up, i)
		case w != nil || !e.waits(wid): // else no machine can run it now
			down = append(down, i)
		}
	}
	batches := slices.Collect(slices.Chunk(up, max(setRestartAtOnce.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID)), 1)))
	if len(down) > 0 {
		batches = slices.Insert(batches, 0, down)
	}
	if len(batches) == 0 {
		return nil // nothing starts now, and why is said already
	}
	for k, batch := range batches {
		if ok, err := e.renew(ctx, c, d, snap, batch, hung, len(up)+len(down) > len(batch)); err != nil || !ok {
			return err
		}
		set := slices.DeleteFunc(slices.Concat(up, down), func(i int) bool { return hung[workloadID(d.ID, i)] })
		if len(set) == 0 {
			return nil // why is said already
		}
		e.logs(d.ResourceID, d.ID, "system", logmark.Step("Starting again"))
		to, msg, err := e.waitReady(ctx, c, d, snap, set)
		if err != nil {
			return err
		}
		if to != domain.DeployActive {
			if k < len(batches)-1 && (to == domain.DeployFailed || to == domain.DeployCrashed) {
				msg += " The other replicas were not restarted and run on."
			}
			e.logs(d.ResourceID, d.ID, "stderr", msg)
			return nil // the supervisor applies the restart policy from here
		}
		if byID, err = replicasThere(ctx, c, d.ID); err != nil {
			return err
		}
		e.trackReady(ctx, d, snap, byID) // back in rotation
	}
	if len(hung) > 0 && strings.HasPrefix(d.Message, msgEnding) {
		return nil // the supervisor needs that (toldWhy)
	}
	was := d.Message
	if saysListen(was) || strings.HasPrefix(was, msgEnding) {
		was = "Running"
	}
	msg := e.firstListen(ctx, d, snap, was)
	if !saysListen(msg) {
		e.logs(d.ResourceID, d.ID, "system", "Running again")
	}
	if err := e.setMessage(ctx, d.ID, func(*domain.Deployment) string { return msg }); err != nil && ctx.Err() == nil {
		e.log.Warn("say how a restarted deployment is", "deployment", d.ID, "err", err) // it runs: not a reason to restart it again
	}
	return nil
}

// renew replaces the processes of the replicas in batch: out of rotation when
// others answer meanwhile, the stop signal, up to the grace period, and a new
// process each. One that does not end, or cannot be told to, goes into hung and
// is left out: it may wait for its GPU for hours, and another try would start the
// others anew every time. ok is false when the restart ends here: the deployment
// does not run any more, or a replica could not be started.
func (e *Engine) renew(ctx context.Context, c containerv1connect.ContainerServiceClient, d *domain.Deployment, snap *Snapshot, batch []int, hung map[string]bool, others bool) (ok bool, err error) {
	unlock, err := e.lockRunning(ctx, d.ID) // a pause in between would stop those there are, and nothing would stop the ones applied after it
	if err != nil || unlock == nil {
		return false, err
	}
	defer unlock()
	left := false
	for _, i := range batch {
		wid := workloadID(d.ID, i)
		if !others || !e.lb.set(wid, true) {
			continue
		}
		left = true
		e.logs(d.ResourceID, d.ID, "system", fmt.Sprintf("Replica %d is out of rotation: it restarts", i+1))
		if snap.Hostname != "" && snap.Bindings[KindNetwork] != "" {
			if _, _, err := e.attachAs(ctx, d, snap, wid, e.namesOf(d, snap, i, false), false); err != nil {
				e.log.Warn("take a replica that restarts off the service's name", "workload", wid, "err", err)
			}
		}
	}
	if left {
		if err := e.syncRoutes(ctx, firstOf(snap.Bindings[KindIngress], "-")); err != nil { // somebody asked for the restart, maybe because of this
			e.log.Warn("take replicas that restart out of the routes", "deployment", d.ID, "err", err)
		}
		if !sleep(ctx, setSettle.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID))) {
			return false, ctx.Err()
		}
	}
	list := func() (out []*containerv1.Workload, err error) {
		byID, err := replicasThere(ctx, c, d.ID)
		for _, i := range batch {
			if w := byID[workloadID(d.ID, i)]; w != nil {
				out = append(out, w)
			}
		}
		return out, err
	}
	e.sleep.hurry(d.ID, 1) // nobody takes memory from it while it ends (memory_move.go)
	defer e.sleep.hurry(d.ID, -1)
	ws, err := list()
	if err != nil {
		return false, err
	}
	grace := e.stopGrace(d, snap)
	for _, w := range ws { // noted as told (toldWhy): if this fails half way, the supervisor goes on with it and sees no crash
		if _, err := e.end(ctx, c, w, grace, "was told to restart"); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
			if unavailable(err) || ctx.Err() != nil {
				return false, err
			}
			e.logs(d.ResourceID, d.ID, "stderr", fmt.Sprintf("%s was not restarted: %s", replicaName(w), strings.TrimSuffix(connectMsg(err), ".")))
			hung[w.WorkloadId] = true
		}
	}
	ws = slices.DeleteFunc(ws, func(w *containerv1.Workload) bool { return hung[w.WorkloadId] }) // list leaves them out from here on
	if ws, err = e.awaitEnd(ctx, snap, grace, ws, list); err != nil {
		return false, err
	}
	if ctx.Err() != nil { // Kild stops: the job goes on from here when it is back
		return false, ctx.Err()
	}
	if cur, err := e.st.GetDeployment(ctx, d.ID); err != nil || cur.State != domain.DeployActive {
		return false, err // a new deployment replaced it meanwhile, and may have its volume by now
	}
	e.readLogs(ctx, snap.Bindings[KindContainer], ws...)
	there := map[string]bool{}
	ok = true
	start := func(replica string, err error) error {
		if !refused(err) {
			return err
		}
		ok = false // the supervisor goes on with it, and counts
		msg := fmt.Sprintf("%s could not start: %s. The restart ends here.", replica, strings.TrimSuffix(connectMsg(err), "."))
		if others {
			msg += " Replicas whose turn had not come run on."
		}
		e.logs(d.ResourceID, d.ID, "stderr", msg)
		return nil
	}
	for _, w := range ws {
		there[w.WorkloadId] = true
		if _, err := c.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: w.Handle})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
			if unavailable(err) || ctx.Err() != nil {
				return false, err
			}
			e.logs(d.ResourceID, d.ID, "stderr", fmt.Sprintf("%s was not restarted: %s. It starts again once it has ended", replicaName(w), strings.TrimSuffix(connectMsg(err), ".")))
			if err := e.sayEnding(ctx, d, w, "was told to restart"); err != nil {
				return false, err
			}
			hung[w.WorkloadId] = true // the supervisor goes on with it (toldWhy)
			continue
		}
		e.forgetEnd(w.WorkloadId)
		_, err := c.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: w.Spec}))
		e.noteRefused(w.WorkloadId, err)
		if err := start(replicaName(w), err); err != nil {
			return false, err
		}
	}
	for _, i := range batch {
		if wid := workloadID(d.ID, i); !there[wid] && !hung[wid] { // gone before, or Kild was ended between the two calls above
			if err := start(fmt.Sprintf("Replica %d", i+1), e.applyReplica(ctx, c, d, snap, i)); err != nil {
				return false, err
			}
		}
	}
	return ok, nil
}

// detachOne removes one attachment (a finished cron run's); best effort: the
// deployment's stop removes whatever is left.
func (e *Engine) detachOne(ctx context.Context, snap *Snapshot, attID string) {
	n, err := e.comps.Network(snap.Bindings[KindNetwork])
	if err != nil {
		return
	}
	if _, err := n.Detach(ctx, connect.NewRequest(&networkv1.DetachRequest{AttachmentId: attID})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
		e.log.Warn("detach a finished cron run", "attachment", attID, "err", err)
	}
}

// startReplicas applies those replicas of d. msg: why the deployment cannot run
// (the caller fails it); err: retry. here: its image is on the machine, so
// neither its registry is asked nor whoever makes the login for that (start).
func (e *Engine) startReplicas(ctx context.Context, c containerv1connect.ContainerServiceClient, d *domain.Deployment, snap *Snapshot, set []int, here bool) (string, error) {
	image := firstOf(d.ImageDigest, snap.Image)
	env, err := e.openMarked(ctx, d, snap.Env, snap.SecretEnv)
	if err != nil {
		return err.Error(), nil
	}
	files, err := e.specFiles(ctx, d, snap)
	if err != nil {
		return err.Error(), nil
	}
	e.logs(d.ResourceID, d.ID, "system", logmark.Step(fmt.Sprintf("Starting %d replica(s) of %s", len(set), image)))
	var login *containerv1.ImageAuth // nil: looked up (logins.go)
	if here {
		login = &containerv1.ImageAuth{}
	}
	checked := false
	for _, i := range set {
		if r, ok := e.placeOf(workloadID(d.ID, i)); ok && r.Node == "" {
			e.logs(d.ResourceID, d.ID, "system", logmark.Step(fmt.Sprintf("Replica %d waits: %s", i+1, placement.ReadDetail(r).Reason)))
			continue
		}
		net, _, err := e.attach(ctx, d, snap, workloadID(d.ID, i), i)
		if err != nil {
			return "", err
		}
		spec := e.workloadSpec(d, snap, image, env, i, workloadID(d.ID, i), net)
		spec.Files = e.replicaFiles(d, snap, workloadID(d.ID, i), i, files)
		if err := e.leaseMounts(ctx, d, snap, spec); unavailable(err) && e.fleet.On() {
			return "", err // its machine does not answer just now, or the volume is being moved
		} else if err != nil {
			return err.Error() + ". Check the volume driver in Settings → Components and deploy again.", nil
		}
		if !checked {
			checked = true
			if msg := e.validate(ctx, c, spec, login); msg != "" {
				return msg, nil
			}
		}
		err = retryUnavailable(ctx, e.retry(snap), func() error {
			_, err := c.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: spec, PreferLocalImage: here, ImageAuth: login}))
			return err
		})
		if connect.CodeOf(err) == connect.CodeInvalidArgument || connect.CodeOf(err) == connect.CodeFailedPrecondition {
			return "The container backend refused the workload: " + connectMsg(err), nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", nil
}

// exitCause is what usually makes a new container stop at once.
func exitCause(snap *Snapshot) string {
	if snap.Resource != nil && snap.Resource.Kind == domain.KindFunction {
		return "an error in the code outside the handler, a package that is not installed or a missing variable"
	}
	return "a start command or missing variable"
}
