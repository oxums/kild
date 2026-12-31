package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/agent"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	kconnect "github.com/lu2000luk/kild/core/connect"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/doctor"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/mesh"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
	"github.com/lu2000luk/kild/gen/kild/node/v1/nodev1connect"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// The network between nodes (core/mesh, D353): the API, what the service needs
// from the rest of the server, and the image registry nodes pull from.

// nodePulls is the registry's side for nodes.
type nodePulls struct {
	once sync.Once
	lis  *registry.NodeListener

	mu   sync.Mutex
	sent map[string]string // the login each node has, by id
}

const bridgeComponent = "net/bridge"

func (s *Server) newMesh() *mesh.Service {
	raw := &deploy.HostComponents{Host: s.host, Store: s.st, Agent: s.agent, Nodes: s.nodes, Logins: s.regLogins()}
	return mesh.New(mesh.Options{Store: s.st, Config: s.cfg, Logger: s.log.With("area", "mesh"), Publish: s.bus.PublishEphemeral,
		Machines: s.meshMachines, Network: raw.Network, Carry: s.nodes.Carry,
		Instance: func(ctx context.Context, machine string) string {
			if machine != nodes.ServerID {
				return deploy.NodeInstance(machine, deploy.KindNetwork)
			}
			return serverNetwork(ctx, raw)
		},
		BridgePool: func(ctx context.Context) string { return s.bridgePool(ctx, serverNetwork(ctx, raw)) },
		Addresses:  s.meshAddresses,
		Taken: func() []netip.Prefix {
			if p, err := netip.ParsePrefix(kconnect.SetPoolBase.Get(s.cfg, config.Instance)); err == nil {
				return []netip.Prefix{p}
			}
			return nil
		},
		Gone: func(ctx context.Context, env string) (bool, error) {
			_, err := s.st.GetEnvironment(ctx, env)
			if errors.Is(err, store.ErrNotFound) {
				return true, nil
			}
			return false, err
		},
		Install: s.installWireGuard, Serve: s.serveNodePulls, Visit: s.sendRegistryLogin,
		Moved: func(env string) { // private KV and queue endpoints listen on its gateway address
			if s.qr != nil && s.qr.compat != nil {
				s.qr.compat.svc.Kick(env)
			}
		},
	})
}

// serverNetwork is the network component environments on the server use unless
// one is bound: the default, or the only one.
func serverNetwork(ctx context.Context, comps *deploy.HostComponents) string {
	list, err := comps.Instances(ctx, deploy.KindNetwork)
	if err != nil {
		return ""
	}
	list = slices.DeleteFunc(list, func(ci *domain.ComponentInstance) bool { return !ci.Enabled })
	for _, ci := range slices.Backward(list) { // the store's own default comes after the agent's and wins
		if ci.IsDefault {
			return ci.ID
		}
	}
	if len(list) == 1 {
		return list[0].ID
	}
	return ""
}

// bridgePool is where the server's network component takes ranges from now.
func (s *Server) bridgePool(ctx context.Context, instance string) string {
	var raw []byte
	if _, name, ok := deploy.ParseAgentID(instance); ok {
		if ac, ok := s.agent.(agentComponents); ok {
			list, _ := ac.Components(ctx) // unreachable: asked again soon
			for _, ci := range list {
				if ci.Name == name {
					raw = ci.Config
				}
			}
		}
	} else if s.host != nil && instance != "" {
		if c, err := s.host.Config(ctx, instance); err == nil {
			raw = c.Config
		}
	}
	var c struct {
		Pool string `json:"ipv4Pool"`
	}
	_ = json.Unmarshal(raw, &c) // none: the setting's own default
	return c.Pool
}

