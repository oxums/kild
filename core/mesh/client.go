package mesh

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/nodes"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
)

// client stands between everything that starts workloads and the network
// component of a machine: the range of an environment is given when its network
// is made there, and who has which name is noted as workloads are attached. So
// deployments, databases, sandboxes and whatever comes later take part without
// knowing of it. While there is no network between nodes every call goes through unchanged.
type client struct {
	networkv1connect.NetworkServiceClient
	s        *Service
	instance string
	node     string // "": a component of the server
}

// Network wraps the client of a network component. node is the machine it runs on, "" for the server's.
func (s *Service) Network(instance, node string, c networkv1connect.NetworkServiceClient) networkv1connect.NetworkServiceClient {
	return &client{NetworkServiceClient: c, s: s, instance: instance, node: node}
}

// machine is the machine this component connects, nil while there is no
// network between nodes or when another component does it.
func (c *client) machine() *machine {
	s := c.s
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.live[c.id()]
	if !s.ready || m == nil || m.old {
		return nil
	}
	return m
}

// id is the machine whose network this component makes, "" for one of the
// server's that is not its default. Callers hold mu.
func (c *client) id() string {
	if c.node == "" && c.instance == c.s.server {
		return nodes.ServerID
	}
	return c.node
}

// key names the share of a network here. It is there before the network between
// nodes is, after a restart of the server: what starts and ends then counts too.
func (c *client) key(network string) string {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	return c.id() + "/" + network
}

func (c *client) EnsureNetwork(ctx context.Context, req *connect.Request[networkv1.EnsureNetworkRequest]) (*connect.Response[networkv1.EnsureNetworkResponse], error) {
	m := c.machine()
	if m == nil || req.Msg.Spec == nil {
		return c.NetworkServiceClient.EnsureNetwork(ctx, req)
	}
	x, changed, err := c.s.assign(ctx, m, req.Msg.Spec)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	spec := req.Msg.Spec
	spec.Ipv4Cidr = x.V4.String()
	if x.V6.IsValid() && setIPv6.Get(c.s.cfg, config.Instance) {
		spec.Ipv6, spec.Ipv6Cidr = true, x.V6.String()
	}
	res, err := c.NetworkServiceClient.EnsureNetwork(ctx, req)
	if err != nil {
		return nil, err
	}
	if got := res.Msg.GetNetwork().GetIpv4Cidr(); got != spec.Ipv4Cidr {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s was told to use %s for this environment and answered %q, so it could not be reached from other machines. Restart its agent (sudo systemctl restart kild-agent) and try again",
			c.s.name(m), spec.Ipv4Cidr, nodes.Clean(got, 60)))
	}
	c.s.mu.Lock()
	if m.has == nil {
		m.has = map[string]netip.Prefix{}
	}
	m.has[spec.Id] = x.V4 // known now, not only after the next look at that machine
	c.s.mu.Unlock()
	if changed { // the others need the way there, or to hear that it is in use again, before something that uses it starts
		c.s.push(ctx)
		if m.id == nodes.ServerID && c.s.o.Moved != nil {
			c.s.o.Moved(x.Environment)
		}
	}
	return res, nil
}

func (c *client) Attach(ctx context.Context, req *connect.Request[networkv1.AttachRequest]) (*connect.Response[networkv1.AttachResponse], error) {
	res, err := c.NetworkServiceClient.Attach(ctx, req)
	if err != nil || res.Msg.Attachment == nil {
		return res, err
	}
	a := res.Msg.Attachment
	key := c.key(req.Msg.NetworkId)
	c.check(a, req.Msg.NetworkId)
	c.s.mu.Lock()
	was := c.s.shares[key]
	woke := was != nil && c.s.idle(was)
	c.s.mu.Unlock()
	if was == nil {
		return res, nil
	}
	k := work{Attachment: a.Id, Aliases: slices.Sorted(slices.Values(req.Msg.Aliases)), V4: addr(a.Ipv4), V6: addr(a.Ipv6), Since: c.s.o.Now()}
	err = c.s.change(ctx, key, func(x *share) bool {
		if x.Work[req.Msg.WorkloadId].equal(k) {
			return false
		}
		if x.Work == nil {
			x.Work = map[string]work{}
		}
		x.Work[req.Msg.WorkloadId] = k
		return true
	})
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("save where this runs, so other machines find it: %w", err))
	}
	if woke { // as in EnsureNetwork: a long image pull was in between
		c.s.push(ctx)
	}
	c.s.Kick()
	return res, nil
}

