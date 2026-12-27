// Package egress is the core's egress policy and accounting (D89,
// docs/06-networking.md "Egress"). Policy lives here, never in a component:
//
//   - egress.mode (project or environment) and each service's egressMode
//     choose open (any public address; the node's deny list still applies)
//     or allowlist (only listed names and ranges);
//   - egress.allow and each service's egressAllow list names and ranges;
//   - egress.instance (or the service's "egress" binding) picks an egress
//     component (e/gateway, e/ts) whose path the project's traffic takes.
//
// The result is a networkv1.EgressPolicy the deploy engine hands to the
// network component with every attachment (deploy.EgressPolicy); the
// network component enforces it next to the workloads. Sandboxes and
// function runners call PolicyFor the same way and so default to the
// project's policy.
//
// Accounting reads each attachment's egress counters every
// egress.accounting.interval, diffs them and adds the bytes to hourly rows
// per project, environment and service (store.RecordEgressUsage).
package egress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/egress/allow"
	"github.com/lu2000luk/kild/core/store"
	egressv1 "github.com/lu2000luk/kild/gen/kild/egress/v1"
	"github.com/lu2000luk/kild/gen/kild/egress/v1/egressv1connect"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
)

// KindEgress is the egress contract's kind prefix.
const KindEgress = "e"

var scopes = config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

var (
	SetMode = config.NewEnum("egress.mode", "open", []string{"open", "allowlist"}, scopes, config.ClientVisible(),
		config.Desc("Outbound connections", "open: services may reach any public address (cloud metadata, private and special-purpose ranges stay blocked). "+
			"allowlist: only the names and ranges in egress.allow, a hard limit: a service can narrow it (Settings → Egress) but never widen it. Under open, a service can choose an allow-list of its own."))
	SetAllow = config.Register(config.Def{Key: "egress.allow", Kind: config.JSON, Default: []any{}, Scopes: []config.Scope{config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment},
		Client: true, Title: "Allowed destinations",
		Description: `Names ("api.stripe.com", "*.github.com") and address ranges ("203.0.113.0/24") every service may reach while an allow-list applies. A JSON list of strings.`})
	SetInstance = config.NewString("egress.instance", "", scopes, config.ClientVisible(), config.WidgetOf("instance:e"),
		config.Desc("Egress path", "The egress component instance (e/gateway, e/ts) the project's traffic leaves through. Empty: straight out through this host (e/direct). A service's \"egress\" binding overrides it."))
	setPathTTL = config.NewDuration("egress.path.cache", time.Minute, config.UnitOf("ms"), config.Range(0, 3_600_000), config.IsAdvanced(),
		config.Desc("Egress path cache", "How long the path an egress component returned for a project is reused before it is asked again. 0: ask on every attach."))
	setCallTimeout = config.NewDuration("egress.call.timeout", 15*time.Second, config.UnitOf("ms"), config.Range(100, 600_000), config.IsAdvanced(),
		config.Desc("Egress component timeout", "How long the core waits for an egress component (Ensure, status) before the deploy step fails with an explanation."))
	SetCheckURL = config.NewString("egress.check.url", "https://api.ipify.org",
		config.Desc("Address check URL", "Fetched from inside a project's network by \"Check address\": it must answer with the caller's public address as plain text (api.ipify.org, ifconfig.me/ip, icanhazip.com, or your own)."))
	SetCheckTimeout = config.NewDuration("egress.check.timeout", 10*time.Second, config.UnitOf("ms"), config.Range(500, 120_000),
		config.Desc("Address check timeout", "How long \"Check address\" waits for the check URL."))
	setAccountInterval = config.NewDuration("egress.accounting.interval", time.Minute, config.UnitOf("ms"), config.Range(5_000, 3_600_000),
		config.Desc("Accounting interval", "How often each workload's egress counters are read and added to the hourly usage."))
	setRetention = config.NewDuration("egress.accounting.retention", 90*24*time.Hour, config.UnitOf("ms"), config.Range(3_600_000, float64(3*365*24*time.Hour/time.Millisecond)),
		config.Desc("Usage kept", "Hourly egress usage older than this is deleted."))
)

