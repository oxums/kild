package deploy

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/gen/kild/buildcache/v1/buildcachev1connect"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	"github.com/lu2000luk/kild/gen/kild/ingress/v1/ingressv1connect"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
	"github.com/lu2000luk/kild/gen/kild/source/v1/sourcev1connect"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
)

// Component kinds the engine drives, by their contract prefix (docs/04).
const (
	KindContainer = "c"
	KindBuilder   = "b"
	KindCache     = "bc"
	KindNetwork   = "net"
	KindIngress   = "n"
	KindSource    = "g"
	KindVolume    = "v"
)

// aspects maps a kind to its binding aspect in Resource.Bindings and
// Document.Bindings (docs/03 "Binding"). The network is per node: no aspect.
var aspects = map[string]string{KindContainer: "backend", KindBuilder: "builder", KindCache: "buildCache", KindIngress: "ingress", KindSource: "source", KindVolume: "volumeDriver"}

var setInstance = map[string]config.StringSetting{}

// SetAgent decides whether the server reaches host-side components through the kild agent.
var SetAgent = config.NewEnum("deploy.agent", "auto", []string{"auto", "on", "off"}, config.NeedsRestart(),
	config.Desc("Use the kild agent", "Reach the container backend, volume driver and network the root agent runs (agent.socket.path). "+
		"auto: on Linux when the agent token exists; on: always (start fails loudly in the log if the token cannot be read); off: never, components run in the server."))

func init() {
	names := map[string]string{KindContainer: "container backend", KindBuilder: "builder", KindCache: "build cache", KindNetwork: "network",
		KindIngress: "router (ingress)", KindSource: "source provider", KindVolume: "volume driver"}
	for _, k := range []string{KindContainer, KindBuilder, KindCache, KindNetwork, KindIngress, KindSource, KindVolume} {
		more := ""
		if k == KindContainer || k == KindVolume {
			more = " Services keep the data of their volumes where it is: one whose volumes would start empty with the new choice is not deployed, and says how to go on."
		}
		setInstance[k] = config.NewString("deploy.instance."+k, "",
			config.Desc("Default "+names[k], "Component instance id deployments use for the "+names[k]+" when the resource and environment bind none. "+
				"Empty: the instance marked default for its kind, or the only one."+more),
			config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment), config.IsAdvanced(), config.WidgetOf("instance:"+k))
	}
}

// Components reaches component instances through their contracts. The real
// implementation is HostComponents; tests substitute their own.
type Components interface {
	Container(id string) (containerv1connect.ContainerServiceClient, error)
	Builder(id string) (builderv1connect.BuilderServiceClient, error)
	Cache(id string) (buildcachev1connect.BuildCacheServiceClient, error)
	Network(id string) (networkv1connect.NetworkServiceClient, error)
	Ingress(id string) (ingressv1connect.IngressServiceClient, error)
	Source(id string) (sourcev1connect.SourceServiceClient, error)
	Volume(id string) (volumev1connect.VolumeServiceClient, error)
	// Instances lists the instances of a kind (to pick defaults and to sync every router).
	Instances(ctx context.Context, kind string) ([]*domain.ComponentInstance, error)
	// build.Host: builds resolve their source the way plan detection does (build.ResolveSource).
	build.Host
}

// AgentConn reaches the host-side components the kild agent runs as root
// (*agent.Client): the container backend, the volume driver, the network.
type AgentConn interface {
	Conn(name string) component.Conn
}

// NodeConns reaches the components of machines that joined this Kild (*nodes.Service, D350).
type NodeConns interface {
	Conn(node, name string) component.Conn
	// Has reports whether the node is part of this Kild (reachable or not).
	Has(node string) bool
}

// NetworkHook gives networks their ranges and notes who has which name, so
// machines find each other's (*mesh.Service, D353). node is the machine the
// component runs on, "" for the server's own.
type NetworkHook interface {
	Network(instance, node string, c networkv1connect.NetworkServiceClient) networkv1connect.NetworkServiceClient
}

// AgentID is the instance id of a component a kild agent runs: "agent:container"
// for the server's own machine, "agent@nd_x:gvisor" for a node's.
func AgentID(node, name string) string {
	if node == "" {
		return "agent:" + name
	}
	return "agent@" + node + ":" + name
}

