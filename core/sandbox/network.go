package sandbox

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/egress/allow"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// netInstance is the network component instance: the default one, or the only enabled one.
// shortcut: ignores deploy.instance.net and environment bindings; read them once sandboxes run where services are bound elsewhere.
func (m *Manager) netInstance(ctx context.Context) string {
	list, err := m.comps.Instances(ctx, "net")
	if err != nil {
		return ""
	}
	var enabled []string
	for _, ci := range list {
		if ci.IsDefault && ci.Enabled {
			return ci.ID
		}
		if ci.Enabled {
			enabled = append(enabled, ci.ID)
		}
	}
	if len(enabled) == 1 {
		return enabled[0]
	}
	return ""
}

// attach joins the sandbox to its network (isolated: the environment's
// sandbox network; private: the environment's own), with the project's
// egress policy. none, or no network component: loopback only.
func (m *Manager) attach(ctx context.Context, rec *record) (*containerv1.NetworkJoin, error) {
	if rec.Network == NetNone {
		return nil, nil
	}
	id := m.netInstance(ctx)
	if node := nodeOf(rec.Backend); node != "" { // on another node: that node's own network
		if err := m.fitsNode(ctx, rec, rec.Backend); err != nil {
			return nil, err
		}
		id = deploy.NodeInstance(node, deploy.KindNetwork)
	}
	if id == "" {
		rec.Message = "No network component is set up, so it has no network (loopback only)."
		return nil, nil
	}
	n, err := m.comps.Network(id)
	if err != nil {
		return nil, backendErr("attach the network", id, err)
	}
	egress, err := m.policy(ctx, rec)
	if err != nil {
		return nil, err
	}
	if rec.EgressAllow != nil {
		caps, err := n.GetCapabilities(ctx, connect.NewRequest(&networkv1.GetCapabilitiesRequest{}))
		if err != nil {
			return nil, backendErr("ask the network what it enforces", id, err)
		}
		if !caps.Msg.GetCapabilities().GetEgressAllowlist() { // never an open network instead
			return nil, problem(409, "egress", "The sandbox's allow-list cannot be enforced",
				"Coding sandboxes reach only the hosts of a list, and the network component "+id+" cannot limit what a sandbox reaches, so this one was not started with an open network. "+
					"Use net/bridge, or limit only the tasks of automations: kild config set coding.egress.enforce automations (never: no task at all).")
		}
	}
	netID := netOf(rec)
	ens, err := n.EnsureNetwork(ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{
		Id: netID, ProjectId: rec.ProjectID, EnvironmentId: rec.EnvironmentID, Ipv4: true}}))
	if err != nil {
		return nil, backendErr("create the sandbox network", id, err)
	}
	att, err := n.Attach(ctx, connect.NewRequest(joining(rec, egress)))
	if err != nil {
		return nil, backendErr("attach the network", id, err)
	}
	rec.NetInstance, rec.Attachment = id, att.Msg.GetAttachment().GetId()
	path := att.Msg.GetAttachment().GetNetnsPath()
	if path == "" {
		return nil, nil
	}
	join := &containerv1.NetworkJoin{NetnsPath: path, Hostname: hostname(rec.ID)}
	nw := ens.Msg.GetNetwork()
	if nw.GetDns() != "" {
		join.DnsServers = []string{nw.GetDns()}
	} else {
		for _, gw := range []string{nw.GetGatewayIpv4(), nw.GetGatewayIpv6()} {
			if gw != "" {
				join.DnsServers = append(join.DnsServers, gw)
			}
		}
	}
	return join, nil
}

// netOf is the network a sandbox is in: sandboxes of an environment share one apart from its services.
func netOf(rec *record) string {
	if rec.Network == NetPrivate {
		return rec.EnvironmentID
	}
	return "sbx-" + rec.EnvironmentID
}

// joining attaches rec under egress; sent again for one that is attached, it changes only the policy.
func joining(rec *record, egress *networkv1.EgressPolicy) *networkv1.AttachRequest {
	return &networkv1.AttachRequest{NetworkId: netOf(rec), WorkloadId: rec.ID, Aliases: []string{rec.ID, hostname(rec.ID)},
		Kind: networkv1.AttachmentKind_ATTACHMENT_KIND_NETNS, Egress: egress}
}

// projectPolicy is the project's own egress policy where the sandbox runs (nil: open).
func (m *Manager) projectPolicy(ctx context.Context, rec *record) (*networkv1.EgressPolicy, error) {
	if m.o.Egress == nil {
		return nil, nil
	}
	p, err := m.o.Egress(deploy.OnNode(ctx, nodeOf(rec.Backend)), rec.ProjectID, rec.EnvironmentID)
	if err != nil {
		status := 503 // its gateway starts, for one
		if no := (deploy.NoWayOut{}); errors.As(err, &no) && no.Never {
			status = 409
		}
		return nil, problem(status, "egress", "The project's egress policy cannot be applied", err.Error())
	}
	return p, nil
}

