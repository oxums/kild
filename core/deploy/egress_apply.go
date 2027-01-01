package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// A changed egress policy reaches services that run already (D89): each
// machine's network says under which policy a workload is attached, and where
// that is not the one it should have, it is attached again, which changes the
// rules in place and ends the connections they no longer allow. A machine that
// is away gets it first thing when it is back. New workloads are attached with
// the policy of the moment before they start (attachAs).

var setEgressRecheck = config.NewDuration("egress.apply.interval", time.Minute,
	config.Desc("Check running services", "How often every machine is asked whether its running services have their project's current outbound policy. A change is applied at once; this catches what was missed, such as a gateway with new keys."),
	config.UnitOf("ms"), config.Range(1000, 24*3_600_000), config.IsAdvanced())

// EgressPending is a machine whose services still run under an older policy.
type EgressPending struct {
	Node     string   `json:"node" doc:"Id of the node, server for the server's own machine."`
	Name     string   `json:"name" doc:"The node's name."`
	Services []string `json:"services" nullable:"false" doc:"Ids of the services that do not have it yet."`
	Why      string   `json:"why" doc:"What it waits for."`
}

// NoWayOut is EgressPolicy's error when the way a project's traffic must take cannot be had.
type NoWayOut struct {
	Err   error
	Never bool // not from this machine, whatever happens: trying again soon changes nothing
}

func (e NoWayOut) Error() string { return e.Err.Error() }
func (e NoWayOut) Unwrap() error { return e.Err }

// shutOut is what a running replica gets meanwhile, as functions do (core/functions, shutEgress): it would go on
// leaving from its machine's own address, which is what the new setting forbids. One that has a tunnel keeps it.
var shutOut = &networkv1.EgressPolicy{Allowlist: true}

// egressLeft is a replica without its policy, and why.
type egressLeft struct {
	egressAt
	err error
}

type egressApply struct {
	mu      sync.Mutex
	changed bool
	running bool // a pass for a change is on its way
	next    time.Time
	policy  func(ctx context.Context, projectID, envID string, r *domain.Resource) (*networkv1.EgressPolicy, error) // EgressPolicy as it was at Start: a second server in one process sets it again
	late    map[string]string                                                                                       // machines without the newest rules of their own, and why
	rules   func(ctx context.Context, up map[string]bool) map[string]string
	has     map[string]string                   // workload → the policy its network was last known to apply (egressKey)
	pending map[string]map[string]EgressPending // project → machine
}

// EgressChanged makes the next pass, which is seconds away, look at every running service.
func (e *Engine) EgressChanged() {
	e.egress.mu.Lock()
	e.egress.changed = true
	e.egress.mu.Unlock()
}

// SetNodeRules sets what brings every machine's own rules up to date (core/api
// over the agents): it gets the machines and whether each is connected, and
// answers for which it could not, and why. Call it before Start.
func (e *Engine) SetNodeRules(f func(ctx context.Context, up map[string]bool) map[string]string) {
	e.egress.rules = f
}

// NodeRulesLate says why a machine does not have the newest rules of its own yet, "" when it has.
func (e *Engine) NodeRulesLate(node string) string {
	e.egress.mu.Lock()
	defer e.egress.mu.Unlock()
	return e.egress.late[node]
}

// EgressPending says which machines still run a project's services under an
// older policy, and whether a change has yet to be looked at.
func (e *Engine) EgressPending(projectID string) (list []EgressPending, applying bool) {
	e.egress.mu.Lock()
	defer e.egress.mu.Unlock()
	return slices.SortedFunc(maps.Values(e.egress.pending[projectID]), func(a, b EgressPending) int { return strings.Compare(a.Node, b.Node) }), e.egress.changed || e.egress.running
}

// egressKey tells policies apart, "" for the machine's default. It is a hash: a policy can hold a tunnel's key.
func egressKey(p *networkv1.EgressPolicy) string {
	if p == nil {
		return ""
	}
	raw, _ := proto.MarshalOptions{Deterministic: true}.Marshal(p)
	sum := sha256.Sum256(raw)
	return string(sum[:])
}

// soon has the next look at the running services do a pass.
func (a *egressApply) soon() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.next = time.Time{}
}

func (a *egressApply) note(wid, key string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.has == nil {
		a.has = map[string]string{}
	}
	a.has[wid] = key
}

// egressAsk answers which policy a workload should have, asking once for all that share it.
type egressAsk map[string]egressAnswer

type egressAnswer struct {
	key string
	err error
}