// ParseAgentID reads an id AgentID made. It is the only place that knows the
// shape: node is "" for the server's own machine, ok false for every other id.
func ParseAgentID(id string) (node, name string, ok bool) {
	rest, ok := strings.CutPrefix(id, "agent")
	if !ok {
		return "", "", false
	}
	node, name, ok = strings.Cut(rest, ":")
	if !ok || name == "" {
		return "", "", false
	}
	if node == "" {
		return "", name, true
	}
	node, ok = strings.CutPrefix(node, "@")
	if !ok || node == "" {
		return "", "", false
	}
	return node, name, true
}

// OnAgent reports whether a kild agent runs the instance, here or on a node.
func OnAgent(id string) bool { _, _, ok := ParseAgentID(id); return ok }

// errNodeService: a binding says what runs a service, not where (placement, D356).
func errNodeService(id string) error {
	return fmt.Errorf("%s names a component of one node, and a service picks its nodes with its placement. "+
		"Bind the same component without the node (or clear the binding or deploy.instance.c), and choose nodes or regions under Where it runs in the service's Settings, Resources", id)
}

// agentInstances are the agent's default host-side instances by kind
// (core/agent ensureDefaults); with an agent they are the default bindings.
var agentInstances = map[string][2]string{KindContainer: {"container", "c/container"}, KindVolume: {"dir", "v/dir"}, KindNetwork: {"bridge", "net/bridge"}}

// AgentKinds are the kinds the agent runs, in the order a deployment needs them.
var AgentKinds = []string{KindContainer, KindNetwork, KindVolume}

// AgentComponent is the component of the agent's default instance of kind ("c/container"), "" if it runs none.
func AgentComponent(kind string) string { return agentInstances[kind][1] }

// AgentInstance is the id of the agent's default instance of kind ("agent:container"), if the agent runs that kind.
func AgentInstance(kind string) (string, bool) {
	a, ok := agentInstances[kind]
	return AgentID("", a[0]), ok
}

// NodeInstance is a node's own instance of a kind every agent runs ("agent@nd_x:bridge").
func NodeInstance(node, kind string) string { return AgentID(node, agentInstances[kind][0]) }

// HostComponents serves Components from the component host, and from the
// agent when one is set. Clients follow instance restarts, so they are built
// once per instance and kept.
type HostComponents struct {
	Host  *component.Host
	Store store.Store
	Agent AgentConn   // nil: no agent (dev mode, Windows, macOS); everything runs in the component host
	Nodes NodeConns   // nil: no other machines
	Mesh  NetworkHook // nil: every machine's network on its own
	Fleet *Fleet      // where services run (D356); nil: bindings mean the server's own components only
	// Logins gives what it starts the registry logins of its project (logins.go); nil: none.
	Logins Logins

	mu      sync.Mutex
	clients map[string]any
}

func hostClient[T any](h *HostComponents, id string, mk func(component.Conn) T) (T, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var zero T
	if node, _, _ := ParseAgentID(id); node != "" && (h.Nodes == nil || !h.Nodes.Has(node)) { // a removed node's clients are gone with it
		delete(h.clients, id)
	} else if c, ok := h.clients[id].(T); ok {
		return c, nil
	}
	conn, err := h.conn(id)
	if err != nil {
		return zero, err
	}
	if h.clients == nil {
		h.clients = map[string]any{}
	}
	c := mk(conn)
	h.clients[id] = c
	return c, nil
}

func (h *HostComponents) Container(id string) (containerv1connect.ContainerServiceClient, error) {
	return h.Fleet.Containers(id, h.container, h.conn)
}

func (h *HostComponents) container(id string) (containerv1connect.ContainerServiceClient, error) {
	return hostClient(h, id, func(c component.Conn) containerv1connect.ContainerServiceClient {
		cl := containerv1connect.NewContainerServiceClient(c.HTTPClient, c.BaseURL)
		if h.Logins != nil {
			return loginClient{cl, h.Logins}
		}
		return cl
	})
}