// check blanks an address a node may not have, which is every one while it was
// given no range: this server's router would send requests to it, and it could
// be another environment's.
func (c *client) check(a *networkv1.Attachment, network string) {
	if c.node == "" {
		return
	}
	c.s.mu.Lock()
	x := c.s.shares[c.node+"/"+network]
	c.s.mu.Unlock()
	for _, p := range []*string{&a.Ipv4, &a.Ipv6} {
		if *p == "" {
			continue
		}
		if ip := addr(*p); x == nil || !x.owns(ip) {
			if x != nil {
				c.s.log.Warn("a node named an address outside its own range; it is not used", "node", c.node, "network", network, "address", nodes.Clean(*p, 60))
			}
			*p = ""
		}
	}
}

// Detach takes the workload off the list whatever the machine answers: it ends
// because this server says so, and a node that refuses must not stay in the environment for it.
func (c *client) Detach(ctx context.Context, req *connect.Request[networkv1.DetachRequest]) (*connect.Response[networkv1.DetachResponse], error) {
	res, err := c.NetworkServiceClient.Detach(ctx, req)
	c.s.mu.Lock()
	key, id := "", c.id()
	for k, x := range c.s.shares {
		for _, w := range x.Work {
			if x.Node == id && w.Attachment == req.Msg.AttachmentId {
				key = k
			}
		}
	}
	c.s.mu.Unlock()
	if key != "" {
		if serr := c.s.change(ctx, key, func(x *share) bool {
			maps.DeleteFunc(x.Work, func(_ string, w work) bool { return w.Attachment == req.Msg.AttachmentId })
			return true
		}); serr != nil { // the next look at the machine finds it gone
			c.s.log.Warn("forgetting where a workload ran", "node", id, "err", serr)
		}
		c.s.Kick()
	}
	return res, err
}

// SetServices also names the server's own endpoints on the other machines, whose
// workloads come through the tunnel for them (net/bridge: services.go). They are
// set again after a restart of the server, which is what answers there.
func (c *client) SetServices(ctx context.Context, req *connect.Request[networkv1.SetServicesRequest]) (*connect.Response[networkv1.SetServicesResponse], error) {
	res, err := c.NetworkServiceClient.SetServices(ctx, req)
	if err != nil || c.node != "" {
		return res, err
	}
	var own []work
	for _, x := range req.Msg.Services {
		own = append(own, work{Aliases: slices.Sorted(slices.Values(x.Aliases)), V4: addr(res.Msg.GatewayIpv4)})
	}
	c.s.mu.Lock()
	changed := !slices.EqualFunc(c.s.own[req.Msg.NetworkId], own, work.equal)
	if changed {
		if c.s.own == nil {
			c.s.own = map[string][]work{}
		}
		c.s.own[req.Msg.NetworkId] = own
	}
	c.s.mu.Unlock()
	if changed {
		c.s.Kick()
	}
	return res, nil
}

func (c *client) DeleteNetwork(ctx context.Context, req *connect.Request[networkv1.DeleteNetworkRequest]) (*connect.Response[networkv1.DeleteNetworkResponse], error) {
	res, err := c.NetworkServiceClient.DeleteNetwork(ctx, req)
	if err == nil {
		if derr := c.s.drop(ctx, c.key(req.Msg.Id)); derr != nil {
			c.s.log.Warn("giving an address range back", "node", c.node, "err", derr)
		}
		c.s.Kick()
	}
	return res, err
}

func (c *client) ListAttachments(ctx context.Context, req *connect.Request[networkv1.ListAttachmentsRequest]) (*connect.Response[networkv1.ListAttachmentsResponse], error) {
	res, err := c.NetworkServiceClient.ListAttachments(ctx, req)
	if err == nil {
		for _, a := range res.Msg.Attachments {
			c.check(a, a.NetworkId)
		}
	}
	return res, err
}

// push tells the machines what changed and waits a moment for them: a start
// that needs the way there should find it. One that is slow hears it later.
func (s *Service) push(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, s.dur(setPush))
	defer cancel()
	s.tell(ctx)
}

func (s *Service) name(m *machine) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nameOf(m.id)
}

func (s *Service) nameOf(id string) string {
	if id == nodes.ServerID {
		return "the server"
	}
	if m := s.live[id]; m != nil {
		return m.Name
	}
	return id
}

// idle reports whether nothing of an environment runs on a node or is about to.
// Then the node hears nothing of it any more, and the others take nothing from
// there: its network may stay for the next start, and is no way in. Callers hold mu.
func (s *Service) idle(x *share) bool {
	return x.Node != nodes.ServerID && len(x.Work) == 0 && s.o.Now().Sub(x.asked) >= s.dur(setRefresh)
}

