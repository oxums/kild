package deploy

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
)

// Replicas on one node share traffic two ways, both health-aware:
//
//   - public HTTP and TCP/UDP: the router balances over the endpoints the
//     engine sends it (round robin, or a cookie per client with
//     stickySessions), and a replica that is not ready is left out of them;
//   - private network: <service>.internal resolves to every ready replica,
//     shuffled (the resolver of net/*); a replica that is not ready loses the
//     shared alias and keeps only <n>.<service>.internal. all.<service>.internal
//     is the same as the shared one, for programs that look for each other.
//
// Readiness follows Kubernetes' split: with several replicas the health
// check keeps running (deploy.lb.readiness) and only takes a failing replica
// out of rotation; restarting it is liveness's job (livenessChecks). If no
// replica is ready, all stay routed: a degraded answer beats none.

var (
	setReadiness = config.NewBool("deploy.lb.readiness", true,
		config.Desc("Readiness checks for replicas", "With several replicas and a health check path, keep probing each replica and take a failing one out of the load balancer (public routes and <service>.internal) until it answers again."),
		scoped)
	setReadinessEvery = config.NewDuration("deploy.lb.readiness_interval", 5*time.Second,
		config.Desc("Readiness probe interval", "How often each replica's health check runs for the load balancer."),
		config.UnitOf("ms"), config.Range(500, 600_000), scoped, config.IsAdvanced())
)

// lbState remembers which replicas are out of rotation (workload id → out).
type lbState struct {
	mu   sync.Mutex
	out  map[string]bool
	held map[string]bool   // got another machine and was not seen ready there yet
	owed map[string]bool   // its names on the private network could not be changed yet
	ends map[string]bool   // it was killed and has not ended (a program that waits for a GPU that failed can take hours)
	last map[string]bool   // its machine does not answer, and it is found under the service's name all the same
	says map[string]string // what it is found under on the private network
}

// called notes the names a replica has now.
func (l *lbState) called(wid string, names []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.says == nil {
		l.says = map[string]string{}
	}
	l.says[wid] = strings.Join(names, " ")
}

// calledElse reports a replica that is found under other names than these. One
// whose names nobody noted since Kild started gets them with its next change.
func (l *lbState) calledElse(wid string, names []string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	says, ok := l.says[wid]
	return ok && says != strings.Join(names, " ")
}

func (l *lbState) isOut(wid string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.out[wid] || l.held[wid]
}

// hold keeps a replica out of rotation until it is ready on its new machine:
// it has an address there before anything listens on it.
func (l *lbState) hold(wid string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held == nil {
		l.held = map[string]bool{}
	}
	l.held[wid] = true
}

// set records a replica's readiness and reports whether it changed.
func (l *lbState) set(wid string, out bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.out == nil {
		l.out = map[string]bool{}
	}
	if l.out[wid] == out && (out || !l.held[wid]) {
		return false
	}
	if out {
		l.out[wid] = true
	} else {
		delete(l.out, wid)
		delete(l.held, wid)
	}
	return true
}

// stays notes whether a replica keeps the service's name although its machine does not answer, and reports whether that changed.
func (l *lbState) stays(wid string, is bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last[wid] == is {
		return false
	}
	if l.last == nil {
		l.last = map[string]bool{}
	}
	l.last[wid] = is
	return true
}

// ending notes whether a replica is about to end, or hangs while it does.
func (l *lbState) ending(wid string, is bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ends == nil {
		l.ends = map[string]bool{}
	}
	if l.ends[wid] = is; !is {
		delete(l.ends, wid)
	}
}

func (l *lbState) isEnding(wid string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ends[wid]
}

// forget drops what is known about a replica (it is being replaced).
func (l *lbState) forget(wid string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.out, wid)
	delete(l.owed, wid)
	delete(l.last, wid)
	delete(l.ends, wid)
	delete(l.says, wid)
}