func (h *HostComponents) Builder(id string) (builderv1connect.BuilderServiceClient, error) {
	return hostClient(h, id, func(c component.Conn) builderv1connect.BuilderServiceClient {
		return builderv1connect.NewBuilderServiceClient(c.HTTPClient, c.BaseURL)
	})
}

func (h *HostComponents) Cache(id string) (buildcachev1connect.BuildCacheServiceClient, error) {
	return hostClient(h, id, func(c component.Conn) buildcachev1connect.BuildCacheServiceClient {
		return buildcachev1connect.NewBuildCacheServiceClient(c.HTTPClient, c.BaseURL)
	})
}

func (h *HostComponents) Network(id string) (networkv1connect.NetworkServiceClient, error) {
	return h.Fleet.Networks(id, h.network)
}

func (h *HostComponents) network(id string) (networkv1connect.NetworkServiceClient, error) {
	return hostClient(h, id, func(c component.Conn) networkv1connect.NetworkServiceClient {
		n := networkv1connect.NewNetworkServiceClient(c.HTTPClient, c.BaseURL)
		if h.Mesh == nil {
			return n
		}
		node, _, _ := ParseAgentID(id)
		return h.Mesh.Network(id, node, n)
	})
}

func (h *HostComponents) Ingress(id string) (ingressv1connect.IngressServiceClient, error) {
	return hostClient(h, id, func(c component.Conn) ingressv1connect.IngressServiceClient {
		return ingressv1connect.NewIngressServiceClient(c.HTTPClient, c.BaseURL)
	})
}

func (h *HostComponents) Source(id string) (sourcev1connect.SourceServiceClient, error) {
	return hostClient(h, id, func(c component.Conn) sourcev1connect.SourceServiceClient {
		return sourcev1connect.NewSourceServiceClient(c.HTTPClient, c.BaseURL)
	})
}

func (h *HostComponents) Volume(id string) (volumev1connect.VolumeServiceClient, error) {
	return h.Fleet.Volumes(id, h.volume, h.conn)
}

func (h *HostComponents) volume(id string) (volumev1connect.VolumeServiceClient, error) {
	return hostClient(h, id, func(c component.Conn) volumev1connect.VolumeServiceClient {
		return volumev1connect.NewVolumeServiceClient(c.HTTPClient, c.BaseURL)
	})
}

// Provides are the features the component of an instance has by its own words
// ("volume.claim"), also while the instance is down. ok false: not one of this server's.
func (h *HostComponents) Provides(ctx context.Context, id string) (features []string, ok bool) {
	for _, in := range h.List() {
		if in.ID == id {
			info, err := h.Host.Describe(ctx, in.Component) // cached
			if err != nil {
				return nil, false
			}
			return info.Provides, true
		}
	}
	return nil, false
}

// List lists the running component instances (build.Host).
func (h *HostComponents) List() []component.Snapshot {
	if h.Host == nil {
		return nil
	}
	return h.Host.List()
}

// Conn reaches an instance's socket (build.Host).
func (h *HostComponents) Conn(id string) (component.Conn, error) { return h.conn(id) }

func (h *HostComponents) conn(id string) (component.Conn, error) {
	if node, name, ok := ParseAgentID(id); ok && node != "" {
		if h.Nodes == nil {
			return component.Conn{}, fmt.Errorf("component instance %s runs on another node, and this server keeps no nodes", id)
		}
		if !h.Nodes.Has(node) {
			return component.Conn{}, fmt.Errorf("component instance %s: its node was removed from Kild: %w", id, component.ErrNotFound)
		}
		return h.Nodes.Conn(node, name), nil
	} else if ok {
		if h.Agent == nil {
			return component.Conn{}, fmt.Errorf("component instance %s runs under the kild agent, but this server has no agent connection (deploy.agent is off, or the agent token was missing at start). "+
				"Start the agent (systemctl start kild-agent) and restart kild, or bind another instance in Settings → Components", id)
		}
		return h.Agent.Conn(name), nil
	}
	if h.Host == nil {
		return component.Conn{}, fmt.Errorf("component instance %s: no component host", id)
	}
	return h.Host.Conn(id)
}