// Service computes policies and keeps the accounting.
type Service struct {
	cfg   *config.Resolver
	st    store.Store
	comps deploy.Components
	log   *slog.Logger

	mu    sync.Mutex
	paths map[string]cachedPath // instance/project/node → path
	caps  map[string]*networkv1.Capabilities
	acct  accounting
}

type cachedPath struct {
	res *egressv1.EnsureResponse
	at  time.Time
}

// New builds the service. Wire it with deploy.EgressPolicy = s.Policy.
func New(cfg *config.Resolver, st store.Store, comps deploy.Components, log *slog.Logger) *Service {
	return &Service{cfg: cfg, st: st, comps: comps, log: log, paths: map[string]cachedPath{}, caps: map[string]*networkv1.Capabilities{},
		acct: accounting{last: map[string]counter{}}}
}

var (
	defMu sync.RWMutex
	def   *Service
)

// SetDefault makes s the service PolicyFor uses.
func SetDefault(s *Service) { defMu.Lock(); def = s; defMu.Unlock() }

// PolicyFor is the seam for sandboxes and function runners (docs/28 "Seams"):
// the egress policy of a workload of resource r (nil: a workload of the
// project with no settings of its own) in a project and environment. nil
// policy: the node's default (open, out through the host).
func PolicyFor(ctx context.Context, projectID, envID string, r *domain.Resource) (*networkv1.EgressPolicy, error) {
	defMu.RLock()
	s := def
	defMu.RUnlock()
	if s == nil {
		return nil, nil
	}
	return s.Policy(ctx, projectID, envID, r)
}

func (s *Service) chain(projectID, envID string) (config.Chain, error) {
	c := config.Chain{{Scope: config.ScopeInstance}}
	if projectID != "" {
		p, err := s.st.GetProject(context.Background(), projectID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: %w", deploy.ErrEgressUnread, err) // without the workspace's settings its gateway would look unset
		}
		if err == nil && p.WorkspaceID != "" {
			c = append(c, config.Ref{Scope: config.ScopeWorkspace, ID: p.WorkspaceID})
		}
		c = append(c, config.Ref{Scope: config.ScopeProject, ID: projectID})
	}
	if envID != "" {
		c = append(c, config.Ref{Scope: config.ScopeEnvironment, ID: envID})
	}
	return c, nil
}

// ServiceSettings are a resource's own egress settings (service config).
type ServiceSettings struct {
	Mode  string   `json:"egressMode"`  // "", inherit, open, allowlist
	Allow []string `json:"egressAllow"` // names and ranges
}

// SettingsOf reads a resource's egress settings from its spec.
func SettingsOf(r *domain.Resource) ServiceSettings {
	var spec struct {
		Config ServiceSettings `json:"config"`
	}
	if r != nil && len(r.Spec) > 0 {
		_ = json.Unmarshal(r.Spec, &spec) // a malformed spec reads as defaults, as in the deploy engine
	}
	return spec.Config
}

// Effective is a policy with where its parts came from, for the UI.
type Effective struct {
	Mode     string   `json:"mode" enum:"open,allowlist"`
	Allow    []string `json:"allow" doc:"Project (or environment) entries followed by the service's own; under a project allow-list, only the service's entries inside it (or the project's when it has none)."`
	Ignored  []string `json:"ignored,omitempty" doc:"Service entries outside the project's allow-list: ignored, because that list is a hard limit. Add them in Project → Egress to allow them."`
	Instance string   `json:"instance,omitempty" doc:"Egress component instance; empty: straight out through the host."`
}