// policy is what the sandbox may reach: the project's egress policy, narrowed
// to the sandbox's own list, and the hosts granted to it (SetGrants) as far as the
// project's policy covers them.
func (m *Manager) policy(ctx context.Context, rec *record) (*networkv1.EgressPolicy, error) {
	grants, _ := m.grants(rec)
	return m.policyOf(ctx, rec, grants)
}

func (m *Manager) policyOf(ctx context.Context, rec *record, grants []string) (*networkv1.EgressPolicy, error) {
	project, err := m.projectPolicy(ctx, rec)
	if err != nil || rec.EgressAllow == nil {
		return project, err
	}
	p, err := narrow(project, rec.EgressAllow)
	if err != nil {
		return nil, problem(409, "egress", "The sandbox's allow-list cannot be applied", err.Error())
	}
	for _, host := range grants {
		if covers(project, host) {
			p.GrantDomains = append(p.GrantDomains, host)
		}
	}
	return p, nil
}

// covers says whether the project's policy lets its workloads reach host.
func covers(p *networkv1.EgressPolicy, host string) bool {
	return !p.GetAllowlist() || allow.Within(p.GetAllowDomains(), host)
}

// Grantable says why host cannot be granted to the sandbox; nil: it can.
func (m *Manager) Grantable(ctx context.Context, id, host string) error {
	rec, err := m.load(ctx, m.st, id)
	if err != nil {
		return err
	}
	return m.grantable(ctx, rec, host)
}

func (m *Manager) grantable(ctx context.Context, rec *record, host string) error {
	if !allow.ValidHost(host) {
		return problem(422, "egress_grant", "Only one exact host can be allowed", host+" is not a name like repo.example.com.")
	}
	if rec.EgressAllow == nil || rec.Attachment == "" {
		return problem(409, "egress_grant", "This sandbox has no list to add to", "It has no network, or nothing limits what it reaches.")
	}
	project, err := m.projectPolicy(ctx, rec)
	if err != nil {
		return err
	}
	if !covers(project, host) {
		return problem(409, "egress_grant", "The project's own list does not cover "+host,
			"The project limits what all its services reach (egress.allow), and a sandbox never gets more. Somebody who manages the project can add it on the project's Egress page (egress.allow).")
	}
	n, err := m.comps.Network(rec.NetInstance)
	if err != nil {
		return backendErr("change what the sandbox reaches", rec.NetInstance, err)
	}
	caps, err := n.GetCapabilities(ctx, connect.NewRequest(&networkv1.GetCapabilitiesRequest{}))
	if err != nil {
		return backendErr("ask the network what it enforces", rec.NetInstance, err)
	}
	if !caps.Msg.GetCapabilities().GetEgressGrants() {
		return problem(409, "egress_grant", "The network component cannot allow one more host",
			"The network component "+rec.NetInstance+" is older than this Kild. Update that machine, then ask again: kild update on the server, kild nodes update <name> for a node.")
	}
	return nil
}

// SetGrants makes hosts all that the sandbox reaches beside its own list, from
// now on: nothing restarts, and it holds after a pause, a move and a new start.
// Only public addresses of them.
//
// Nothing stays open that the record does not say. More is written down as
// unsure before the network hears of it, and taken back when its answer is lost
// or cannot be kept. Less goes to the network first, so a full disk is no reason
// to leave it open. What the network or the store did not take the reaper repeats.
func (m *Manager) SetGrants(ctx context.Context, id string, hosts []string) error {
	defer m.lock(id)()
	rec, err := m.load(ctx, m.st, id)
	if err != nil {
		if !isGone(err) {
			m.atMost(id, hosts) // what is open now is not known: the reaper takes back what is more
		}
		return err
	}
	was, settled := m.grants(rec)
	if settled && slices.Equal(was, hosts) {
		return nil
	}
	more := false
	for _, host := range hosts {
		if !slices.Contains(was, host) {
			more = true
			if err := m.grantable(ctx, rec, host); err != nil {
				return err
			}
		}
	}
	ctx = context.WithoutCancel(ctx) // whoever asked for it may be gone: both or none
	var failed error
	if more {
		rec.EgressGrants, rec.EgressUnsure = was, true
		if err := m.keepGrants(ctx, rec); err != nil {
			return err
		}
		rec.EgressGrants = slices.Clone(hosts)
		if failed = m.reach(ctx, rec); failed == nil {
			rec.EgressUnsure = false
			if failed = m.keepGrants(ctx, rec); failed == nil {
				return nil
			}
		}
		hosts = was
	}
	rec.EgressGrants = slices.Clone(hosts)
	return both(failed, m.settleGrants(ctx, rec))
}

// grants are the hosts that rec's sandbox may reach beside its list. settled: the network and the store took the last change.
func (m *Manager) grants(rec *record) (hosts []string, settled bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if most, unkept := m.unkept[rec.ID]; unkept {
		return shared(rec.EgressGrants, most), false
	}
	return rec.EgressGrants, !rec.EgressUnsure
}

// atMost remembers that of what a sandbox was granted only hosts may stay open.
func (m *Manager) atMost(id string, hosts []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if most, unkept := m.unkept[id]; unkept {
		hosts = shared(most, hosts)
	}
	m.unkept[id] = hosts
}