// Instances lists the store's instances of a kind; with an agent, its
// host-side instance comes first and is the default unless the store marks
// one of its own default.
func (h *HostComponents) Instances(ctx context.Context, kind string) ([]*domain.ComponentInstance, error) {
	list, err := h.Store.ListComponentInstances(ctx, kind)
	if a, ok := agentInstances[kind]; ok && h.Agent != nil && err == nil {
		list = append([]*domain.ComponentInstance{{ID: AgentID("", a[0]), Kind: kind, Component: a[1], Name: a[0], IsDefault: true, Enabled: true}}, list...)
	}
	return list, err
}

// bindings resolves the component instance of every kind for a resource:
// the resource's binding, the environment's, deploy.instance.<kind>, the
// default instance, or the only one (docs/03 "Binding"). Disabled instances
// are not picked by default. Missing optional kinds are left out.
func (e *Engine) bindings(ctx context.Context, chain config.Chain, doc *domain.Document, r *domain.Resource) (map[string]string, error) {
	out := map[string]string{}
	for kind := range setInstance {
		id, _, err := e.resolve(ctx, chain, doc, r, kind)
		if err != nil {
			return nil, err
		}
		if id != "" {
			out[kind] = id
		}
	}
	return out, nil
}

// Where a resolved binding came from (Binding).
const (
	FromResource    = "resource"
	FromEnvironment = "environment"
	FromSetting     = "setting"
	FromDefault     = "default"
	FromOnly        = "only"
)

// resolve picks kind's instance for r and says where the choice came from; "" when there is none.
func (e *Engine) resolve(ctx context.Context, chain config.Chain, doc *domain.Document, r *domain.Resource, kind string) (string, string, error) {
	id, from, err := e.pick(ctx, chain, doc, r, kind)
	if node, _, _ := ParseAgentID(id); node != "" && err == nil {
		return "", "", errNodeService(id)
	}
	return id, from, err
}

func (e *Engine) pick(ctx context.Context, chain config.Chain, doc *domain.Document, r *domain.Resource, kind string) (string, string, error) {
	if kind == KindContainer && r.Kind == domain.KindVM {
		return e.pickVM(ctx, chain, r) // vm_seam.go
	}
	if a := aspects[kind]; a != "" {
		if id := r.Bindings[a]; id != "" {
			return id, FromResource, nil
		}
		if doc != nil && doc.Bindings[a] != "" {
			return doc.Bindings[a], FromEnvironment, nil
		}
	}
	if id := setInstance[kind].Get(e.cfg, chain); id != "" {
		return id, FromSetting, nil
	}
	list, err := e.comps.Instances(ctx, kind)
	if err != nil {
		return "", "", err
	}
	var enabled []*domain.ComponentInstance
	def := ""
	for _, ci := range list {
		if kind == KindIngress && IsExposure(ci) {
			continue // an exposure fronts a router, it never is one (D88)
		}
		if ci.Component == ComponentVM {
			continue // it runs virtual machines only (vm_seam.go)
		}
		if ci.IsDefault {
			def = ci.ID // the last wins: the store's own default over the agent's (Instances lists the agent's first)
		}
		if ci.Enabled {
			enabled = append(enabled, ci)
		}
	}
	if def != "" {
		return def, FromDefault, nil
	}
	if len(enabled) == 1 {
		return enabled[0].ID, FromOnly, nil
	}
	return "", "", nil
}

// Binding resolves one kind's instance for r in env (nil r: what a resource
// that binds nothing inherits), and where it came from (From*).
func (e *Engine) Binding(ctx context.Context, env *domain.Environment, doc *domain.Document, r *domain.Resource, kind string) (string, string, error) {
	if r == nil {
		r = &domain.Resource{}
	}
	return e.resolve(ctx, e.chain(env.ProjectID, env.ID), doc, r, kind)
}

// missingBinding explains a kind with no instance, and how to fix it.
func missingBinding(kind string) string {
	what := map[string]string{KindContainer: "container backend", KindBuilder: "builder", KindNetwork: "network", KindIngress: "router", KindVolume: "volume driver"}[kind]
	return fmt.Sprintf("No %s is set up, so this deployment cannot run. Add one in Settings → Components (kind %q) and mark it default, "+
		"or set deploy.instance.%s to an instance id. In development, `kild dev` starts the fake components for you.", what, kind, kind)
}
