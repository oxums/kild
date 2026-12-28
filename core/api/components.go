package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/agent"
	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/plugins/source/github"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// ---- component.Store over core/store ----

// ComponentStore adapts the system database to component.Store, so instance
// records live with everything else.
//
// Secrets at rest: the values at the component's x-secret pointers
// (Record.SecretPaths, from the host) are sealed with the instance data key,
// bound to "component:<id>:<pointer>"; the rest of the config stays readable
// JSON. Reading opens every sealed value, so the host holds plaintext in
// memory only. Pointers already sealed in the stored row stay sealed even when
// the host does not know the schema yet.
type ComponentStore struct{ St store.Store }

func componentAD(id string) string { return "component:" + id + ":" }

func (c ComponentStore) ListInstances(ctx context.Context) ([]component.Record, error) {
	list, err := c.St.ListComponentInstances(ctx, "")
	if err != nil {
		return nil, err
	}
	out := make([]component.Record, len(list))
	for i, ci := range list {
		cfg, err := secrets.OpenJSON(ctx, c.St.Sealer(), c.St, componentAD(ci.ID), ci.Config)
		if err != nil {
			// Keep it sealed: the component fails visibly and a later save keeps the values sealed.
			slog.Error("component secrets cannot be decrypted", "instance", ci.ID, "err", err)
			cfg = ci.Config
		}
		out[i] = component.Record{ID: ci.ID, Component: ci.Component, Name: ci.Name, Config: cfg,
			ConfigVersion: uint32(ci.ConfigVersion), Enabled: ci.Enabled, CreatedAt: ci.CreatedAt, UpdatedAt: ci.UpdatedAt}
	}
	return out, nil
}

func (c ComponentStore) PutInstance(ctx context.Context, r component.Record) error {
	ci, err := c.St.GetComponentInstance(ctx, r.ID)
	if errors.Is(err, store.ErrNotFound) {
		ci = nil // the store returns a zero row with ErrNotFound
	} else if err != nil {
		return err
	}
	paths := r.SecretPaths
	if ci != nil {
		paths = append(slices.Clone(paths), secrets.SealedPointers(ci.Config)...)
	}
	cfg, _, err := secrets.SealJSON(ctx, c.St.Sealer(), c.St, secrets.Instance, componentAD(r.ID), r.Config, paths)
	if err != nil {
		return fmt.Errorf("seal component secrets: %w", err)
	}
	if ci == nil {
		kind, _, _ := strings.Cut(r.Component, "/")
		return c.St.CreateComponentInstance(ctx, &domain.ComponentInstance{ID: r.ID, Kind: kind, Component: r.Component,
			Name: r.Name, Config: cfg, ConfigVersion: int(r.ConfigVersion), Enabled: r.Enabled})
	}
	ci.Name, ci.Config, ci.ConfigVersion, ci.Enabled = r.Name, cfg, int(r.ConfigVersion), r.Enabled
	return c.St.UpdateComponentInstance(ctx, ci)
}