// Resolve computes the effective settings without contacting any component.
func (s *Service) Resolve(projectID, envID string, r *domain.Resource) (Effective, error) {
	chain, err := s.chain(projectID, envID)
	if err != nil {
		return Effective{}, err
	}
	eff := Effective{Mode: SetMode.Get(s.cfg, chain), Instance: SetInstance.Get(s.cfg, chain)}
	list, err := ProjectAllow(s.cfg, chain)
	if err != nil {
		return eff, err
	}
	eff.Allow = list
	if r != nil {
		own := SettingsOf(r)
		if eff.Mode == "allowlist" {
			// The project's allow-list is a hard limit: a service can only narrow it.
			if own.Mode == "allowlist" && len(own.Allow) > 0 {
				var kept []string
				for _, e := range own.Allow {
					if allow.Within(list, e) {
						kept = append(kept, e)
					} else {
						eff.Ignored = append(eff.Ignored, e)
					}
				}
				eff.Allow = kept
			} else {
				eff.Ignored = append(eff.Ignored, own.Allow...)
			}
		} else {
			if own.Mode == "open" || own.Mode == "allowlist" {
				eff.Mode = own.Mode
			}
			eff.Allow = append(eff.Allow, own.Allow...)
		}
		if id := r.Bindings["egress"]; id != "" {
			eff.Instance = id
		}
	}
	return eff, nil
}

// ProjectAllow reads egress.allow for a chain.
func ProjectAllow(cfg *config.Resolver, chain config.Chain) ([]string, error) {
	raw, _ := cfg.Resolve(SetAllow.Key, chain).Value.([]any)
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		str, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("egress.allow holds %v, which is not a string: write names and ranges as a JSON list of strings, like [\"api.stripe.com\", \"203.0.113.0/24\"]", v)
		}
		out = append(out, str)
	}
	return out, nil
}

// Policy is deploy.EgressPolicy: the policy for one workload, on the node
// deploy.OnNode named (none: the server's own machine). nil when
// nothing differs from the node's default, so networks without egress
// capabilities keep working for projects that use none.
func (s *Service) Policy(ctx context.Context, projectID, envID string, r *domain.Resource) (*networkv1.EgressPolicy, error) {
	eff, err := s.Resolve(projectID, envID, r)
	if err != nil {
		return nil, err
	}
	if eff.Mode != "allowlist" && eff.Instance == "" {
		return nil, nil
	}
	pol := &networkv1.EgressPolicy{Allowlist: eff.Mode == "allowlist"}
	if pol.Allowlist {
		if pol.AllowCidrs, pol.AllowDomains, err = allow.Split(eff.Allow); err != nil {
			return nil, fmt.Errorf("egress allow-list: %w. Fix it in Project → Egress or the service's Settings → Egress", err)
		}
	}
	if eff.Instance != "" {
		res, err := s.ensure(ctx, eff.Instance, projectID)
		if err != nil {
			// Fail closed: a project bound to a gateway must never leak out
			// through the host's own address.
			return nil, deploy.NoWayOut{Err: err}
		}
		if node := deploy.NodeOf(ctx); node != "" && res.GetPath().GetWireguard() == nil {
			// On the node that port is nobody's, or another program's.
			return nil, deploy.NoWayOut{Never: true, Err: fmt.Errorf("egress instance %s sends project %s's traffic through a proxy on the server's own machine, which node %s cannot reach, and it is never sent out another way instead. "+
				"Run this on the server's own machine (node \"server\"; for new sandboxes the setting sandbox.node), or pick a WireGuard gateway (e/gateway) in Project → Egress: it works on every node", eff.Instance, projectID, node)}
		}
		pol.Path = res.GetPath()
	}
	return pol, nil
}

// Client reaches an egress instance.
func (s *Service) Client(id string) (egressv1connect.EgressServiceClient, error) {
	c, err := s.comps.Conn(id)
	if err != nil {
		return nil, err
	}
	return egressv1connect.NewEgressServiceClient(c.HTTPClient, c.BaseURL), nil
}