// meshAddresses are where other machines may find this one: its own addresses, and those that lead straight to it from outside.
func (s *Server) meshAddresses(ctx context.Context) []string {
	f, _ := agent.ThisMachine(cmp.Or(s.dataDir, "."))
	out := nodes.FactsOf(f).Addresses
	for _, h := range s.nodes.Hosts(ctx) {
		if !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out
}

// installWireGuard is the command that installs WireGuard's tools on a machine, from this server's own list.
func (s *Server) installWireGuard(ctx context.Context, machine string) string {
	if machine == nodes.ServerID {
		machine = ""
	}
	c, ok := s.agentOf(machine).(interface {
		CheckRequirements(ctx context.Context, components []string, fresh bool) (*agentv1.CheckRequirementsResponse, error)
	})
	if !ok {
		return ""
	}
	found, err := c.CheckRequirements(ctx, []string{bridgeComponent}, false)
	if err != nil {
		return ""
	}
	desc, err := s.host.Describe(ctx, bridgeComponent)
	if err != nil {
		return ""
	}
	for _, r := range desc.Requirements {
		if strings.HasPrefix(r.Name, "wg ") {
			_, cmd := nodeInstall(require.Explain(r, agent.FactsFromProto(found.GetFacts()), require.Found{}))
			return cmd
		}
	}
	return ""
}

// ---- images for nodes ----

func (s *Server) serveNodePulls(at netip.Addr) int {
	if l := s.nodeRegistry(); l != nil {
		return l.Listen(at)
	}
	return 0
}

// nodeRegistry is the registry as nodes see it, nil while there is none.
func (s *Server) nodeRegistry() *registry.NodeListener {
	if s.cache.reg == nil {
		return nil
	}
	s.pulls.once.Do(func() {
		s.pulls.lis = s.cache.reg.ForNodes(registry.NodeAccess{Login: s.nodes.RegistryNode, Images: s.nodeImageRefs, Around: s.routers.door, Relay: s.routers.relay})
	})
	return s.pulls.lis
}

// servePulls answers a node that pulls over its own connection to the server,
// which it does while the packets between nodes go over that one too (D428).
func (s *Server) servePulls(w http.ResponseWriter, r *http.Request) {
	l := s.nodeRegistry()
	if l == nil || !mesh.SetRegistry.Get(s.cfg, config.Instance) {
		http.Error(w, "this server's registry is off for nodes", http.StatusNotFound)
		return
	}
	l.Pulls().ServeHTTP(w, r)
}

// nodeImageRefs are the images in this server's registry that something it placed on the node uses.
func (s *Server) nodeImageRefs(ctx context.Context, node string) ([]string, error) {
	refs, err := s.sbx().ImagesOn(ctx, node)
	if err != nil {
		return nil, err
	}
	mine, err := s.placedImages(ctx, node)
	refs = append(refs, mine...)
	var out []string
	for _, r := range refs {
		if own, ok := registry.Own(s.cfg, r); ok {
			out = append(out, own)
		}
	}
	return out, err
}

// sendRegistryLogin gives a node its login when it has none, or another one than it should.
func (s *Server) sendRegistryLogin(ctx context.Context, node string) {
	req := &nodev1.SetRegistryRequest{}
	if at := s.mesh.Registry(); at.IsValid() {
		req.Host, req.Username, req.Password, req.OverLink = at.String(), node, s.nodes.RegistryPassword(node), s.mesh.IsCarried(node)
	}
	key := fmt.Sprint(req.Host, " ", req.Password, " ", req.OverLink)
	s.pulls.mu.Lock()
	same := s.pulls.sent[node] == key
	s.pulls.mu.Unlock()
	if same || req.Host == "" && !s.registryStopped(node) {
		return
	}
	_, err := nodev1connect.NewNodeAgentServiceClient(s.nodes.Client(node), "http://kild-agent").SetRegistry(ctx, connect.NewRequest(req))
	if err != nil && connect.CodeOf(err) != connect.CodeUnimplemented { // an older agent: nothing to tell it
		s.log.Debug("giving a node its login for the image registry", "node", node, "err", err)
		return
	}
	s.pulls.mu.Lock()
	defer s.pulls.mu.Unlock()
	if s.pulls.sent == nil {
		s.pulls.sent = map[string]string{}
	}
	s.pulls.sent[node] = key
}

// forgetRegistryLogin has a node that connected again get its login once more:
// it may have been set up anew, or restored from a backup, and lost it.
func (s *Server) forgetRegistryLogin(node string) {
	if !mesh.SetRegistry.Get(s.cfg, config.Instance) {
		return // whoever still has one has to be told to drop it
	}
	s.pulls.mu.Lock()
	defer s.pulls.mu.Unlock()
	delete(s.pulls.sent, node)
}

// registryStopped: the registry is not only closed for a moment (a restart), but off for nodes.
func (s *Server) registryStopped(node string) bool {
	s.pulls.mu.Lock()
	defer s.pulls.mu.Unlock()
	return s.pulls.sent[node] != "" && !mesh.SetRegistry.Get(s.cfg, config.Instance)
}

// nodeImage is an image as a node asks for it. One of this server's registry
// goes through the network between nodes; without a way there the start fails
// with that reason, instead of "unauthorized" or "not found" from containerd.
func (s *Server) nodeImage(node, ref string) (string, error) {
	if _, own := registry.Own(s.cfg, ref); !own {
		return ref, nil
	}
	if !mesh.SetRegistry.Get(s.cfg, config.Instance) {
		return "", problem(http.StatusConflict, "registry_not_shared", "The node cannot pull this image", registry.ErrNotForNodes(ref, "registry.mesh is off. Turn it on: kild config set registry.mesh true").Error())
	}
	if err := s.mesh.Reaches(node); err != nil {
		var p *nodes.Problem
		why := err.Error()
		if errors.As(err, &p) {
			why = p.Detail
		}
		return "", problem(http.StatusServiceUnavailable, "node_no_path", "The node cannot pull this image", registry.ErrNotForNodes(ref, why).Error())
	}
	at := s.mesh.Registry()
	if !at.IsValid() {
		return "", problem(http.StatusServiceUnavailable, "node_no_path", "The node cannot pull this image",
			registry.ErrNotForNodes(ref, "the registry is not open on the network between nodes yet. Try again in a moment; if it stays so, look at the server's log: sudo journalctl -u kild -n 50").Error())
	}
	return registry.ForNode(s.cfg, ref, at), nil
}

// ---- what the nodes page shows ----

// nodeWarnings adds what the network between the nodes, the routers and the Internet access rules have to say about one.
func (s *Server) nodeWarnings(n *nodes.Node, ports map[string][]nodes.CarriedPort) {
	n.Warnings = append(append(n.Warnings, s.mesh.Warnings(n.ID)...), s.routers.Warnings(n.ID)...)
	if n.Ports = ports[n.ID]; len(n.Ports) > 0 && n.Drain != nil {
		n.Warnings = append(n.Warnings, "Draining it does not move the ports that open here, so nobody can connect to them once it is off: "+portNames(n.Ports)+". Open them on another server first: kild ports via <service> <port> <server>")
	}
	if why := s.deploy.NodeRulesLate(n.ID); why != "" {
		n.Warnings = append(n.Warnings, "It does not have the server's changed Internet access rules yet: "+why)
	}
}

// listNodes are the nodes, each with its warnings.
func (s *Server) listNodes(ctx context.Context) ([]nodes.Node, error) {
	list, err := s.nodes.List(ctx)
	ports := s.deploy.CarriedPorts()
	for i := range list {
		s.nodeWarnings(&list[i], ports)
	}
	return list, err
}

// meshDoctor is one row for the paths between machines; none with one machine.
func (s *Server) meshDoctor() []doctor.Check {
	o := s.mesh.Overview("")
	if !o.On && o.Problem == "" {
		return nil
	}
	c := doctor.Check{ID: "node.mesh", Group: doctor.GroupComponents, Title: "Network between nodes", Status: doctor.OK, Value: fmt.Sprintf("%d direct, %d relayed", o.Direct, o.Relayed)}
	if o.Carried > 0 {
		c.Value += fmt.Sprintf(", %d without UDP", o.Carried)
	}
	if o.Problem != "" {
		c.Status, c.Value, c.Detail = doctor.Warn, "not current", o.Problem
	}
	for _, p := range o.Paths {
		if p.State == mesh.Down {
			c.Status, c.Value = doctor.Warn, fmt.Sprintf("%d of %d paths down", o.Down, o.Total)
			c.Detail = p.AName + " and " + p.BName + " cannot talk, so services on one do not reach the other. " + p.Reason
			c.Fix, c.Command = p.Fix, p.Command
			if p.On != "" && p.On != nodes.ServerID {
				c.Fix += " (run it on " + p.On + ")"
			}
			break
		}
	}
	return []doctor.Check{c}
}

func (s *Server) registerMesh() {
	tags := []string{"Nodes"}
	type pathOut struct{ Body mesh.Path }

	type meshIn struct {
		Node string `query:"node" doc:"Only the paths of this machine (id or name; server for the server's own)."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-mesh", Method: http.MethodGet, Path: "/v1/nodes/mesh", Tags: tags,
		Summary: "The network between nodes (instance admins)",
		Description: "Every machine's side of it, and how each two talk: directly, through the server, or not at all, with the reason and the command that fixes it. From what the server knows already, so nothing is waited for. " +
			"Live: mesh.changed on the nodes topic says when to read it again. With one machine there is no such network and on is false."},
		func(ctx context.Context, in *meshIn) (*struct{ Body mesh.Overview }, error) {
			if _, err := s.nodesAdmin(ctx, authz.Read); err != nil {
				return nil, s.fail(err)
			}
			node := in.Node
			if node != "" && node != nodes.ServerID {
				n, err := s.nodes.Get(ctx, node)
				if err != nil {
					return nil, s.fail(err)
				}
				node = n.ID
			}
			return &struct{ Body mesh.Overview }{s.mesh.Overview(node)}, nil
		})

	type meshTestIn struct {
		Body struct {
			A string `json:"a" doc:"A machine's id or name; server for the server's own."`
			B string `json:"b"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "test-mesh-path", Method: http.MethodPost, Path: "/v1/nodes/mesh/test", Tags: tags,
		Summary:     "Test the path between two machines",
		Description: "Both try every address of the other now, and measure it. Answers when they hear each other, or after mesh.test.timeout with what is in the way."},
		func(ctx context.Context, in *meshTestIn) (*pathOut, error) {
			ctx, err := s.nodesAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			p, err := s.mesh.Test(ctx, in.Body.A, in.Body.B)
			if err != nil {
				return nil, s.fail(err)
			}
			return &pathOut{p}, nil
		})

	type meshRelayIn struct {
		Body struct {
			A     string `json:"a" doc:"A node's id or name."`
			B     string `json:"b"`
			Relay bool   `json:"relay" doc:"true: through the server, even when the direct path works. false: directly when it does."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-mesh-relay", Method: http.MethodPut, Path: "/v1/nodes/mesh/relay", Tags: tags,
		Summary:     "Send a path through the server, or not",
		Description: "For two nodes whose direct path works and is bad. The server passes that traffic on and could read it. mesh.relay sets the rule for all paths."},
		func(ctx context.Context, in *meshRelayIn) (*pathOut, error) {
			ctx, err := s.nodesAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			p, err := s.mesh.Prefer(ctx, in.Body.A, in.Body.B, in.Body.Relay)
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditMesh(ctx, "node.mesh.relay", p.ID, p.AName+" and "+p.BName, map[string]bool{"relay": in.Body.Relay})
			return &pathOut{p}, nil
		})

	type renumberIn struct {
		Confirm bool `query:"confirm" doc:"Required: every environment that moves gets other addresses."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "renumber-network", Method: http.MethodPost, Path: "/v1/network/renumber", Tags: tags,
		Summary: "Give environments new address ranges",
		Description: "For ranges that are in use in one of your own networks, or after network.ipv4_pool changed. Environments whose range is still good keep it. No container moves at once: an environment changes with its next deployment, " +
			"and both ranges work until its last old container is gone. Only the machines' own addresses change right away when one of your networks has them. Also makes a new /48 for IPv6. Needs confirm=true."},
		func(ctx context.Context, in *renumberIn) (*struct{ Body mesh.Renumbering }, error) {
			ctx, err := s.nodesAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			if !in.Confirm {
				return nil, problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required",
					"Environments whose address range is not in network.ipv4_pool, or is in use somewhere else, get a new one with their next deployment. Programs that remember an address instead of a name have to be changed. Repeat the request with ?confirm=true.")
			}
			r, err := s.mesh.Renumber(context.WithoutCancel(ctx))
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditMesh(ctx, "network.renumber", "mesh", "Network between nodes", map[string]int{"moves": len(r.Moves)})
			return &struct{ Body mesh.Renumbering }{r}, nil
		})
}

func (s *Server) auditMesh(ctx context.Context, action, id, name string, meta any) {
	if err := audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: action, TargetKind: "node", TargetID: id, TargetName: name, Meta: meta}); err != nil {
		s.log.Warn("writing the audit log", "action", action, "err", err)
	}
}