// owe has the next pass set a replica's names again, whether or not its readiness changes.
func (l *lbState) owe(wid string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.owed == nil {
		l.owed = map[string]bool{}
	}
	l.owed[wid] = true
}

// takeOwed reports whether a replica's names are still to be set, and clears that.
func (l *lbState) takeOwed(wid string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	owed := l.owed[wid]
	delete(l.owed, wid)
	return owed
}

func ready(w *containerv1.Workload) bool {
	return w != nil && w.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING && w.Health != containerv1.Health_HEALTH_UNHEALTHY
}

// trackReady updates rotation from what the backend reports for a running
// deployment's replicas: aliases on the private network, then the routes.
func (e *Engine) trackReady(ctx context.Context, d *domain.Deployment, snap *Snapshot, byID map[string]*containerv1.Workload) {
	set := e.servingSet(d, specOf(snap.Resource).Config)
	// none: no replica is ready.
	// shortcut: of this version. While a release runs, a silent old one keeps the name beside a new one that is ready, until
	// the resolvers leave its machine out (mesh.handshake.dead_after). Look at the whole service if that ever matters.
	changed, none := false, true
	for _, i := range set {
		none = none && !ready(byID[workloadID(d.ID, i)])
	}
	for _, i := range set {
		wid := workloadID(d.ID, i)
		w := byID[wid]
		if w == nil && (e.refusedWhy(wid) == "" || e.waits(wid)) {
			continue // being started again by the supervisor
		}
		out := !ready(w)
		e.lb.ending(wid, w.GetState() == containerv1.WorkloadState_WORKLOAD_STATE_STOPPING)
		moved, owed := e.lb.set(wid, out), e.lb.takeOwed(wid)
		// Only its connection to the server may be gone: as long as nobody else has the name, whoever reaches the machine
		// finds it there. Who does not reach it leaves its names out (net/*).
		names := e.namesOf(d, snap, i, !out || Silent(w) && none)
		if e.lb.calledElse(wid, names) { // its node got another name, or a service its own
			owed = true
		}
		if e.lb.stays(wid, Silent(w) && none) {
			owed = true
		}
		if !moved && !owed {
			continue
		}
		if moved {
			changed = true
			state := "back in rotation"
			if Silent(w) {
				state = "out of rotation (its node does not answer)"
			} else if out {
				state = "out of rotation (not ready)"
			}
			e.logs(d.ResourceID, d.ID, "system", "Replica "+strconv.Itoa(i+1)+" is "+state)
		}
		if node, _ := on(w.GetHandle()); Silent(w) { // without asking the machine, which would only time out
			e.fleet.Names(ctx, node, wid, names)
			e.lb.called(wid, names)
			continue
		}
		if snap.Hostname != "" && snap.Bindings[KindNetwork] != "" {
			if _, _, err := e.attachAs(ctx, d, snap, wid, names, false); err != nil {
				e.log.Warn("update replica aliases", "workload", wid, "err", err)
				e.lb.owe(wid) // retried next pass
			}
		}
	}
	if changed {
		e.routes.request()
	}
}

// aliasesFor is a replica's names on the private network.
func aliasesFor(snap *Snapshot, replica int, inRotation bool) []string {
	if snap.Hostname == "" || replica < 0 || snap.kept || snap.quiet {
		return []string{}
	}
	numbered := strconv.Itoa(replica+1) + "." + snap.Hostname
	if !inRotation {
		return []string{numbered}
	}
	return []string{snap.Hostname, "all." + snap.Hostname, numbered}
}

// inRotation filters a deployment's replica indexes to those ready for
// traffic; when none is, all of them that are not ending, if there are any.
func (e *Engine) inRotation(depID string, all []int) []int {
	var in, up []int
	for _, i := range all {
		wid := workloadID(depID, i)
		if !e.lb.isOut(wid) {
			in = append(in, i)
		}
		if !e.lb.isEnding(wid) {
			up = append(up, i)
		}
	}
	switch {
	case len(in) > 0:
		return in
	case len(up) > 0:
		return up
	}
	return all
}