// SealPlaintextSecrets seals component secrets stored in plaintext (written
// before encryption at rest existed), in one transaction. paths returns a
// component's secret pointers (the host's Describe); components it cannot
// describe are skipped until the next start. Idempotent.
func (c ComponentStore) SealPlaintextSecrets(ctx context.Context, paths func(ctx context.Context, component string) ([]string, error)) (int, error) {
	list, err := c.St.ListComponentInstances(ctx, "")
	if err != nil {
		return 0, err
	}
	byComp := map[string][]string{}
	for _, ci := range list { // describe outside the transaction: it may start a probe
		if _, done := byComp[ci.Component]; done || len(ci.Config) == 0 {
			continue
		}
		p, err := paths(ctx, ci.Component)
		if err != nil {
			slog.Warn("cannot describe component; its plaintext secrets stay until the next start", "component", ci.Component, "err", err)
		}
		byComp[ci.Component] = p
	}
	n := 0
	err = c.St.Tx(ctx, func(tx store.Tx) error {
		list, err := tx.ListComponentInstances(ctx, "")
		if err != nil {
			return err
		}
		for _, ci := range list {
			cfg, k, err := secrets.SealJSON(ctx, c.St.Sealer(), tx, secrets.Instance, componentAD(ci.ID), ci.Config, byComp[ci.Component])
			if err != nil {
				return fmt.Errorf("seal secrets of %s: %w", ci.ID, err)
			}
			if k == 0 {
				continue
			}
			ci.Config = cfg
			if err := tx.UpdateComponentInstance(ctx, ci); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// Replace turns every stored instance of the removed component from into
// one of to (same kind), its config rewritten by migrate, in one transaction,
// before the host loads them. Ids, names, secrets (sealed to the instance id
// and pointer, which stay) and everything pointing at the instances are kept.
// Idempotent: it returns how many it turned.
func (c ComponentStore) Replace(ctx context.Context, from, to string, migrate func(json.RawMessage) (json.RawMessage, error)) (int, error) {
	n := 0
	err := c.St.Tx(ctx, func(tx store.Tx) error {
		kind, _, _ := strings.Cut(from, "/")
		list, err := tx.ListComponentInstances(ctx, kind)
		if err != nil {
			return err
		}
		for _, ci := range list {
			if ci.Component != from {
				continue
			}
			cfg, err := migrate(ci.Config)
			if err != nil {
				return fmt.Errorf("instance %s (%s): %w", ci.ID, ci.Name, err)
			}
			ci.Component, ci.Config = to, cfg
			if err := tx.UpdateComponentInstance(ctx, ci); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// DeleteInstance deletes the record; for a model provider (ai/*) also
// everyone's own key for it (D110), in the same transaction.
func (c ComponentStore) DeleteInstance(ctx context.Context, id string) error {
	err := c.St.Tx(ctx, func(tx store.Tx) error {
		ci, err := tx.GetComponentInstance(ctx, id)
		if err != nil {
			return err
		}
		if ci.Kind == "ai" {
			if _, err := ai.DeleteInstanceKeys(ctx, tx, id); err != nil {
				return fmt.Errorf("delete people's own keys for %s: %w", ci.Name, err)
			}
			if err := ai.DeleteBudget(ctx, tx, id); err != nil {
				return fmt.Errorf("delete the spend limit and prices of %s: %w", ci.Name, err)
			}
		}
		return tx.DeleteComponentInstance(ctx, id)
	})
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

// ---- views ----

type ComponentTransition struct {
	From    component.State `json:"from"`
	To      component.State `json:"to"`
	At      time.Time       `json:"at"`
	Message string          `json:"message,omitempty"`
}

// ComponentView is a component instance as the dashboard shows it.
type ComponentView struct {
	ID           string               `json:"id"`
	Kind         string               `json:"kind"`
	Component    string               `json:"component"`
	Version      string               `json:"version,omitempty"`
	Name         string               `json:"name"`
	Icon         domain.Icon          `json:"icon,omitzero" doc:"Its own icon; absent: the catalog's (the component's) icon."`
	IsDefault    bool                 `json:"isDefault"`
	Mode         component.Mode       `json:"mode"`
	State        component.State      `json:"state"`
	StateMessage string               `json:"stateMessage,omitempty"`
	LastError    string               `json:"lastError,omitempty"`
	Healthy      bool                 `json:"healthy"`
	Enabled      bool                 `json:"enabled"`
	Restarts     int                  `json:"restarts"`
	Since        time.Time            `json:"since"`
	NextRetryAt  *time.Time           `json:"nextRetryAt,omitempty"`
	Contracts    []component.Contract `json:"contracts,omitempty"`
	Config       json.RawMessage      `json:"config"`
	SecretsSet   []string             `json:"secretsSet,omitempty"`
	ConfigSchema json.RawMessage      `json:"configSchema"`
	UpdatedAt    time.Time            `json:"updatedAt"`
	Agent        bool                 `json:"agent,omitempty" doc:"Run by the kild agent (root) on this host, id agent:<name>. Its lifecycle follows the agent (systemctl restart kild-agent); configure goes through the agent."`
	Node         string               `json:"node,omitempty" doc:"The node it runs on, id agent@<node>:<name>; empty: the server's own machine."`
	NodeName     string               `json:"nodeName,omitempty"`
	Stale        bool                 `json:"stale,omitempty" doc:"Its node did not answer in time, so this is its last known state."`
	Warning      string               `json:"warning,omitempty" doc:"Only in the answer to making it the default: what that means for what runs now."`
	ConfigNote   string               `json:"configNote,omitempty" doc:"Set when the config can't be changed here: why, and how to change it."`
	Fix          string               `json:"fix,omitempty" doc:"Set when this instance can't work where it runs: why, and the steps that fix it."`
	// Requirements is filled by GET /v1/components/{id} only (D114).
	Requirements *require.RequirementReport `json:"requirements,omitempty" doc:"The programs its component needs on the host it runs on, checked there, with the install commands. GET /v1/components/{id} only."`

	// Support tier and origin (D99).
	Tier    component.Tier        `json:"tier,omitempty" doc:"Published support tier: official, verified, community or experimental."`
	Package *component.PackageRef `json:"package,omitempty" doc:"The drop-in package it runs from."`
	// Sandbox is set for a component in WebAssembly (D367).
	Sandbox *component.WasmSandbox `json:"sandbox,omitempty" doc:"Mode wasm: what holds it."`
}

var setCompHistory = config.NewInt("api.components.history", 50,
	config.Desc("Component transitions kept", "Recent lifecycle transitions shown per component instance."),
	config.Range(1, 10_000), config.IsAdvanced())

type componentHistory struct {
	cfg *config.Resolver
	mu  sync.Mutex
	by  map[string][]ComponentTransition // newest first
}

func newComponentHistory(cfg *config.Resolver) *componentHistory {
	return &componentHistory{cfg: cfg, by: map[string][]ComponentTransition{}}
}

func (h *componentHistory) add(id string, t ComponentTransition) {
	h.mu.Lock()
	defer h.mu.Unlock()
	list := append([]ComponentTransition{t}, h.by[id]...)
	if max := setCompHistory.Get(h.cfg, config.Instance); len(list) > max {
		list = list[:max]
	}
	h.by[id] = list
}

func (h *componentHistory) list(id string) []ComponentTransition {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]ComponentTransition{}, h.by[id]...)
}

func (s *Server) componentView(ctx context.Context, snap component.Snapshot, rec *domain.ComponentInstance) ComponentView {
	v := ComponentView{ID: snap.ID, Kind: snap.Kind, Component: snap.Component, Version: snap.Version, Name: snap.Name,
		Mode: snap.Mode, State: snap.State, StateMessage: snap.Reason, LastError: snap.LastError, Healthy: snap.Healthy,
		Enabled: snap.Enabled, Restarts: snap.Restarts, Since: snap.Since, NextRetryAt: snap.NextRetryAt, Contracts: snap.Contracts,
		Config: json.RawMessage("{}"), ConfigSchema: json.RawMessage(`{"type":"object"}`), UpdatedAt: snap.Since}
	if v.Kind == "" {
		v.Kind, _, _ = strings.Cut(snap.Component, "/")
	}
	if rec != nil {
		v.IsDefault, v.Icon, v.UpdatedAt = rec.IsDefault, rec.Icon, rec.UpdatedAt
	}
	if c, err := s.host.Config(ctx, snap.ID); err == nil {
		v.Config, v.SecretsSet = c.Config, c.SecretsSet
	}
	if info, err := s.host.Describe(ctx, snap.Component); err == nil && len(info.InstanceSchema) > 0 {
		v.ConfigSchema = info.InstanceSchema
	}
	if info, err := s.host.Describe(ctx, snap.Component); err == nil { // cached after the first call
		v.Tier, v.Package, v.Sandbox = info.Tier, info.Package, info.Sandbox
	}
	if _, ok := s.agent.(agentComponents); ok && slices.Contains(agent.HostSide, snap.Component) {
		v.Fix = fmt.Sprintf("%s needs root (containerd's socket, mounts, namespaces), but this instance runs inside the unprivileged Kild server. "+
			"Delete it and add %s again in Settings → Components: with the kild agent running, Kild now creates it under the agent (as agent:%s).", snap.Component, snap.Component, agentName(snap.Component, nil))
	}
	return v
}

// agentName is a free name on the agent for a new instance of component: its short id ("gvisor"), then "gvisor-2"…
// Sandboxes find the agent's gVisor as agent:gvisor without setting sandbox.backend.
func agentName(componentID string, taken []*agentv1.ComponentInstance) string {
	_, base, _ := strings.Cut(componentID, "/")
	name := base
	for n := 2; slices.ContainsFunc(taken, func(ci *agentv1.ComponentInstance) bool { return ci.Name == name }); n++ {
		name = fmt.Sprintf("%s-%d", base, n)
	}
	return name
}

// ---- components the kild agent runs ----

// agentComponents is the agent connection's component listing (*agent.Client).
type agentComponents interface {
	Components(ctx context.Context) ([]*agentv1.ComponentInstance, error)
	PutComponent(ctx context.Context, name, component string, cfg []byte) (*agentv1.ComponentInstance, error)
	DeleteComponent(ctx context.Context, name string) error
}

var setAgentTimeout = config.NewDuration("api.components.agent_timeout", 3*time.Second,
	config.Desc("Agent answer timeout", "How long the components list waits for the kild agent before showing its components as unreachable."),
	config.UnitOf("ms"), config.Range(100, 120_000), config.IsAdvanced())

// agentSilent starts the reason of the stand-ins agentViews lists while the agent does not answer: only its defaults, whatever it has.
const agentSilent = "The kild agent isn't answering: "

// agentViews are the components the kild agent runs (container backend, network, volumes), listed with the server's own
// (D76). Unreachable, the agent's default instances are listed degraded, saying why and how to fix it. nil: no agent.
func (s *Server) agentViews(ctx context.Context, recs []*domain.ComponentInstance) []ComponentView {
	if s.agent == nil {
		return nil
	}
	var list []*agentv1.ComponentInstance
	err := errors.New("this server's agent connection can't list components; restart kild so it reconnects (sudo systemctl restart kild)")
	if ac, ok := s.agent.(agentComponents); ok {
		cctx, cancel := context.WithTimeout(ctx, setAgentTimeout.Get(s.cfg, config.Instance))
		list, err = ac.Components(cctx)
		cancel()
	}
	reachable := err == nil
	if !reachable {
		list = nil
		for _, k := range deploy.AgentKinds {
			id, _ := deploy.AgentInstance(k)
			_, name, _ := deploy.ParseAgentID(id)
			list = append(list, &agentv1.ComponentInstance{Name: name, Component: deploy.AgentComponent(k), State: string(component.StateDegraded),
				Reason: agentSilent + err.Error() + ". Check it: sudo systemctl status kild-agent; start it: sudo systemctl start kild-agent"})
		}
	}
	storeDefault := map[string]bool{}
	for _, r := range recs {
		if r.IsDefault {
			storeDefault[r.Kind] = true
		}
	}
	out := make([]ComponentView, 0, len(list))
	for _, ci := range list {
		v := s.agentInstanceView(ctx, "", ci)
		def, _ := deploy.AgentInstance(v.Kind)
		v.IsDefault = v.ID == def && !storeDefault[v.Kind]
		switch {
		case len(ci.Config) > 0:
			v.Config, v.SecretsSet = ci.Config, ci.SecretsSet
		case !reachable:
			v.ConfigNote = "The agent isn't answering, so its configuration can't be read. Start it: sudo systemctl start kild-agent"
		default:
			v.ConfigNote = "This kild agent is older than the server and doesn't report its configuration. Restart it so it runs the server's version: sudo systemctl restart kild-agent"
		}
		out = append(out, v)
	}
	return out
}

// agentInstanceView is an instance an agent runs, on the server's own machine ("") or on a node.
func (s *Server) agentInstanceView(ctx context.Context, node string, ci *agentv1.ComponentInstance) ComponentView {
	kind, _, _ := strings.Cut(ci.Component, "/")
	v := ComponentView{ID: deploy.AgentID(node, ci.Name), Kind: kind, Component: ci.Component, Name: ci.Name, Mode: component.ModeProcess, State: component.State(ci.State),
		StateMessage: ci.Reason, Healthy: ci.Healthy, Enabled: true, Agent: true, Node: node, Config: json.RawMessage("{}"), ConfigSchema: json.RawMessage(`{"type":"object"}`)}
	if info, err := s.host.Describe(ctx, ci.Component); err == nil && len(info.InstanceSchema) > 0 {
		v.ConfigSchema, v.Version = info.InstanceSchema, info.Version
	}
	return v
}

// agentView is the agent's instance id ("agent:container"), or a 404 that says what the agent runs.
func (s *Server) agentView(ctx context.Context, id string) (ComponentView, error) {
	if node, _, _ := deploy.ParseAgentID(id); node != "" {
		return s.nodeView(ctx, node, id)
	}
	recs, err := s.st.ListComponentInstances(ctx, "")
	if err != nil {
		return ComponentView{}, err
	}
	for _, v := range s.agentViews(ctx, recs) {
		if v.ID == id {
			return v, nil
		}
	}
	if s.agent == nil {
		return ComponentView{}, problem(http.StatusNotFound, "not_found", "No kild agent", id+" is a component the kild agent runs, but this server has no agent connection (deploy.agent is off, or this isn't Linux).")
	}
	return ComponentView{}, problem(http.StatusNotFound, "not_found", "Not a component the agent runs", id+" isn't among the kild agent's components. kild agent status lists them.")
}

// agentManaged refuses lifecycle actions on the agent's components: they follow the agent.
func (s *Server) agentManaged(id, action string) error {
	node, _, ok := deploy.ParseAgentID(id)
	if !ok {
		return nil
	}
	if node != "" {
		return problem(http.StatusConflict, "agent_managed", "Run by a node's agent",
			fmt.Sprintf("%s runs under the kild agent of node %s, so Kild can't %s it from here. On that machine: sudo systemctl restart kild-agent; its logs: journalctl -u kild-agent.", id, s.nodes.Name(node), action))
	}
	return problem(http.StatusConflict, "agent_managed", "Run by the kild agent",
		fmt.Sprintf("%s runs under the kild agent (root), so Kild can't %s it from here. Restart the agent instead: sudo systemctl restart kild-agent; its logs: journalctl -u kild-agent. "+
			"To use another component of this kind, bind it in a project's settings (deploy.instance.<kind>).", id, action))
}

// configureAgent reconfigures one of the agent's instances through the agent (PutComponent merges cfg over the schema
// defaults; secrets left out keep their value, as for the server's own instances).
func (s *Server) configureAgent(ctx context.Context, id string, cfg json.RawMessage) (ComponentView, error) {
	v, err := s.agentView(ctx, id)
	if err != nil {
		return v, err
	}
	if v.ConfigNote != "" {
		return v, problem(http.StatusConflict, "agent_config_unavailable", "Can't configure it from here", v.ConfigNote)
	}
	ac, _ := s.agentOf(v.Node).(agentComponents)
	if _, err := ac.PutComponent(ctx, v.Name, v.Component, cfg); err != nil {
		return v, problem(http.StatusUnprocessableEntity, "invalid_config", "The agent refused this configuration",
			err.Error()+". Nothing changed; fix the field it names and save again.")
	}
	if v.Kind == deploy.KindNetwork {
		s.deploy.EgressChanged() // the other machines follow (nodeRules)
	}
	return s.agentView(ctx, id)
}

// refusedHere refuses a component this server's processor has no build of
// (D378), before anything is stored: it would only fail when it starts.
func refusedHere(id string, cfg json.RawMessage) error {
	var settings map[string]any
	_ = json.Unmarshal(cfg, &settings) // invalid settings are for the component's own check to refuse
	why := doctorProbe().Host("").Refuse(id, settings)
	if why == "" {
		return nil
	}
	return problem(http.StatusUnprocessableEntity, "not_on_this_machine", id+" does not work on this server", why)
}

// createOnAgent creates a host-side component (c/gvisor, v/nfs…) under the root agent: in the unprivileged server it
// couldn't reach containerd or mount anything.
func (s *Server) createOnAgent(ctx context.Context, ac agentComponents, componentID string, cfg json.RawMessage) (ComponentView, error) {
	cctx, cancel := context.WithTimeout(ctx, setAgentTimeout.Get(s.cfg, config.Instance))
	list, err := ac.Components(cctx)
	cancel()
	if err != nil {
		return ComponentView{}, problem(http.StatusServiceUnavailable, "agent_unreachable", "The kild agent isn't answering",
			componentID+" needs root, so it runs under the kild agent, which didn't answer ("+err.Error()+"). Check it: sudo systemctl status kild-agent; start it: sudo systemctl start kild-agent")
	}
	if componentID == deploy.ComponentVM && slices.ContainsFunc(list, func(ci *agentv1.ComponentInstance) bool { return ci.Component == componentID }) {
		return ComponentView{}, problem(http.StatusConflict, "already_added", "Virtual machines are set up already",
			"This server has one Incus, and c/kvm already uses it. Change its settings in Settings → Components instead of adding it again.")
	}
	name := agentName(componentID, list)
	if _, err := ac.PutComponent(ctx, name, componentID, cfg); err != nil {
		return ComponentView{}, problem(http.StatusUnprocessableEntity, "invalid_config", "The agent refused this component",
			err.Error()+". Nothing was created; fix the field it names and try again.")
	}
	if with := companions[componentID]; with != "" && !slices.ContainsFunc(list, func(ci *agentv1.ComponentInstance) bool { return ci.Component == with }) {
		if _, err := ac.PutComponent(ctx, agentName(with, list), with, nil); err != nil {
			s.log.Warn("a component was added without the one that goes with it: add it in Settings, Components", "component", componentID, "missing", with, "error", err)
		}
	}
	return s.agentView(ctx, deploy.AgentID("", name))
}

// companions are added on the agent with a component that is half useful without them.
var companions = map[string]string{"c/microvm": "v/image"} // a microVM's volumes are disk images (D357)

// bridgeComponents turns host events into live events: state changes are
// logged on component.<id> (and echoed ephemerally on instance for lists),
// log lines are ephemeral.
func (s *Server) bridgeComponents(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-s.compEvs:
			s.publishComponentEvent(ctx, e)
		}
	}
}

func (s *Server) publishComponentEvent(ctx context.Context, e component.Event) {
	topic := domain.TopicComponent(e.InstanceID)
	switch e.Kind {
	case component.EventLog:
		s.bus.PublishEphemeral(domain.Event{Topic: topic, Kind: string(e.Kind), SubjectID: e.InstanceID, Time: e.Time, Payload: e.Payload()})
	case component.EventState, component.EventCreated, component.EventUpdated, component.EventDeleted:
		var body any = map[string]string{"id": e.InstanceID}
		if e.Snapshot != nil {
			rec, _ := s.st.GetComponentInstance(ctx, e.InstanceID)
			t := ComponentTransition{From: e.From, To: e.Snapshot.State, At: e.Time, Message: e.Snapshot.Reason}
			if e.Kind == component.EventState {
				s.comps.add(e.InstanceID, t)
			}
			body = map[string]any{"instance": s.componentView(ctx, *e.Snapshot, rec), "transition": t}
		}
		kind := string(e.Kind)
		ev := store.NewEvent(ctx, topic, kind, e.InstanceID, body)
		ev.Time = e.Time
		if err := s.bus.Publish(ctx, ev); err != nil && ctx.Err() == nil {
			s.log.Warn("publish component event", "err", err)
		}
		echo := ev
		echo.Topic = domain.TopicInstance
		s.bus.PublishEphemeral(echo)
	}
}

// ---- operations ----

func (s *Server) admin(ctx context.Context) error {
	p, err := me(ctx)
	if err != nil {
		return err
	}
	if s.host == nil {
		return problem(http.StatusServiceUnavailable, "unavailable", "Components not running", "This server runs without a component host.")
	}
	return s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindComponent})
}

// ComponentUsage lists the resources that use a component instance.
type ComponentUsage struct {
	Count     int             `json:"count"`
	Resources []ComponentUser `json:"resources" doc:"The first api.components.usage_list of them."`
}

type ComponentUser struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	EnvironmentID string `json:"environmentId"`
	Inherited     bool   `json:"inherited" doc:"Uses it as the default of its kind (no binding of its own)."`
}

var setUsageList = config.NewInt("api.components.usage_list", 20,
	config.Desc("Component users listed", "How many resources the component usage answer names (the count is always complete)."),
	config.Range(1, 10_000), config.IsAdvanced())

// componentAspect is the binding aspect a component kind serves; "" for kinds
// every deployed resource relies on without a binding (network, telemetry).
//
// shortcut: fixed table until component kinds declare their aspect in Describe (P1).
var componentAspect = map[string]string{"c": "backend", "b": "builder", "bc": "buildCache", "i": "ingress", "e": "egress", "s": "source", "v": "volumeDriver", "st": "storage"}

// everyHead lists the environments under ref with their head documents (three queries, whatever their number).
func (s *Server) everyHead(ctx context.Context, ref config.Ref) ([]*domain.Environment, map[string]*domain.Revision, error) {
	var projectIDs []string
	for after := ""; ; {
		page, err := s.st.ListProjects(ctx, store.ProjectFilter{}, store.Page{After: after, Limit: 500})
		if err != nil {
			return nil, nil, err
		}
		for _, p := range page.Items {
			if ref.Scope == config.ScopeWorkspace && p.WorkspaceID != ref.ID || ref.Scope == config.ScopeProject && p.ID != ref.ID {
				continue
			}
			projectIDs = append(projectIDs, p.ID)
		}
		if after = page.Next; after == "" {
			break
		}
	}
	if len(projectIDs) == 0 {
		return nil, nil, nil
	}
	envs, err := s.st.ListEnvironments(ctx, projectIDs...)
	if err != nil {
		return nil, nil, err
	}
	if ref.Scope == config.ScopeEnvironment {
		envs = slices.DeleteFunc(envs, func(e *domain.Environment) bool { return e.ID != ref.ID })
	}
	ids := make([]string, len(envs))
	for i, e := range envs {
		ids[i] = e.ID
	}
	heads, err := s.st.HeadDocuments(ctx, ids)
	return envs, heads, err
}

// componentUsage scans every environment's head (three queries) for resources
// that bind ci, or inherit it when it is the default of its kind.
func (s *Server) componentUsage(ctx context.Context, ci *domain.ComponentInstance) (ComponentUsage, error) {
	out := ComponentUsage{Resources: []ComponentUser{}}
	envs, heads, err := s.everyHead(ctx, config.Instance[0])
	if err != nil {
		return out, err
	}
	aspect := componentAspect[ci.Kind]
	max := setUsageList.Get(s.cfg, config.Instance)
	for _, e := range envs {
		envID := e.ID
		rev := heads[envID]
		if rev == nil || rev.Document == nil {
			continue
		}
		doc := rev.Document
		rids := make([]string, 0, len(doc.Resources))
		for id := range doc.Resources {
			rids = append(rids, id)
		}
		sort.Strings(rids)
		for _, id := range rids {
			r := doc.Resources[id]
			if r == nil {
				continue
			}
			bound := ""
			if aspect != "" {
				bound = or(r.Bindings[aspect], doc.Bindings[aspect])
			}
			inherited := bound == "" && ci.IsDefault && deployable(r.Kind)
			if r.Kind == domain.KindVM && ci.Kind == deploy.KindContainer { // on c/kvm and nothing else (D368)
				inherited = ci.Component == deploy.ComponentVM
			}
			if bound != ci.ID && !inherited {
				continue
			}
			out.Count++
			if len(out.Resources) < max {
				out.Resources = append(out.Resources, ComponentUser{ID: id, Name: r.Name, EnvironmentID: envID, Inherited: inherited})
			}
		}
	}
	return out, nil
}

// handOverDefault runs before stopping or disabling an instance: when it is
// the default of its kind, newDefault (another instance of the kind) takes
// over and is started. Without one: refused if the kind has other instances
// (the caller must pick), or if it is the only one and resources use it.
func (s *Server) handOverDefault(ctx context.Context, id, newDefault string) error {
	ci, err := s.st.GetComponentInstance(ctx, id)
	if err != nil || !ci.IsDefault {
		return err
	}
	all, err := s.st.ListComponentInstances(ctx, ci.Kind)
	if err != nil {
		return err
	}
	var others []string
	for _, o := range all {
		if o.ID == id {
			continue
		}
		others = append(others, "“"+o.Name+"” ("+o.ID+")")
		if o.ID == newDefault {
			if err := s.st.SetDefaultComponentInstance(ctx, ci.Kind, o.ID); err != nil {
				return err
			}
			if !o.Enabled {
				return s.host.StartInstance(ctx, o.ID)
			}
			return nil
		}
	}
	if newDefault != "" {
		return problem(http.StatusUnprocessableEntity, "bad_new_default", "Not an instance of this kind",
			fmt.Sprintf("%s is not another %s instance.", newDefault, ci.Kind))
	}
	if len(others) > 0 {
		return problem(http.StatusConflict, "default_needs_replacement", "Pick a new default first",
			fmt.Sprintf("“%s” is the default for its kind. Pass ?newDefault= one of %s.", ci.Name, strings.Join(others, ", ")))
	}
	u, err := s.componentUsage(ctx, ci)
	if err != nil {
		return err
	}
	if u.Count > 0 {
		names := make([]string, 0, 3)
		for _, r := range u.Resources[:min(3, len(u.Resources))] {
			names = append(names, "“"+r.Name+"”")
		}
		more := ""
		if u.Count > len(names) {
			more = fmt.Sprintf(" and %d more", u.Count-len(names))
		}
		return problem(http.StatusConflict, "component_in_use", "In use",
			fmt.Sprintf("“%s” is the only %s instance and %s%s use it. Add another instance of this kind first.", ci.Name, ci.Kind, strings.Join(names, ", "), more))
	}
	return nil
}

// checkComponentIcon is checkGroup's icon rule, said for a component.
func checkComponentIcon(i domain.Icon) error {
	if !i.Valid() {
		return fmt.Errorf("%w: component icon %+v needs a kind (emoji, lucide, svgl or upload) and a value, or neither to show the component's own icon; pick one in the icon picker", store.ErrInvalid, i)
	}
	return nil
}

func (s *Server) registerComponents() {
	tags := []string{"Components"}
	s.registerRequirements()
	huma.Register(s.api, huma.Operation{OperationID: "list-components", Method: http.MethodGet, Path: "/v1/components", Tags: tags,
		Summary: "Component instances (admins)", Description: "The server's instances, then (with an agent) the ones the kild agent runs as root: agent:container, agent:bridge, agent:dir (`agent` set)."},
		func(ctx context.Context, _ *empty) (*struct{ Body []ComponentView }, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			recs, err := s.st.ListComponentInstances(ctx, "")
			if err != nil {
				return nil, s.fail(err)
			}
			byID := map[string]*domain.ComponentInstance{}
			for _, r := range recs {
				byID[r.ID] = r
			}
			snaps := s.host.List()
			out := make([]ComponentView, len(snaps))
			for i, sn := range snaps {
				out[i] = s.componentView(ctx, sn, byID[sn.ID])
			}
			return &struct{ Body []ComponentView }{append(append(out, s.agentViews(ctx, recs)...), s.nodeViews(ctx)...)}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "list-component-catalog", Method: http.MethodGet, Path: "/v1/components/catalog", Tags: tags,
		Summary: "Components that can be instantiated", Description: "Each with its config schema and defaults for the create form, and what it needs from the host it would run on (requirements, D114): " +
			"each program met or missing with the complete install command for that host. GET /v1/components/catalog/requirements checks one again."},
		func(ctx context.Context, _ *empty) (*struct{ Body []component.CatalogEntry }, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body []component.CatalogEntry }{s.withRequirements(ctx, s.host.Catalog(ctx))}, nil
		})

	type createIn struct {
		Body struct {
			Component string          `json:"component" doc:"Component id, e.g. c/fake."`
			Name      string          `json:"name,omitempty"`
			Config    json.RawMessage `json:"config,omitempty" doc:"Validated against the component's schema. Default: its defaults."`
			IsDefault bool            `json:"isDefault,omitempty" doc:"Make it the default instance of its kind."`
			Icon      domain.Icon     `json:"icon,omitzero" doc:"Its own icon. Default: the catalog's."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-component", Method: http.MethodPost, Path: "/v1/components", Tags: tags,
		Summary: "Create a component instance", Description: "Validates the config, stores the instance and starts it. Invalid config answers 422 with each field error. " +
			"Components that need root (c/gvisor, v/nfs and the rest the agent runs) are created under the kild agent when one runs, as agent:<short id> (agent:gvisor, then agent:gvisor-2…).", DefaultStatus: http.StatusCreated},
		func(ctx context.Context, in *createIn) (*struct{ Body ComponentView }, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if err := checkComponentIcon(in.Body.Icon); err != nil {
				return nil, s.fail(err)
			}
			if why := refusedHere(in.Body.Component, in.Body.Config); why != nil {
				return nil, why
			}
			if ac, ok := s.agent.(agentComponents); ok && slices.Contains(agent.HostSide, in.Body.Component) {
				v, err := s.createOnAgent(ctx, ac, in.Body.Component, in.Body.Config)
				if err != nil {
					return nil, s.fail(err)
				}
				return &struct{ Body ComponentView }{v}, nil
			}
			snap, err := s.host.Create(ctx, component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: in.Body.Component, Name: in.Body.Name, Config: in.Body.Config})
			if err != nil {
				return nil, s.fail(err)
			}
			if snap.Component == github.ID { // an App adopted by hand: account linking works at once (ops_sources.go)
				s.ensureGitHubLink(ctx, principalFrom(ctx), snap.ID)
			}
			if in.Body.IsDefault {
				kind, _, _ := strings.Cut(snap.Component, "/")
				if err := s.st.SetDefaultComponentInstance(ctx, kind, snap.ID); err != nil {
					return nil, s.fail(err)
				}
			}
			if in.Body.Icon.Kind != "" {
				if err := s.st.SetComponentInstanceIcon(ctx, snap.ID, in.Body.Icon); err != nil {
					return nil, s.fail(err)
				}
			}
			rec, _ := s.st.GetComponentInstance(ctx, snap.ID)
			v := s.componentView(ctx, snap, rec)
			if in.Body.IsDefault {
				v.Warning = s.movesNext(ctx, v.Kind, config.Instance[0])
			}
			return &struct{ Body ComponentView }{v}, nil
		})

	type detail struct {
		Body struct {
			Instance    ComponentView         `json:"instance"`
			Transitions []ComponentTransition `json:"transitions" doc:"Newest first."`
		}
	}
	get := func(ctx context.Context, id string) (*detail, error) {
		if deploy.OnAgent(id) {
			v, err := s.agentView(ctx, id)
			if err != nil {
				return nil, s.fail(err)
			}
			v.Requirements, _ = s.componentRequirements(ctx, v.Component, false)
			out := &detail{}
			out.Body.Instance, out.Body.Transitions = v, []ComponentTransition{}
			return out, nil
		}
		snap, err := s.host.Get(id)
		if err != nil {
			return nil, s.fail(err)
		}
		rec, _ := s.st.GetComponentInstance(ctx, id)
		out := &detail{}
		out.Body.Instance, out.Body.Transitions = s.componentView(ctx, snap, rec), s.comps.list(id)
		out.Body.Instance.Requirements, _ = s.componentRequirements(ctx, snap.Component, false)
		return out, nil
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-component", Method: http.MethodGet, Path: "/v1/components/{id}", Tags: tags,
		Summary: "One component instance with its recent transitions"},
		func(ctx context.Context, in *idPath) (*detail, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			return get(ctx, in.ID)
		})

	type renameIn struct {
		ID   string `path:"id"`
		Body struct {
			Name *string      `json:"name,omitempty" minLength:"1" maxLength:"100"`
			Icon *domain.Icon `json:"icon,omitempty" doc:"Its own icon; {} goes back to the catalog's."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "rename-component", Method: http.MethodPatch, Path: "/v1/components/{id}", Tags: tags,
		Summary: "Rename a component instance or change its icon", Description: "Send name, icon or both. The icon shows in Settings › AI and on the component page; {} resets it to the component's own."},
		func(ctx context.Context, in *renameIn) (*detail, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if in.Body.Name == nil && in.Body.Icon == nil {
				return nil, s.fail(fmt.Errorf("%w: nothing to change: send name, icon or both", store.ErrInvalid))
			}
			action := "rename"
			if in.Body.Name == nil {
				action = "change the icon of"
			}
			if err := s.agentManaged(in.ID, action); err != nil {
				return nil, s.fail(err)
			}
			if in.Body.Icon != nil {
				if err := checkComponentIcon(*in.Body.Icon); err != nil {
					return nil, s.fail(err)
				}
			}
			if in.Body.Name != nil {
				if _, err := s.host.Update(ctx, in.ID, component.UpdateRequest{Name: in.Body.Name}); err != nil {
					return nil, s.fail(err)
				}
			}
			if in.Body.Icon != nil {
				if err := s.st.SetComponentInstanceIcon(ctx, in.ID, *in.Body.Icon); err != nil {
					return nil, s.fail(err)
				}
			}
			return get(ctx, in.ID)
		})

	type configIn struct {
		ID   string `path:"id"`
		Body struct {
			Config json.RawMessage `json:"config" doc:"The new config. Secrets left out keep their stored value; null clears one."`
		}
	}
	type configureIn struct {
		ID   string `path:"id"`
		Body struct {
			Config json.RawMessage `json:"config" doc:"The new config. Secrets left out keep their stored value; null clears one."`
		}
		Confirm bool `query:"confirm" doc:"Required to turn dnsFree on for an n/cf that publishes names outside its wildcard (they stop being published; the 428 lists them)."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "configure-component", Method: http.MethodPut, Path: "/v1/components/{id}/config", Tags: tags,
		Summary: "Configure a component instance", Description: "Validates, then reconfigures live or restarts, as the component supports. A rejected config keeps the old one. " +
			"An agent:<name> instance is reconfigured through the kild agent."},
		func(ctx context.Context, in *configureIn) (*struct{ Body ComponentView }, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			configured := audit.Entry{Action: "component.configured", TargetKind: "component", TargetID: in.ID, TargetName: in.ID} // not with what: it may be a secret
			if rec, err := s.st.GetComponentInstance(ctx, in.ID); err == nil {
				if err := s.dnsFreeConfirm(ctx, rec, in.Body.Config, in.Confirm, "?confirm=true"); err != nil { // D137
					return nil, err
				}
			}
			if deploy.OnAgent(in.ID) {
				v, err := s.configureAgent(ctx, in.ID, in.Body.Config)
				if err != nil {
					return nil, s.fail(err)
				}
				s.auditQuiet(ctx, configured)
				return &struct{ Body ComponentView }{v}, nil
			}
			snap, err := s.host.Update(ctx, in.ID, component.UpdateRequest{Config: in.Body.Config})
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditQuiet(ctx, configured)
			rec, _ := s.st.GetComponentInstance(ctx, in.ID)
			return &struct{ Body ComponentView }{s.componentView(ctx, snap, rec)}, nil
		})

	type testOut struct {
		Body struct {
			OK      bool           `json:"ok"`
			Message string         `json:"message"`
			Steps   []PublishCheck `json:"steps" doc:"Each check the component ran, with its fix when it failed (components that report steps)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "test-component", Method: http.MethodPost, Path: "/v1/components/{id}/test", Tags: tags,
		Summary: "Test connection with an unsaved config", Description: "Also for the components that the kild agent runs."},
		func(ctx context.Context, in *configIn) (*testOut, error) {
			err := s.admin(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			var res *componentv1.TestConfigResponse
			if node, name, ok := deploy.ParseAgentID(in.ID); ok {
				ac, ok := s.agentOf(node).(interface {
					TestComponent(ctx context.Context, name string, cfg []byte) (*componentv1.TestConfigResponse, error)
				})
				if !ok {
					_, err := s.agentView(ctx, in.ID) // says why there is none
					return nil, s.fail(cmp.Or(err, s.agentManaged(in.ID, "test")))
				}
				res, err = ac.TestComponent(ctx, name, in.Body.Config)
			} else {
				var snap component.Snapshot
				if snap, err = s.host.Get(in.ID); err != nil {
					return nil, s.fail(err)
				}
				res, err = s.host.TestConfig(ctx, snap.Component, in.ID, in.Body.Config)
			}
			out := &testOut{}
			out.Body.Steps = []PublishCheck{}
			if err != nil {
				out.Body.Message = err.Error()
				return out, nil
			}
			out.Body.OK, out.Body.Message = res.GetOk(), res.GetMessage()
			out.Body.Steps = []PublishCheck{}
			if len(res.GetSteps()) > 0 {
				out.Body.Steps = stepsToChecks(res)
			}
			return out, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "component-usage", Method: http.MethodGet, Path: "/v1/components/{id}/usage", Tags: tags,
		Summary:     "Which resources use a component instance (admins)",
		Description: "Resources that bind it, or inherit it as the default of its kind. Disabling the only instance of a kind is refused while this is not empty."},
		func(ctx context.Context, in *idPath) (*struct{ Body ComponentUsage }, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			var ci *domain.ComponentInstance
			var err error
			if deploy.OnAgent(in.ID) {
				v, err := s.agentView(ctx, in.ID)
				if err != nil {
					return nil, s.fail(err)
				}
				ci = &domain.ComponentInstance{ID: v.ID, Kind: v.Kind, Component: v.Component, IsDefault: v.IsDefault}
			} else if ci, err = s.st.GetComponentInstance(ctx, in.ID); err != nil {
				return nil, s.fail(err)
			}
			u, err := s.componentUsage(ctx, ci)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body ComponentUsage }{u}, nil
		})

	type actionIn struct {
		ID         string `path:"id"`
		Action     string `path:"action" enum:"start,stop,restart,enable,disable"`
		NewDefault string `query:"newDefault" doc:"Stop or disable the default instance of a kind: the instance that becomes the default instead (started if it is not running). Required when the kind has other instances."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "control-component", Method: http.MethodPost, Path: "/v1/components/{id}/{action}", Tags: tags,
		Summary: "Start, stop, restart, enable or disable a component instance", Description: "Restart resets its crash backoff. Disable stops the instance and keeps it stopped across server restarts (stop does the same); enable starts it and lets the supervisor keep it running."},
		func(ctx context.Context, in *actionIn) (*detail, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if err := s.agentManaged(in.ID, in.Action); err != nil {
				return nil, s.fail(err)
			}
			var err error
			switch in.Action {
			case "start", "enable":
				err = s.host.StartInstance(ctx, in.ID)
			case "stop", "disable":
				if err = s.handOverDefault(ctx, in.ID, in.NewDefault); err == nil {
					err = s.host.Stop(ctx, in.ID)
				}
			case "restart":
				err = s.host.Restart(ctx, in.ID)
			}
			if err != nil {
				return nil, s.fail(err)
			}
			return get(ctx, in.ID)
		})

	type crashIn struct {
		ID      string `path:"id"`
		Confirm bool   `query:"confirm" doc:"Must be true."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "crash-component", Method: http.MethodPost, Path: "/v1/components/{id}/crash", Tags: tags,
		Summary: "Kill the instance's process, as a crash would", Description: "The supervisor restarts it with backoff. For testing recovery; needs ?confirm=true."},
		func(ctx context.Context, in *crashIn) (*detail, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if err := s.agentManaged(in.ID, "crash"); err != nil {
				return nil, s.fail(err)
			}
			if !in.Confirm {
				return nil, confirmRequired("Crashing this component (its workloads lose their backend until it restarts)", "?confirm=true")
			}
			if err := s.host.Kill(ctx, in.ID); err != nil {
				return nil, s.fail(err)
			}
			return get(ctx, in.ID)
		})

	huma.Register(s.api, huma.Operation{OperationID: "set-default-component", Method: http.MethodPost, Path: "/v1/components/{id}/default", Tags: tags,
		Summary: "Make this the default instance of its kind"},
		func(ctx context.Context, in *idPath) (*detail, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if err := s.agentManaged(in.ID, "make default"); err != nil {
				return nil, s.fail(err)
			}
			snap, err := s.host.Get(in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			kind, _, _ := strings.Cut(snap.Component, "/")
			if err := s.st.SetDefaultComponentInstance(ctx, kind, in.ID); err != nil {
				return nil, s.fail(err)
			}
			out, err := get(ctx, in.ID)
			if err == nil {
				out.Body.Instance.Warning = s.movesNext(ctx, kind, config.Instance[0])
			}
			return out, err
		})

	huma.Register(s.api, huma.Operation{OperationID: "component-logs", Method: http.MethodGet, Path: "/v1/components/{id}/logs", Tags: tags,
		Summary: "Recent log lines of a component instance", Description: "Live lines arrive on the component.<id> topic as component.log."},
		func(ctx context.Context, in *idPath) (*struct{ Body []component.LogLine }, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if err := s.agentManaged(in.ID, "show the logs of"); err != nil {
				return nil, s.fail(err)
			}
			lines, err := s.host.Logs(in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if lines == nil {
				lines = []component.LogLine{}
			}
			return &struct{ Body []component.LogLine }{lines}, nil
		})

	type delIn struct {
		ID      string `path:"id"`
		Confirm string `query:"confirm" doc:"The instance's exact name."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-component", Method: http.MethodDelete, Path: "/v1/components/{id}", Tags: tags,
		Summary: "Drain, stop and delete a component instance", Description: "Needs ?confirm=<instance name>. An agent:<name> instance added this way is deleted through the agent; its defaults (agent:container, agent:bridge, agent:dir) can't be. Deleting a model provider (ai/*) also deletes every person's own key for it (PUT /v1/ai/providers/{id}/key), in the same transaction; GET /v1/ai/providers shows admins how many (ownKeyCount). A container backend (c/*) that still runs something, or is turned off so Kild cannot tell, answers 409 component_in_use with what to do.", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *delIn) (*empty, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if node, name, ok := deploy.ParseAgentID(in.ID); ok {
				for _, k := range deploy.AgentKinds { // the defaults deployments run on: they follow the agent
					if def, _ := deploy.AgentInstance(k); def == deploy.AgentID("", name) {
						return nil, s.fail(s.agentManaged(in.ID, "delete"))
					}
				}
				if in.Confirm != name {
					return nil, confirmRequired(fmt.Sprintf("Deleting component “%s”", name), fmt.Sprintf("?confirm=%s (the instance name)", name))
				}
				ac, ok := s.agentOf(node).(agentComponents)
				if !ok {
					return nil, s.fail(s.agentManaged(in.ID, "delete"))
				}
				if err := ac.DeleteComponent(ctx, name); connect.CodeOf(err) == connect.CodeFailedPrecondition {
					return nil, problem(http.StatusConflict, "component_in_use", "It can't be deleted yet", connectMsg(err))
				} else if err != nil {
					return nil, problem(http.StatusBadGateway, "agent_refused", "The kild agent didn't delete it", err.Error())
				}
				return nil, nil
			}
			snap, err := s.host.Get(in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Confirm != snap.Name {
				return nil, confirmRequired(fmt.Sprintf("Deleting component “%s”", snap.Name), fmt.Sprintf("?confirm=%s (the instance name)", snap.Name))
			}
			// One the agent should run (componentView's fix) goes without asking: the agent has its workloads.
			if _, ok := s.agent.(agentComponents); !ok || !slices.Contains(agent.HostSide, snap.Component) {
				if err := s.host.Unused(ctx, snap); errors.Is(err, component.ErrInUse) {
					return nil, problem(http.StatusConflict, "component_in_use", "It can't be deleted yet", err.Error())
				} else if err != nil {
					return nil, s.fail(err)
				}
			}
			if snap.Component == github.ID {
				if err := s.SSO().GitHubAppRemovable(ctx, in.ID); err != nil {
					return nil, s.fail(err)
				}
			}
			if err := s.host.Delete(ctx, in.ID); err != nil {
				return nil, s.fail(err)
			}
			if snap.Component == github.ID { // its GitHub provider and linked accounts go with the App
				if err := s.SSO().RemoveGitHubProviders(ctx, principalFrom(ctx), in.ID); err != nil {
					s.log.Warn("removing the deleted GitHub App's sign-in provider failed; delete it in Team → Single sign-on", "instance", in.ID, "err", err)
				}
			}
			return nil, nil
		})
}