// shared are those of a that b has too.
func shared(a, b []string) []string {
	return slices.DeleteFunc(slices.Clone(a), func(x string) bool { return !slices.Contains(b, x) })
}

// keepGrants saves rec. While that does not work its grants are remembered here, so that no pause and no start
// brings back what was taken back.
func (m *Manager) keepGrants(ctx context.Context, rec *record) error {
	err := m.save(ctx, rec)
	m.mu.Lock()
	defer m.mu.Unlock()
	if delete(m.unkept, rec.ID); err != nil {
		m.unkept[rec.ID] = rec.EgressGrants
	}
	return err
}

// settleGrants tells the network what rec says, and saves how that went.
func (m *Manager) settleGrants(ctx context.Context, rec *record) error {
	err := m.reach(ctx, rec)
	rec.EgressUnsure = err != nil
	return both(err, m.keepGrants(ctx, rec))
}

// both is err, and what else went wrong.
func both(err, more error) error {
	if err == nil || more == nil {
		return cmp.Or(err, more)
	}
	return errors.Join(err, more)
}

// sure repeats a change that the network or the store did not take (SetGrants). changed: the project's policy may be
// another one. The caller holds the sandbox's lock.
func (m *Manager) sure(ctx context.Context, id string, changed bool) {
	rec, err := m.load(ctx, m.st, id)
	if err != nil {
		if changed && !isGone(err) {
			m.changed.Store(true)
		}
		return
	}
	hosts, settled := m.grants(rec)
	if settled && !changed {
		return
	}
	rec.EgressGrants = hosts
	if err := m.settleGrants(ctx, rec); err != nil {
		m.log.Warn("sandbox: what it may reach is not settled; trying again", "sandbox", id, "err", err)
	}
}

// EgressChanged is told when a project's own policy may be another one. The reaper then asks the network once more for
// every sandbox with grants, as it does when Kild starts, and what the project does not cover any more closes.
// shortcut: a sandbox without grants keeps the policy it started with, as before; ask for all of them when that matters.
func (m *Manager) EgressChanged() {
	m.changed.Store(true)
	select {
	case m.wake <- struct{}{}:
	default: // it is about to look anyway
	}
}

// ReapEvery is how long the reaper rests between two looks, for others who repeat what did not work.
func (m *Manager) ReapEvery() time.Duration { return setReapEvery.Get(m.cfg, config.Instance) }

// Granted lists the sandboxes that reach hosts beside their list.
func (m *Manager) Granted(ctx context.Context) (ids []string, err error) {
	recs, err := all[record](ctx, m.st, KindSandbox, nil)
	for _, rec := range recs {
		if hosts, settled := m.grants(rec); len(hosts) > 0 || !settled {
			ids = append(ids, rec.ID)
		}
	}
	return ids, err
}

// reach tells the network what the sandbox may reach now: nothing, while the project's policy cannot be applied.
func (m *Manager) reach(ctx context.Context, rec *record) error {
	if rec.Attachment == "" {
		return nil // it joins with what the record says
	}
	p, noWay := m.policyOf(ctx, rec, rec.EgressGrants)
	if noWay != nil {
		p = &networkv1.EgressPolicy{Allowlist: true}
	}
	n, err := m.comps.Network(rec.NetInstance)
	if err == nil {
		_, err = n.Attach(ctx, connect.NewRequest(joining(rec, p)))
	}
	if err != nil {
		return backendErr("change what the sandbox reaches", rec.NetInstance, err)
	}
	return noWay
}

// narrow keeps of the list own what the project's policy p allows as well
// (either side may be the wider one), and p's path out.
func narrow(p *networkv1.EgressPolicy, own []string) (*networkv1.EgressPolicy, error) {
	out := &networkv1.EgressPolicy{Allowlist: true, Path: p.GetPath()}
	if p.GetAllowlist() {
		project := slices.Concat(p.GetAllowCidrs(), p.GetAllowDomains())
		var both []string
		for _, e := range own {
			if allow.Within(project, e) {
				both = append(both, e)
			}
		}
		for _, e := range project {
			if allow.Within(own, e) {
				both = append(both, e)
			}
		}
		own = both
	}
	var err error
	out.AllowCidrs, out.AllowDomains, err = allow.Split(own)
	return out, err
}

// detach releases the network attachment (best effort: a leftover one is the network component's to collect).
func (m *Manager) detach(ctx context.Context, rec *record) {
	if rec.Attachment == "" {
		return
	}
	n, err := m.comps.Network(rec.NetInstance)
	if err != nil {
		return
	}
	if _, err := n.Detach(ctx, connect.NewRequest(&networkv1.DetachRequest{AttachmentId: rec.Attachment})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
		m.log.Warn("sandbox: detaching its network", "sandbox", rec.ID, "attachment", rec.Attachment, "err", err)
	}
}

// hostname is id as a valid hostname: ids carry "_", which hostnames may not.
func hostname(id string) string { return strings.ReplaceAll(id, "_", "-") }