func (m egressAsk) want(ctx context.Context, e *Engine, node string, x egressAt) (string, error) {
	var own struct {
		Config struct{ EgressMode, EgressAllow json.RawMessage }
	}
	_ = json.Unmarshal(x.snap.Resource.Spec, &own) // as in core/egress: a malformed one has no settings
	k := strings.Join([]string{x.snap.ProjectID, x.d.EnvironmentID, x.snap.Resource.Bindings["egress"], string(own.Config.EgressMode), string(own.Config.EgressAllow)}, "\x00")
	a, ok := m[k]
	if !ok {
		pol, err := e.egress.policy(OnNode(ctx, node), x.snap.ProjectID, x.d.EnvironmentID, x.snap.Resource)
		a = egressAnswer{egressKey(pol), err}
		m[k] = a
	}
	return a.key, a.err
}

// egressAt is one replica on a machine and the policy it should have.
type egressAt struct {
	d    *domain.Deployment
	snap *Snapshot
	i    int
	wid  string
}

// applyEgress is one pass over the running deployments, when one is due.
func (e *Engine) applyEgress(ctx context.Context, active map[string]*domain.Deployment) {
	if e.egress.policy == nil {
		return
	}
	e.egress.mu.Lock()
	if !e.egress.changed && time.Now().Before(e.egress.next) {
		e.egress.mu.Unlock()
		return
	}
	e.egress.running, e.egress.changed = e.egress.changed, false // a change from here on is for the next pass
	e.egress.next = time.Now().Add(setEgressRecheck.Get(e.cfg, config.Instance))
	e.egress.mu.Unlock()
	active = e.withFrozen(ctx, e.withOld(ctx, active)) // hold.go, frozen.go

	late := map[string]string{} // machines without the newest rules of their own
	if e.egress.rules != nil && e.fleet.On() {
		up := map[string]bool{}
		for _, n := range e.fleet.List() {
			if n.ID != placement.Server {
				up[n.ID] = e.fleet.Reach(n.ID) == nil
			}
		}
		late = e.egress.rules(ctx, up)
	}
	type place struct{ node, instance string }
	by := map[place][]egressAt{}
	for _, d := range active {
		snap := ReadSnapshot(d)
		cfg := specOf(snap.Resource).Config
		if snap.Foreign || cfg.CronSchedule != "" || snap.Bindings[KindNetwork] == "" || isolate(&snap) {
			continue // no network of ours, or attached anew for every run
		}
		for i := range e.replicasOf(d.ID, cfg) {
			wid := workloadID(d.ID, i)
			if isVM(&snap) {
				wid = VMWorkload(d.ResourceID)
			}
			node, err := e.nodeFor(wid)
			if err != nil {
				continue // no machine runs it
			}
			p := place{node, e.instanceFor(wid, snap.Bindings[KindNetwork])}
			by[p] = append(by[p], egressAt{d, &snap, i, wid})
		}
	}

	var mu sync.Mutex
	pending, failed := map[string]map[string]EgressPending{}, false
	wait := func(node string, at []egressAt, why string) {
		mu.Lock()
		defer mu.Unlock()
		for _, x := range at {
			if pending[x.snap.ProjectID] == nil {
				pending[x.snap.ProjectID] = map[string]EgressPending{}
			}
			p := pending[x.snap.ProjectID][nodeName(node)]
			p.Node = nodeName(node)
			p.Why = firstOf(p.Why, why)
			if !slices.Contains(p.Services, x.d.ResourceID) {
				p.Services = append(p.Services, x.d.ResourceID)
			}
			pending[x.snap.ProjectID][p.Node] = p
		}
	}
	var wg sync.WaitGroup
	for p, at := range by {
		slices.SortFunc(at, func(a, b egressAt) int { return strings.Compare(a.wid, b.wid) })
		wg.Go(func() {
			if why := late[p.node]; why != "" && p.node != "" {
				wait(p.node, at, why)
			}
			if p.node != "" {
				if err := e.fleet.Reach(p.node); err != nil {
					ask := egressAsk{}
					wait(p.node, slices.DeleteFunc(at, func(x egressAt) bool {
						e.egress.mu.Lock()
						was, known := e.egress.has[x.wid] // unknown: Kild started while it was away
						e.egress.mu.Unlock()
						now, err := ask.want(ctx, e, p.node, x)
						return known && err == nil && was == now
					}), "It is not connected. It gets the policy as soon as it is back; until then its services run under the one they had.")
					return
				}
			}
			left := e.applyEgressAt(ctx, p.node, p.instance, at)
			var again error
			for _, x := range left {
				said, no := sentence(why(x.err)), NoWayOut{}
				if errors.As(x.err, &no) {
					said += ". Until then Kild blocks what would leave from this machine's own address"
				}
				wait(p.node, []egressAt{x.egressAt}, said)
				if again == nil && !no.Never {
					again = x.err
				}
			}
			if again != nil && ctx.Err() == nil {
				e.log.Warn("a changed egress policy did not reach running services (tried again soon)", "node", nodeName(p.node), "services", len(left), "err", again)
				mu.Lock()
				failed = true
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	e.egress.mu.Lock()
	e.egress.pending, e.egress.late = pending, late
	maps.DeleteFunc(e.egress.has, func(wid, _ string) bool {
		i := strings.LastIndexByte(wid, '-')
		return i < 0 || active[wid[:i]] == nil
	})
	e.egress.running = false
	if failed {
		e.egress.next = time.Now().Add(min(10*time.Second, setEgressRecheck.Get(e.cfg, config.Instance)))
	}
	e.egress.mu.Unlock()
}

// applyEgressAt brings one network's workloads up to date and returns those that are not, each with its own reason:
// they are of several projects, whose people must not read each other's.
func (e *Engine) applyEgressAt(ctx context.Context, node, instance string, at []egressAt) (left []egressLeft) {
	stay := func(at []egressAt, err error) []egressLeft {
		for _, x := range at {
			left = append(left, egressLeft{x, err})
		}
		return left
	}
	n, err := e.comps.Network(instance)
	if err != nil {
		return stay(at, err)
	}
	actx, cancel := context.WithTimeout(ctx, SetAskTimeout.Get(e.cfg, config.Instance))
	defer cancel()
	res, err := n.ListAttachments(actx, connect.NewRequest(&networkv1.ListAttachmentsRequest{}))
	if err != nil {
		return stay(at, err)
	}
	has := map[string]*networkv1.Attachment{}
	for _, a := range res.Msg.Attachments {
		has[a.WorkloadId] = a
	}
	ask := egressAsk{}
	for i, x := range at {
		a := has[x.wid]
		if a == nil || e.Restarting(x.d.ResourceID) {
			continue // starting, asleep or gone: it is attached with the policy of that moment
		}
		is := egressKey(a.Egress)
		e.egress.note(x.wid, is)
		want, noWay := ask.want(ctx, e, node, x)
		shut := errors.As(noWay, new(NoWayOut)) && a.Egress.GetPath() == nil
		if shut {
			want = egressKey(shutOut)
		}
		if is != want && Frozen(x.d) { // it would go on under the old one, with its connections: a start gets the new one
			e.settleSoon(x.d.ID, "its project's Internet access changed")
			stay(at[i:i+1], errors.New("it was paused with the old one and is being stopped"))
			continue
		}
		if is != want && (noWay == nil || shut) {
			err := e.attachAgain(ctx, x, shut)
			if errors.Is(err, store.ErrConflict) {
				continue
			}
			if err != nil {
				stay(at[i:i+1], fmt.Errorf("%s: %w", x.snap.Resource.Name, err))
				if connect.CodeOf(err) == connect.CodeUnavailable || errors.Is(err, context.DeadlineExceeded) {
					return stay(at[i+1:], err) // the machine itself: not one after the other
				}
				continue
			}
			who := fmt.Sprintf("Replica %d", x.i+1)
			if isVM(x.snap) {
				who = "The virtual machine"
			}
			said := who + " has the project's new Internet access policy"
			if shut {
				said = fmt.Sprintf("%s connects to nothing outside its environment until its project's way out works, so that nothing leaves from this machine's own address: %s. Kild keeps trying", who, sentence(why(noWay)))
			}
			e.logs(x.d.ResourceID, x.d.ID, "system", said)
		}
		if noWay != nil {
			stay(at[i:i+1], noWay)
		}
	}
	return left
}

// attachAgain gives a running replica its policy of now, or shut. store.ErrConflict: its deployment was replaced,
// stopped or went to sleep meanwhile, and must not get its place in the network back.
func (e *Engine) attachAgain(ctx context.Context, x egressAt, shut bool) error {
	ctx, cancel := context.WithTimeout(ctx, SetAskTimeout.Get(e.cfg, config.Instance))
	defer cancel()
	l := e.sleep.lock(x.d.ID)
	for !l.TryLock() { // its replicas on other machines take turns
		if !sleep(ctx, 20*time.Millisecond) {
			return errors.New("it is just going to sleep or waking up")
		}
	}
	defer l.Unlock()
	d, err := e.st.GetDeployment(ctx, x.d.ID)
	if errors.Is(err, store.ErrNotFound) || err == nil && d.State != domain.DeployActive && !works(d) {
		return store.ErrConflict
	}
	if err != nil {
		return err
	}
	names := aliasesFor(x.snap, x.i, !e.lb.isOut(x.wid))
	if unrouted(d) {
		names = []string{} // whoever looks its name up gets the new version (unname)
	}
	_, _, err = e.attachAs(ctx, d, x.snap, x.wid, names, shut)
	return err
}