// ensure asks an egress instance for a project's path on ctx's node, cached for egress.path.cache.
func (s *Service) ensure(ctx context.Context, instance, projectID string) (*egressv1.EnsureResponse, error) {
	node := deploy.NodeOf(ctx)
	key := instance + "/" + projectID + "/" + node
	ttl := setPathTTL.Get(s.cfg, config.Instance)
	s.mu.Lock()
	if c, ok := s.paths[key]; ok && time.Since(c.at) < ttl {
		s.mu.Unlock()
		return c.res, nil
	}
	s.mu.Unlock()
	cl, err := s.Client(instance)
	if err != nil {
		return nil, fmt.Errorf("egress instance %s is not running (%v): start it in Settings → Components, or clear egress.instance for this project (Project → Egress) so traffic leaves through this host", instance, err)
	}
	cctx, cancel := context.WithTimeout(ctx, setCallTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	res, err := cl.Ensure(cctx, connect.NewRequest(&egressv1.EnsureRequest{ProjectId: projectID, NodeId: node}))
	if err != nil {
		return nil, fmt.Errorf("egress instance %s could not give project %s a path: %w. Open the instance in Settings → Components for its status and logs", instance, projectID, err)
	}
	if res.Msg.GetPath() == nil {
		return nil, fmt.Errorf("egress instance %s returned no path for project %s; the component is broken: check its logs in Settings → Components", instance, projectID)
	}
	s.mu.Lock()
	s.paths[key] = cachedPath{res: res.Msg, at: time.Now()}
	s.mu.Unlock()
	return res.Msg, nil
}

// Forget drops cached paths (an egress setting or instance changed).
func (s *Service) Forget() {
	s.mu.Lock()
	clear(s.paths)
	s.mu.Unlock()
}

// Network reaches a network instance.
func (s *Service) Network(id string) (networkv1connect.NetworkServiceClient, error) {
	c, err := s.comps.Conn(id)
	if err != nil {
		return nil, err
	}
	return networkv1connect.NewNetworkServiceClient(c.HTTPClient, c.BaseURL), nil
}

// networks lists the enabled network instances.
func (s *Service) networks(ctx context.Context) ([]string, error) {
	list, err := s.comps.Instances(ctx, deploy.KindNetwork)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, ci := range list {
		if ci.Enabled {
			out = append(out, ci.ID)
		}
	}
	return out, nil
}

// Capabilities of a network instance, cached.
func (s *Service) networkCaps(ctx context.Context, id string) (*networkv1.Capabilities, error) {
	s.mu.Lock()
	c := s.caps[id]
	s.mu.Unlock()
	if c != nil {
		return c, nil
	}
	n, err := s.Network(id)
	if err != nil {
		return nil, err
	}
	res, err := n.GetCapabilities(ctx, connect.NewRequest(&networkv1.GetCapabilitiesRequest{}))
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.caps[id] = res.Msg.GetCapabilities()
	s.mu.Unlock()
	return res.Msg.GetCapabilities(), nil
}

// Supports explains what a policy needs that the network cannot do ("" when it can).
func Supports(c *networkv1.Capabilities, p *networkv1.EgressPolicy) string {
	switch {
	case p == nil:
		return ""
	case p.Allowlist && !c.GetEgressAllowlist():
		return "this project's egress allow-list cannot be enforced: the network component does not support allow-lists. Use net/bridge, or set egress.mode back to open"
	case p.Path != nil && !c.GetEgressPaths():
		return "this project's egress path (e/gateway, e/ts) cannot be used: the network component does not support egress paths. Use net/bridge, or clear egress.instance"
	}
	return ""
}

// ErrUnsupported marks a policy the network cannot enforce.
var ErrUnsupported = errors.New("egress: unsupported by the network")

// Check fetches egress.check.url from inside a project's environment network
// with its policy, and compares the answer with the address the egress path
// should leave from ("verified from outside").
type CheckResult struct {
	Network  string `json:"network" doc:"Network instance the probe ran in."`
	Observed string `json:"observed,omitempty" doc:"The address the check URL saw."`
	Expected string `json:"expected,omitempty" doc:"The address the egress path should leave from, when known."`
	Match    bool   `json:"match" doc:"Observed equals expected (false when nothing is expected)."`
	Status   int    `json:"status" doc:"HTTP status of the check URL; 0 when it failed."`
	Error    string `json:"error,omitempty" doc:"Why it failed and how to fix it."`
	URL      string `json:"url"`
	Took     int64  `json:"tookMs"`
}

// Check runs the address check for an environment of a project.
func (s *Service) Check(ctx context.Context, projectID, envID string) (CheckResult, error) {
	chain, err := s.chain(projectID, envID)
	if err != nil {
		return CheckResult{}, err
	}
	out := CheckResult{URL: SetCheckURL.Get(s.cfg, chain)}
	pol, err := s.Policy(ctx, projectID, envID, nil)
	if err != nil {
		return out, err
	}
	if inst := SetInstance.Get(s.cfg, chain); inst != "" {
		if res, err := s.ensure(ctx, inst, projectID); err == nil {
			out.Expected = res.GetPublicAddress()
		}
	}
	nets, err := s.networks(ctx)
	if err != nil {
		return out, err
	}
	if len(nets) == 0 {
		return out, fmt.Errorf("no network component is running, so nothing can be checked from inside a project network: add net/bridge (or net/fake in development) in Settings → Components")
	}
	out.Network = s.envNetwork(ctx, envID, nets)
	caps, err := s.networkCaps(ctx, out.Network)
	if err != nil {
		return out, err
	}
	if !caps.GetProbe() {
		return out, fmt.Errorf("network %s cannot run probes (its capabilities lack probe): upgrade it, or check by hand with `kild shell <service>` and `curl %s`", out.Network, out.URL)
	}
	if why := Supports(caps, pol); why != "" {
		return out, fmt.Errorf("%w: %s", ErrUnsupported, why)
	}
	n, err := s.Network(out.Network)
	if err != nil {
		return out, err
	}
	start := time.Now()
	timeout := SetCheckTimeout.Get(s.cfg, chain)
	cctx, cancel := context.WithTimeout(ctx, timeout+5*time.Second)
	defer cancel()
	res, err := n.Probe(cctx, connect.NewRequest(&networkv1.ProbeRequest{NetworkId: envID, Url: out.URL, Egress: pol, TimeoutMs: uint32(timeout.Milliseconds())}))
	out.Took = time.Since(start).Milliseconds()
	if err != nil {
		return out, fmt.Errorf("probe through network %s: %w", out.Network, err)
	}
	out.Status, out.Error = int(res.Msg.Status), res.Msg.Error
	if out.Status == 200 {
		out.Observed = firstLine(res.Msg.Body)
		out.Match = out.Expected != "" && out.Observed == out.Expected
	}
	return out, nil
}

func firstLine(s string) string {
	for i, c := range s {
		if c == '\n' || c == '\r' {
			s = s[:i]
			break
		}
	}
	if len(s) > 64 {
		s = s[:64]
	}
	return s
}

// Instances lists the egress component instances (for the picker).
func (s *Service) Instances(ctx context.Context) ([]*domain.ComponentInstance, error) {
	list, err := s.comps.Instances(ctx, KindEgress)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(list, func(ci *domain.ComponentInstance) bool { return ci == nil }), nil
}

// envNetwork is the network instance an environment's deployments use: the
// binding of a running one, else the agent's network, else the first.
func (s *Service) envNetwork(ctx context.Context, envID string, nets []string) string {
	list, err := s.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, States: []domain.DeploymentState{domain.DeployActive}}, store.Page{Limit: 1})
	if err == nil && len(list.Items) > 0 {
		if id := deploy.ReadSnapshot(list.Items[0]).Bindings[deploy.KindNetwork]; slices.Contains(nets, id) {
			return id
		}
	}
	for _, id := range nets {
		if deploy.OnAgent(id) {
			return id
		}
	}
	return nets[0]
}