// inUse are ranges a network on a machine cannot have: those of the networks the
// machine is in, of the server's, whose router goes everywhere, and what the
// machine has for its other environments. Callers hold mu.
func (s *Service) inUse(m *machine, network string) []netip.Prefix {
	out := s.o.Taken()
	if server := s.live[nodes.ServerID]; server != nil {
		out = append(out, server.nets...)
	}
	if m == nil {
		return out
	}
	out = append(out, m.nets...)
	for n, p := range m.has {
		if n != network {
			out = append(out, p)
		}
	}
	return out
}

// moves reports whether an environment gets another range on this machine with
// its next deployment. has are the claims of all shares. Callers hold mu.
func (s *Service) moves(x *share, has map[netip.Prefix]*share) bool {
	return !x.V4.IsValid() || has[x.V4] != x || overlaps(s.inUse(s.live[x.Node], x.Network), x.V4)
}

// assign gives a network on a machine its ranges, or the ones it has. An
// environment keeps its range for good unless this machine cannot use it. It
// also reports whether the other machines have to hear of it.
func (s *Service) assign(ctx context.Context, m *machine, spec *networkv1.NetworkSpec) (share, bool, error) {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.mu.Lock()
	next := share{Node: m.id, Network: spec.Id, Environment: spec.EnvironmentId, Project: spec.ProjectId, Given: s.o.Now()}
	was := s.shares[next.key()]
	taken, avoid := s.taken(), s.inUse(m, spec.Id)
	woke := was != nil && s.idle(was)
	if was != nil {
		next = *was
		next.Old, next.Work = slices.Clone(was.Old), maps.Clone(was.Work)
	}
	if was == nil || s.moves(was, claims(s.ordered())) {
		if was != nil && was.V4.IsValid() {
			next.Old = append(next.Old, was.V4)
		}
		cur, picked := m.has[spec.Id]
		if was == nil && picked && !taken[cur] && !overlaps(avoid, cur) && overlaps(s.pools, cur) { // it was there before the others were, and nobody else has it
			next.V4 = cur
		} else {
			p, last, ok := free4(s.pools, s.in.Last, taken, avoid, s.nets())
			if !ok {
				err := s.exhausted(m)
				s.full = err.Error()
				s.mu.Unlock()
				return share{}, false, err
			}
			next.V4, s.in.Last, s.full = p, last, ""
		}
		next.Given = s.o.Now()
		taken[next.V4] = true
	}
	if setIPv6.Get(s.cfg, config.Instance) && !next.V6.IsValid() {
		next.V6 = free6(s.in.Own6, next.V4, taken)
	}
	changed := was == nil || next.V4 != was.V4 || next.V6 != was.V6
	if next.asked = s.o.Now(); !changed {
		was.asked = next.asked
	}
	s.mu.Unlock()
	if !changed {
		return next, woke, nil
	}
	if err := errors.Join(s.saveShare(ctx, next), s.saveInstall(ctx)); err != nil {
		return share{}, false, fmt.Errorf("save the address range of this environment: %w", err)
	}
	s.mu.Lock()
	s.shares[next.key()] = &next
	s.mu.Unlock()
	return next, true, nil
}

// exhausted says that no range is left on a machine (nil: for the machines
// themselves), and why. Callers hold mu.
func (s *Service) exhausted(m *machine) error {
	n, used, blocked := poolSize(s.pools), 0, []string{}
	taken := s.taken()
	nets := s.inUse(nil, "")
	if m != nil {
		nets = append(nets, m.nets...)
	}
	for i := range n {
		if taken[index(s.pools, i)] {
			used++
		}
	}
	for _, p := range nets {
		if overlaps(s.pools, p) && !slices.Contains(blocked, p.String()) {
			blocked = append(blocked, p.String())
		}
	}
	where := ""
	if m != nil {
		where = " on " + s.nameOf(m.id)
	}
	text := fmt.Sprintf("no address range is free%s: network.ipv4_pool (%s) has %d, and %d are in use", where, list(s.pools), n, used)
	if len(blocked) > 0 {
		text += fmt.Sprintf(", and the networks %s are in use there already", strings.Join(blocked, ", "))
	}
	return fmt.Errorf("%s. Every environment takes one on each machine it runs on. Add another range: kild config set network.ipv4_pool %q", text, list(append(slices.Clone(s.pools), netip.MustParsePrefix(s.suggest()))))
}
