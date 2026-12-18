package sandbox

import (
	"context"
	"strings"

	"connectrpc.com/connect"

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
	if id == "" {
		rec.Message = "No network component is set up, so it has no network (loopback only)."
		return nil, nil
	}
	n, err := m.comps.Network(id)
	if err != nil {
		return nil, backendErr("attach the network", id, err)
	}
	var egress *networkv1.EgressPolicy
	if m.o.Egress != nil {
		if egress, err = m.o.Egress(ctx, rec.ProjectID, rec.EnvironmentID); err != nil {
			return nil, problem(409, "egress", "The project's egress policy cannot be applied", err.Error())
		}
	}
	netID := "sbx-" + rec.EnvironmentID // sandboxes of an environment share a network apart from its services
	if rec.Network == NetPrivate {
		netID = rec.EnvironmentID
	}
	ens, err := n.EnsureNetwork(ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{
		Id: netID, ProjectId: rec.ProjectID, EnvironmentId: rec.EnvironmentID, Ipv4: true}}))
	if err != nil {
		return nil, backendErr("create the sandbox network", id, err)
	}
	att, err := n.Attach(ctx, connect.NewRequest(&networkv1.AttachRequest{NetworkId: netID, WorkloadId: rec.ID, Aliases: []string{rec.ID, hostname(rec.ID)},
		Kind: networkv1.AttachmentKind_ATTACHMENT_KIND_NETNS, Egress: egress}))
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
