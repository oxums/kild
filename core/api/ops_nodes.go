package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/oxums/kild/core/agent"
	"github.com/oxums/kild/core/audit"
	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/coding"
	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/doctor"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/nodes"
	"github.com/oxums/kild/core/nodes/link"
	"github.com/oxums/kild/core/notify"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/sandbox"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/tailscale"
	"github.com/oxums/kild/core/update"
	agentv1 "github.com/oxums/kild/gen/kild/agent/v1"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	"github.com/oxums/kild/sdk/go/require"
)

// Nodes: other machines of this Kild (core/nodes, D350). This file is the API,
// what the rest of the server asks about nodes, and the checks that make a new
// machine ready. Everything a node answers is untrusted: its words are cleaned
// and shown as its own, and a fix or a command always comes from this server.

func init() {
	notify.RegisterEvent(notify.EventType{Name: "node.unreachable", Group: "Nodes", Title: "Node unreachable", Description: "A machine of this Kild has not been heard of for cluster.heartbeat.timeout. What runs on it keeps running.", Severity: notify.Critical})
	notify.RegisterEvent(notify.EventType{Name: "node.back", Group: "Nodes", Title: "Node is back", Description: "A machine that was unreachable is connected again.", Severity: notify.Info})
}

const installURL = "https://cdn.lu2000luk.com/kild/install.sh"

func (s *Server) newNodes() *nodes.Service {
	return nodes.New(nodes.Options{Store: s.st, Config: s.cfg, Logger: s.log.With("area", "nodes"), Version: s.version,
		Publish: func(e domain.Event) {
			s.bus.PublishEphemeral(e)
			s.forgetRegistryLogin(e.SubjectID)
			s.mesh.Kick() // who is there, or how it can be reached, may be different now
			s.builders.Kick()
			if !s.nodes.Away(e.SubjectID) { // one that is back may still have ports open that it lost meanwhile; one that is gone leaves DNS
				s.deploy.ResyncRoutes()
			}
		},
		Host: s.nodeHost, Proxied: s.nodeProxied, Public: s.nodePublic, Inspect: s.inspectNode, Machine: agent.MachineHash,
		Own: func() []string {
			f, _ := agent.ThisMachine(cmp.Or(s.dataDir, "."))
			return nodes.FactsOf(f).Addresses
		},
		PortOwner: func(port string) string {
			n, err := strconv.Atoi(port)
			if err != nil {
				return ""
			}
			return doctorProbe().PortOwner(n)
		},
		Tailscale: func(ctx context.Context) (*tailscale.Status, *tailscale.Prefs, error) {
			c := doctor.TailscaleClient(s.cfg)
			st, err := doctorProbe().TailscaleStatus(ctx, c)
			if err != nil {
				return nil, nil, err
			}
			prefs, _ := c.Prefs(ctx) // what they add is a warning
			return st, prefs, nil
		},
		TailscaleAPI: s.tailscaleAPI,
		Notify: func(ctx context.Context, title, body string, bad bool) {
			n := notify.Notification{Event: "node.back", Severity: notify.Info, Title: title, Body: body}
			if bad {
				n.Event, n.Severity = "node.unreachable", notify.Critical
			}
			if err := (lazyNotify{s}).Send(ctx, n); err != nil {
				s.log.Warn("telling admins about a node", "err", err)
			}
		}})
}

// tailscaleAPI is Kild's access to Tailscale's API: the credentials of the component
// Tailscale (n/ts), the oldest first. nil without any.
func (s *Server) tailscaleAPI() *tailscale.API {
	if s.host == nil {
		return nil
	}
	list := s.host.InstancesOf("n/ts")
	slices.SortFunc(list, func(a, b component.Record) int { return a.CreatedAt.Compare(b.CreatedAt) })
	for _, r := range list {
		var c tailscale.Credentials
		if r.Enabled && json.Unmarshal(r.Config, &c) == nil && c.Set() {
			return c.API(nodes.SignInHelp)
		}
	}
	return nil
}

func (s *Server) startNodes(ctx context.Context) {
	if r, err := s.st.GetRecord(ctx, kindNodeName, seenName); err == nil {
		var host string
		if json.Unmarshal(r.Data, &host) == nil && host != "" {
			s.behindProxy.Store(&host)
		}
	}
	s.nodes.SetWorkloads(nodeWork{s})
	s.nodes.Handle("/v2/", http.HandlerFunc(s.servePulls))
	if s.builders != nil {
		s.nodes.Handle("/build/", s.builders)
	}
	s.routers.ctx = ctx
	if err := s.nodes.Start(ctx); err != nil {
		s.log.Error("nodes could not be started, so other machines stay disconnected until kild restarts", "err", err)
	}
	if err := s.mesh.Start(ctx); err != nil {
		s.log.Error("the network between nodes stays as it is until kild restarts", "err", err)
	}
	s.wg.Go(func() { s.probes.run(ctx) }) // whether people outside get to the public ports (port_probes.go)
	s.wg.Go(func() { s.followSwitches(ctx) })
	s.wg.Go(func() { s.watchGPUs(ctx) })
	s.wg.Go(func() { s.measureServer(ctx) }) // as the nodes measure themselves (ops_node_match.go, D514)
	s.wg.Go(func() { s.sweepHolds(ctx) })
}

// nodeHost is where machines most likely reach this server: the dashboard's
// public address, else the one this request came to. A command on the server
// itself names no address of use to others, so then it is the one Cloudflare was
// seen to pass requests for.
func (s *Server) nodeHost(ctx context.Context) string {
	if u, err := url.Parse(s.publicURL()); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	host := hostName(requestFrom(ctx).Host)
	if seen := s.behindProxy.Load(); seen != nil {
		if ip, err := netip.ParseAddr(host); host == "localhost" || err == nil && ip.IsLoopback() {
			return hostName(*seen)
		}
	}
	return host
}

// The record of the name that Cloudflare was seen to pass requests for.
const kindNodeName, seenName = "node.name", "cloudflare"

// seeName keeps that name, also over a restart: a command made on this server itself
// comes without it. An admin who comes by it without Cloudflare ends that.
func (s *Server) seeName(ctx context.Context, host string, cloudflare bool) {
	seen, err := s.behindProxy.Load(), error(nil)
	ctx = context.WithoutCancel(ctx)
	switch {
	case cloudflare && (seen == nil || *seen != host):
		s.behindProxy.Store(&host)
		err = s.st.PutRecord(ctx, &store.Record{Kind: kindNodeName, ID: seenName, Scope: "instance", Data: mustJSON(host)})
	case !cloudflare && seen != nil && hostName(*seen) == hostName(host):
		s.behindProxy.Store(nil)
		err = s.st.DeleteRecord(ctx, kindNodeName, seenName)
	}
	if err != nil {
		s.log.Warn("remembering that the dashboard is behind Cloudflare", "err", err)
	}
}

// hostName is the name or address in a Host header.
func hostName(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return deploy.CanonHost(strings.Trim(host, "[]"))
}

// nodeProxied: that address belongs to a tunnel or to Cloudflare, which carry web
// requests only. Any other proxy may be on this machine, so its name can work for TCP.
func (s *Server) nodeProxied(ctx context.Context) bool {
	host, r := deploy.CanonHost(s.nodeHost(ctx)), requestFrom(ctx)
	if hostName(r.Host) == host {
		cloudflare := r.Header.Get("Cf-Ray") != ""
		if authz.Admin(principalFrom(ctx), authz.Manage) { // nodes are told it from now on
			s.seeName(ctx, r.Host, cloudflare)
		}
		if cloudflare {
			return true
		}
	}
	if seen := s.behindProxy.Load(); seen != nil && hostName(*seen) == host {
		return true
	}
	return slices.ContainsFunc(s.deploy.SelfHosts(), func(h deploy.SelfHost) bool { return deploy.CanonHost(h.Host) == host })
}

// nodePublic is the address the dashboard opens with over HTTPS, for machines
// that come in that way (D425); "" when Kild knows none. Only a name: nobody
// vouches for the certificate of a bare or a private address.
func (s *Server) nodePublic(ctx context.Context) string {
	known := []string{s.publicURL()}
	for _, h := range s.deploy.SelfHosts() {
		known = append(known, "https://"+h.Host)
	}
	known = append(known, requestBase(ctx))
	if seen := s.behindProxy.Load(); seen != nil {
		known = append(known, "https://"+*seen)
	}
	for _, a := range known {
		u, err := url.Parse(a)
		if err != nil || u.Scheme != "https" || net.ParseIP(u.Hostname()) != nil || !strings.Contains(u.Hostname(), ".") || strings.HasSuffix(u.Hostname(), ".localhost") {
			continue
		}
		return "https://" + u.Host
	}
	return ""
}

// serveNodeLink takes a node in on the dashboard's own address (core/nodes/https.go).
func (s *Server) serveNodeLink(w http.ResponseWriter, r *http.Request) {
	from, _ := netip.ParseAddr(s.clientIP(r))
	if p := s.nodes.ServeHTTPS(w, r, from); p != nil {
		writeProblem(w, p.Status, p.Code, p.Title, p.Detail)
	}
}

// agentOf is the agent of the server's own machine ("") or of a node.
func (s *Server) agentOf(node string) any {
	if node == "" {
		return s.agent
	}
	return agent.Over(s.nodes.Client(node))
}

// ---- what nodes answer ----

// answers keeps the last answer of every node to one question.
type answers[T any] struct {
	mu   sync.Mutex
	last map[string]T
}

type answer[T any] struct {
	Value T
	OK    bool  // Value is an answer, of now or an earlier one
	Stale bool  // of an earlier one
	Err   error // why there is none of now
}

// askNodes asks nodes at the same time. A page waits for one no longer than
// cluster.call.timeout and then gets its last answer, marked as old.
func askNodes[T any](ctx context.Context, s *Server, kept *answers[T], ids []string, ask func(ctx context.Context, node string) (T, error)) map[string]answer[T] {
	out := make(map[string]answer[T], len(ids))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() {
			cctx, cancel := context.WithTimeout(ctx, link.SetCallTimeout.Get(s.cfg, config.Instance))
			defer cancel()
			var a answer[T]
			if a.Err = s.nodes.Reach(id); a.Err == nil {
				a.Value, a.Err = ask(cctx, id)
			}
			kept.mu.Lock()
			if a.Err == nil {
				if kept.last == nil {
					kept.last = map[string]T{}
				}
				kept.last[id], a.OK = a.Value, true
			} else {
				a.Value, a.OK = kept.last[id]
				a.Stale = true
			}
			kept.mu.Unlock()
			mu.Lock()
			out[id] = a
			mu.Unlock()
		})
	}
	wg.Wait()
	kept.mu.Lock()
	maps.DeleteFunc(kept.last, func(id string, _ T) bool { return !s.nodes.Has(id) })
	kept.mu.Unlock()
	return out
}

func (s *Server) nodeIDs() []string {
	var ids []string
	for _, n := range s.nodes.Names() {
		ids = append(ids, n.ID)
	}
	return ids
}

var agentNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// nodeInstances is what a node's agent runs. Anything but a known component
// with a readable configuration is left out.
func (s *Server) nodeInstances(ctx context.Context, c *agent.Client) ([]*agentv1.ComponentInstance, error) {
	list, err := c.Components(ctx)
	if err != nil {
		return nil, err
	}
	if most := link.SetMaxComponents.Get(s.cfg, config.Instance); len(list) > most {
		return nil, fmt.Errorf("the node says it runs %d components, more than cluster.components.max allows (%d)", len(list), most)
	}
	var out []*agentv1.ComponentInstance
	names := map[string]bool{}
	for _, ci := range list {
		if !agent.Runs(ci.Component) || !agentNameRE.MatchString(ci.Name) || len(ci.Config) > 0 && !json.Valid(ci.Config) || names[ci.Name] {
			continue
		}
		names[ci.Name] = true
		ci.State, ci.Reason = nodes.Clean(ci.State, 32), nodes.Clean(ci.Reason, 600)
		out = append(out, ci)
	}
	return out, nil
}

// nodeViews are the components of every node, for the components page.
func (s *Server) nodeViews(ctx context.Context) []ComponentView {
	return s.nodeViewsOf(ctx, s.nodeIDs())
}

func (s *Server) nodeViewsOf(ctx context.Context, ids []string) []ComponentView {
	got := askNodes(ctx, s, &s.nodeComps, ids, func(ctx context.Context, id string) ([]*agentv1.ComponentInstance, error) {
		return s.nodeInstances(ctx, agent.Over(s.nodes.Client(id)))
	})
	var out []ComponentView
	for _, id := range ids {
		a := got[id]
		for _, ci := range a.Value {
			v := s.agentInstanceView(ctx, id, ci)
			v.NodeName, v.Stale = s.nodes.Name(id), a.Stale
			def, ok := deploy.AgentInstance(v.Kind)
			v.IsDefault = ok && deploy.AgentID("", v.Name) == def
			switch {
			case a.Stale:
				v.ConfigNote = "Its node did not answer in time, so this is its last known state. Check the node on Settings, Nodes"
			case len(ci.Config) > 0:
				v.Config, v.SecretsSet = ci.Config, ci.SecretsSet
			default:
				v.ConfigNote = "The agent of node " + v.NodeName + " does not report its configuration. Update the node: kild nodes update " + v.NodeName
			}
			out = append(out, v)
		}
	}
	return out
}

func (s *Server) nodeView(ctx context.Context, node, id string) (ComponentView, error) {
	if !s.nodes.Has(node) {
		return ComponentView{}, problem(http.StatusNotFound, "not_found", "No such component", "The node it ran on was removed from Kild.")
	}
	for _, v := range s.nodeViewsOf(ctx, []string{node}) {
		if v.ID == id {
			return v, nil
		}
	}
	if err := s.nodes.Reach(node); err != nil {
		return ComponentView{}, err
	}
	return ComponentView{}, problem(http.StatusNotFound, "not_found", "No such component", fmt.Sprintf("The agent of node %s runs no component with the id %s. GET /v1/components lists them.", s.nodes.Name(node), id))
}

// ---- logs and stats of what runs on nodes ----

// nodeSnapshots are the sandbox backends on nodes that have sandboxes, for the collector.
func (s *Server) nodeSnapshots() []component.Snapshot {
	if !s.nodes.Exists() {
		return nil
	}
	var out []component.Snapshot
	for _, id := range s.placedOn() { // services (ops_placement.go)
		if node, name, _ := deploy.ParseAgentID(id); s.nodes.Reach(node) == nil {
			out = append(out, component.Snapshot{ID: id, Kind: "container", Component: "c/container", Name: name, State: component.StateServing})
		}
	}
	for _, id := range s.routers.up() { // access logs (ops_routers.go)
		out = append(out, component.Snapshot{ID: deploy.AgentID(id, deploy.RouterInstance), Kind: "ingress", Component: nodeRouter, Name: deploy.RouterInstance, State: component.StateServing})
	}
	placed, err := s.sbx().Placed(context.Background())
	if err != nil {
		s.log.Warn("reading which sandboxes are on nodes", "err", err)
		return out
	}
	s.nodePlaced.Store(&placed)
	for id := range placed {
		if node, name, _ := deploy.ParseAgentID(id); s.nodes.Reach(node) == nil && !slices.ContainsFunc(out, func(x component.Snapshot) bool { return x.ID == id }) {
			out = append(out, component.Snapshot{ID: id, Kind: "container", Component: "c/gvisor", Name: name, State: component.StateServing})
		}
	}
	return out
}

// workloadLabels says whose logs and stats a workload's are. A node's word is
// not taken for it: only what this server put there counts, with the
// environment this server knows, so no node can write into others' logs.
func (s *Server) workloadLabels(instance string, lb map[string]string) map[string]string {
	node, _, _ := deploy.ParseAgentID(instance)
	if node == "" {
		return lb
	}
	if lb[deploy.LabelDeployment] != "" {
		return s.placedLabels(node, lb)
	}
	placed := s.nodePlaced.Load()
	if placed == nil {
		return nil
	}
	id := lb[sandbox.LabelSandbox]
	env, ok := (*placed)[instance][id]
	if !ok {
		return nil
	}
	return map[string]string{sandbox.LabelSandbox: id, sandbox.LabelEnv: env}
}

// ---- what is on nodes ----

// nodeWork tells core/nodes about the services, sandboxes, dev boxes and builds on each machine.
type nodeWork struct{ s *Server }

const workDevbox = "dev box"

func (w nodeWork) On(ctx context.Context) (map[string][]nodes.Work, error) {
	out, err := w.s.sbx().Work(ctx)
	if err != nil {
		return nil, err
	}
	boxes, err := w.s.devboxes().OnNodes(ctx)
	if err != nil {
		return nil, err
	}
	for _, b := range boxes { // people know a dev box by its own name, not its sandbox's
		on := out[b.Node]
		if i := slices.IndexFunc(on, func(x nodes.Work) bool { return b.SandboxID != "" && x.ID == b.SandboxID }); i >= 0 {
			on[i].Kind, on[i].ID, on[i].Name = workDevbox, b.ID, b.Name
			continue
		}
		out[b.Node] = append(on, nodes.Work{Kind: workDevbox, ID: b.ID, Name: b.Name, ProjectID: b.ProjectID, State: b.State})
	}
	w.builds(out)
	return out, w.services(ctx, out)
}

func (w nodeWork) Clear(ctx context.Context, node string, force bool) ([]string, error) {
	did, err := w.s.sbx().ClearNode(ctx, node, force)
	moved, merr := w.s.deploy.ClearNode(ctx, node, force)
	if force {
		if n := w.s.builders.Evict(node); n > 0 {
			moved = append(moved, fmt.Sprintf("%d %s started again on another machine", n, plural(n, "build is", "builds are")))
		}
	}
	return append(did, moved...), errors.Join(err, merr)
}

// Arriving refuses while a deployment that no other machine can take is on its way there: the removal would
// wait for it in vain, and whether it may be stopped halfway, in a migration for example, is for a person to say.
func (w nodeWork) Arriving(ctx context.Context, node string) error {
	list, err := w.s.deploy.OnlyTo(ctx, node)
	if err != nil || len(list) == 0 {
		return err
	}
	at, first := w.s.nodes.Name(node), list[0]
	name, id := resourceLabel(first.Snapshot), first.Deployment.ID
	title, others := name+" is being deployed to "+at, ""
	if len(list) > 1 {
		var more []nodes.Work
		for _, x := range list[1:] {
			more = append(more, nodes.Work{Name: resourceLabel(x.Snapshot), Kind: x.Deployment.ID})
		}
		title = fmt.Sprintf("%s and %d more are being deployed to %s", name, len(more), at)
		others = " The same is true of " + workNames(more, func(nodes.Work) bool { return true }) + "."
	}
	return &nodes.Problem{Status: http.StatusConflict, Code: "node_deploying", Title: title,
		Detail: fmt.Sprintf("Deployment %s of %s is %s, and no other machine can take it: %s.%s Kild does not stop it by itself, because that could leave a database migration half done, for example. Nothing was changed. "+
			"Cancel it (kild service %s deployments abort %s), or wait until it is over and let the service run on another machine too (its Settings, Resources, Where it runs). Then remove %s again. "+
			"After a cancel that can take a little longer, until Kild has cleaned up what the deployment started there (deploy.orphans.grace). To remove %s at once and stop nothing on it: kild nodes remove %s --leave-work",
			id, name, first.Deployment.State, first.Why, others, deploy.CmdArg(name), id, at, at, at)}
}

// Delete deletes what only exists there. Services are not deleted with a
// machine: they start on others first, and one with its data there stops this.
func (w nodeWork) Delete(ctx context.Context, node string) error {
	if err := w.dataStays(ctx, node); err != nil {
		return err
	}
	if err := w.moveAway(ctx, node); err != nil {
		return err
	}
	w.s.builders.Evict(node)
	boxes, err := w.s.devboxes().OnNodes(ctx)
	if err != nil {
		return err
	}
	for _, b := range boxes { // first: a dev box deletes its own sandbox and files
		if b.Node == node {
			err = errors.Join(err, w.s.devboxes().Delete(ctx, b.ID))
		}
	}
	return errors.Join(err, w.s.sbx().DeleteNode(ctx, node))
}

func (w nodeWork) Lost(ctx context.Context, node string) error {
	return errors.Join(w.s.devboxes().LoseNode(ctx, node), w.s.sbx().LoseNode(ctx, node))
}

// sandboxOwners says what sandboxes belong to: a dev box, a coding task, or nothing.
func (s *Server) sandboxOwners(ctx context.Context) (func(map[string]string) (string, bool), error) {
	boxes, err := s.devboxes().OnNodes(ctx)
	if err != nil {
		return nil, err
	}
	busy := map[string]bool{}
	for _, b := range boxes {
		busy[b.ID] = b.SettingUp()
	}
	return func(md map[string]string) (string, bool) {
		if id := md[coding.MetaDevbox]; id != "" {
			return workDevbox, busy[id]
		}
		if id := md[coding.MetaTask]; id != "" {
			return "coding task", s.aiP3.coding.AtWork(id)
		}
		return "", false
	}, nil
}

// ---- making a machine ready ----

// nodeSteps are the components a node needs, by the step of the checklist they belong to.
var nodeSteps = []struct{ step, component string }{{"containerd", "c/container"}, {"network", "net/bridge"}, {"sandboxes", "c/gvisor"}}

// nodeSandboxes is the gVisor instance sandboxes on a node run in (core/sandbox).
const nodeSandboxes = "gvisor"

// inspectNode looks at what a node has installed and, once gVisor is there,
// sets up what its sandboxes run in.
func (s *Server) inspectNode(ctx context.Context, node string, fresh bool) ([]nodes.Check, error) {
	c := agent.Over(s.nodes.Client(node))
	info, err := c.Agent.GetInfo(ctx, connect.NewRequest(&agentv1.GetInfoRequest{}))
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, n := range nodeSteps {
		ids = append(ids, n.component)
	}
	found, err := c.CheckRequirements(ctx, ids, fresh)
	if err != nil {
		return nil, err
	}
	facts := agent.FactsFromProto(found.GetFacts())
	var out []nodes.Check
	missing := map[string]bool{} // by step
	seen := map[string]bool{}
	noGVisor := doctor.MissingOn(facts.Arch, "c/gvisor") != "" // riscv64 (D378): such a node takes everything but sandboxes
	for _, n := range nodeSteps {
		if n.step == "sandboxes" && noGVisor {
			missing[n.step] = true
			out = append(out, nodes.Check{Step: n.step, Name: "Sandboxes run on other machines", OK: true,
				Detail: "gVisor, which keeps them apart, does not exist for " + facts.Arch + ". Services, databases and crons run here"})
			continue
		}
		desc, err := s.host.Describe(ctx, n.component)
		if err != nil {
			return nil, err
		}
		i := slices.IndexFunc(found.GetComponents(), func(x *agentv1.ComponentRequirements) bool { return x.GetComponent() == n.component })
		for _, r := range desc.Requirements {
			f := require.Found{Problem: "its agent did not say"}
			if i >= 0 {
				for _, x := range found.Components[i].GetFound() {
					if x.GetName() == r.Name {
						f = require.Found{Met: x.GetMet(), Path: x.GetPath(), Version: x.GetVersion(), Problem: x.GetProblem()}
					}
				}
			}
			if !f.Met && !r.Optional {
				missing[n.step] = true
			}
			if seen[r.Name] || r.Optional && !f.Met {
				continue
			}
			seen[r.Name] = true
			ck := nodes.Check{Step: n.step, Name: r.Name, OK: f.Met, Detail: strings.TrimSpace(f.Path + " " + f.Version)}
			if !f.Met {
				ck.Detail = f.Problem
				ck.Fix, ck.Command = nodeInstall(require.Explain(r, facts, f))
			}
			out = append(out, ck)
		}
	}
	for _, ck := range info.Msg.GetChecks() {
		switch {
		case ck.GetName() == "containerd" && !ck.GetOk() && !missing["containerd"]:
			missing["containerd"] = true
			out = append([]nodes.Check{{Step: "containerd", Name: "containerd runs", Detail: ck.GetFix(), Fix: "containerd is installed there and does not answer. Start it",
				Command: "sudo systemctl enable --now containerd && sudo systemctl status containerd --no-pager"}}, out...)
		case ck.GetName() == "cgroup v2":
			c := nodes.Check{Step: "system", Name: "cgroup v2", OK: ck.GetOk()}
			if !c.OK {
				missing["system"] = true
				c.Fix = "Sandboxes need cgroup v2, and that machine started without it. Add systemd.unified_cgroup_hierarchy=1 to its kernel command line and restart it"
			}
			out = append(out, c)
		case ck.GetName() == "docker firewall":
			c := nodes.Check{Step: "network", Name: "Docker's firewall", OK: ck.GetOk()}
			if !c.OK {
				c.Fix, c.Command = "Docker on that machine drops what Kild's containers send and what comes from your other machines. Let both through. Installed again with --docker-forward, Kild keeps the rules when Docker restarts", doctor.DockerForward
			}
			out = append(out, c)
		}
	}
	if missing["containerd"] || missing["system"] {
		return out, nil // nothing below can start without them
	}
	if !missing["sandboxes"] {
		if err := s.setUpSandboxes(ctx, c); err != nil {
			return nil, err
		}
	} else if noGVisor { // no gVisor instance can tell that the first setup is over
		if err := s.nodes.FirstSetup(ctx, node, func() (bool, error) {
			list, err := s.nodeInstances(ctx, c)
			if err != nil {
				return false, err
			}
			return s.takeInternetRules(ctx, c, list)
		}); err != nil {
			return nil, err
		}
	}
	list, err := s.settledInstances(ctx, c, s.nodes.Name(node))
	if err != nil {
		return nil, err
	}
	for _, n := range nodeSteps {
		if missing[n.step] || n.step == "containerd" {
			continue
		}
		name := nodeSandboxes
		if kind, _, _ := strings.Cut(n.component, "/"); n.step != "sandboxes" {
			_, name, _ = deploy.ParseAgentID(deploy.NodeInstance(node, kind))
		}
		ck := nodes.Check{Step: n.step, Name: map[string]string{"network": "Network component", "sandboxes": "Sandbox component"}[n.step]}
		if i := slices.IndexFunc(list, func(ci *agentv1.ComponentInstance) bool { return ci.Name == name }); i >= 0 {
			ck.OK = component.State(list[i].State).Running()
			ck.Detail = cmp.Or(list[i].Reason, n.component+" is "+list[i].State)
		} else {
			ck.Detail = n.component + " does not run there"
		}
		if !ck.OK {
			ck.Fix = "Its agent could not start " + n.component + ". Look at its log on that machine, then run the checks again"
			ck.Command = nodeLog
		} else if n.step == "sandboxes" {
			out = append(out, ck)
			ck = s.nodeBootCheck(ctx, node)
		}
		out = append(out, ck)
	}
	if !missing["network"] {
		out = append(out, s.mesh.Check(ctx, node)...) // are there address ranges that work there (D353)
	}
	return out, nil
}

const nodeLog = "sudo journalctl -u kild-agent -n 100 --no-pager"

// nodeInstall is how to install what a node misses, from this server's own list.
func nodeInstall(st require.RequirementStatus) (fix, command string) {
	if st.Recipe == "" || len(st.Recipes) == 0 {
		return strings.TrimSpace(st.Name + " is missing on that machine, and Kild knows no command for its system. How to install it: " + st.DocsURL), ""
	}
	return st.Name + " is missing on that machine. Install it, then run the checks again", st.Recipes[0].Command
}

func (s *Server) setUpSandboxes(ctx context.Context, c *agent.Client) error {
	list, err := s.nodeInstances(ctx, c)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(list, func(ci *agentv1.ComponentInstance) bool { return ci.Name == nodeSandboxes }) {
		return nil
	}
	if _, err := s.takeInternetRules(ctx, c, list); err != nil { // before gVisor: once that is there, the first setup is over
		return err
	}
	_, err = c.PutComponent(ctx, nodeSandboxes, "c/gvisor", []byte("{}"))
	return err
}

// takeInternetRules lets a new node start with what workloads on the server's
// own machine may not reach. Later changes there follow by themselves (nodeRules).
// It says false while the node has no network component that could take them.
func (s *Server) takeInternetRules(ctx context.Context, c *agent.Client, node []*agentv1.ComponentInstance) (bool, error) {
	ac, ok := s.agent.(agentComponents)
	if !ok {
		return true, nil
	}
	here, err := ac.Components(ctx)
	if err != nil {
		return false, fmt.Errorf("the server's own agent did not say what workloads may reach, and a new node starts with the same rules: %w. Check it on the server: sudo kild agent status", err)
	}
	_, name, _ := deploy.ParseAgentID(deploy.NodeInstance("", deploy.KindNetwork))
	bridge := func(l []*agentv1.ComponentInstance) []byte {
		for _, ci := range l {
			if ci.Name == name {
				return ci.Config
			}
		}
		return nil
	}
	mine := bridge(node)
	cfg, err := stricter(mine, bridge(here))
	if cfg == nil || err != nil {
		return len(mine) > 0, err
	}
	_, err = c.PutComponent(ctx, name, deploy.AgentComponent(deploy.KindNetwork), cfg)
	return err == nil, err
}

// internetRules is what of the server's network configuration nodes follow.
// What the server allows beyond the defaults is about its own LAN, so it stays there.
type internetRules struct {
	Egress *bool    `json:"egress,omitempty"`
	Deny   []string `json:"egressDeny,omitempty"`
}

func (r internetRules) on() bool { return r.Egress == nil || *r.Egress }

func (r internetRules) equal(o internetRules) bool {
	return r.on() == o.on() && slices.Equal(slices.Compact(slices.Sorted(slices.Values(r.Deny))), slices.Compact(slices.Sorted(slices.Values(o.Deny))))
}

// stricter is a node's network configuration with the server's "Internet
// access" off and "Also block" added, nil when that changes nothing.
func stricter(node, server []byte) ([]byte, error) {
	if len(node) == 0 || len(server) == 0 {
		return nil, nil
	}
	var on internetRules
	if err := json.Unmarshal(server, &on); err != nil {
		return nil, fmt.Errorf("reading the network component's configuration: %w", err)
	}
	return follow(node, internetRules{}, on)
}

// follow makes the change that the server's rules went through on a node's too,
// nil when that changes nothing. Only the change: what somebody set on that
// node alone stays.
func follow(node []byte, was, now internetRules) ([]byte, error) {
	var n internetRules
	cfg := map[string]any{}
	if err := errors.Join(json.Unmarshal(node, &n), json.Unmarshal(node, &cfg)); err != nil {
		return nil, fmt.Errorf("reading the network component's configuration: %w", err)
	}
	changed := false
	if was.on() != now.on() && n.on() != now.on() {
		cfg["egress"], changed = now.on(), true
	}
	deny := slices.DeleteFunc(slices.Clone(n.Deny), func(d string) bool { return slices.Contains(was.Deny, d) && !slices.Contains(now.Deny, d) })
	changed = changed || len(deny) != len(n.Deny)
	for _, d := range now.Deny {
		if !slices.Contains(was.Deny, d) && !slices.Contains(deny, d) {
			deny, changed = append(deny, d), true
		}
	}
	if !changed {
		return nil, nil
	}
	cfg["egressDeny"] = append([]string{}, deny...)
	return json.Marshal(cfg)
}

const recNodeRules = "node.internet_rules" // the server's rules a node last got, by node

// nodeRules takes a change of the server's own "Internet access" and "Also
// block" to every connected node, and says which do not have it and why. A node
// seen for the first time has what it was given when it joined, or by hand.
func (s *Server) nodeRules(ctx context.Context, up map[string]bool) map[string]string {
	ac, ok := s.agent.(agentComponents)
	if !ok || len(up) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*deploy.SetAskTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	here, err := ac.Components(ctx)
	if err != nil {
		return nil // nobody knows of a change: the next pass asks again
	}
	_, name, _ := deploy.ParseAgentID(deploy.NodeInstance("", deploy.KindNetwork))
	at := func(l []*agentv1.ComponentInstance) []byte {
		if i := slices.IndexFunc(l, func(ci *agentv1.ComponentInstance) bool { return ci.Name == name }); i >= 0 {
			return l[i].Config
		}
		return nil
	}
	raw := at(here)
	var now internetRules
	if len(raw) == 0 || json.Unmarshal(raw, &now) != nil {
		return nil
	}
	recs, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: recNodeRules}, store.Page{Limit: 1000})
	if err != nil {
		s.log.Warn("reading which Internet rules the nodes have", "err", err)
		return nil
	}
	gave := map[string]internetRules{}
	for _, r := range recs.Items {
		var was internetRules
		if _, there := up[r.ID]; !there {
			_ = s.st.DeleteRecord(ctx, recNodeRules, r.ID) // the node was removed
		} else if json.Unmarshal(r.Data, &was) == nil {
			gave[r.ID] = was
		}
	}
	keep := func(node string) error {
		data, _ := json.Marshal(now)
		return s.st.PutRecord(ctx, &store.Record{Kind: recNodeRules, ID: node, Scope: "instance", Data: data})
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	late := map[string]string{}
	for node, connected := range up {
		was, known := gave[node]
		if known && was.equal(now) {
			continue
		}
		wg.Go(func() {
			err := func() error {
				if !known {
					return keep(node)
				}
				if !connected {
					return errors.New("It is not connected. It gets the server's changed Internet access rules as soon as it is back") //nolint:staticcheck // shown to people as it is
				}
				c := agent.Over(s.nodes.Client(node))
				list, err := s.nodeInstances(ctx, c)
				if err != nil {
					return err
				}
				if there := at(list); len(there) > 0 {
					cfg, err := follow(there, was, now)
					if err != nil {
						return err
					}
					if cfg != nil {
						if _, err := c.PutComponent(ctx, name, deploy.AgentComponent(deploy.KindNetwork), cfg); err != nil {
							return err
						}
						s.log.Info("a node follows the server's changed Internet access rules", "node", node)
					}
				}
				return keep(node)
			}()
			if err != nil {
				mu.Lock()
				late[node] = strings.TrimRight(err.Error(), ".") + "."
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return late
}

// settledInstances waits until none of a node's components is still starting.
func (s *Server) settledInstances(ctx context.Context, c *agent.Client, name string) ([]*agentv1.ComponentInstance, error) {
	for {
		list, err := s.nodeInstances(ctx, c)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(list, func(ci *agentv1.ComponentInstance) bool {
			switch component.State(ci.State) {
			case component.StateStarting, component.StateHandshake, component.StateNegotiating, component.StateConfiguring:
				return true
			}
			return false
		}) {
			return list, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("the components of %s are still starting; look at them there: sudo kild agent status", name)
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// nodeBootCheck asks gVisor on a node whether sandboxes really boot there (D143).
func (s *Server) nodeBootCheck(ctx context.Context, node string) nodes.Check {
	ck := nodes.Check{Step: "sandboxes", Name: "A sandbox starts"}
	cl, err := s.deploy.Components().Container(deploy.AgentID(node, nodeSandboxes))
	if err == nil {
		var res *connect.Response[containerv1.FingerprintResponse]
		if res, err = cl.Fingerprint(ctx, connect.NewRequest(&containerv1.FingerprintRequest{})); err == nil {
			got, ok := doctor.SelfTest(nodeSandboxes, nodeSandboxes, res.Msg.GetAttributes()[doctor.SelfTestAttr])
			ck.OK, ck.Detail = !ok || got.Status == doctor.OK || got.Status == doctor.Skip, got.Value
			if !ck.OK {
				ck.Detail = strings.TrimSpace(got.Value + ". " + got.Detail)
				ck.Fix, ck.Command = "gVisor runs on that machine, and its trial sandbox did not start. Its agent's log there has the whole reason", nodeLog
			}
			return ck
		}
	}
	ck.Detail, ck.Fix = err.Error(), "The sandbox component did not answer. Look at the agent's log on that machine, then run the checks again"
	ck.Command = nodeLog
	return ck
}

// nodeDoctor is one row per node for the doctor.
func (s *Server) nodeDoctor(ctx context.Context) []doctor.Check {
	list, err := s.listNodes(ctx)
	if err != nil {
		return nil
	}
	out := s.meshDoctor()
	if why := s.nodes.Trouble(ctx); why != "" {
		out = append(out, doctor.Check{ID: "node.address", Group: doctor.GroupComponents, Title: "Address nodes connect to", Status: doctor.Warn, Value: "does not let them in",
			Detail: why, Fix: "Settings, Nodes, Add a node shows the same"})
	}
	for _, why := range s.nodes.ServerWarnings() {
		out = append(out, doctor.Check{ID: "node.tailscale", Group: doctor.GroupComponents, Title: "Tailscale for nodes", Status: doctor.Warn, Value: "sign-in ends", Detail: why, Fix: "Do either before that day, and nodes notice nothing"})
	}
	for _, n := range list {
		c := doctor.Check{ID: "node." + n.ID, Group: doctor.GroupComponents, Title: "Node " + n.Name, Status: doctor.OK, Value: strings.ReplaceAll(n.State, "_", " ")}
		if !n.Stale {
			c.Value += ", over " + link.Word(n.Via)
		}
		if !n.Usable {
			c.Status, c.Detail = doctor.Warn, n.Detail
			c.Fix = "Open Settings, Nodes, or run: kild nodes show " + n.Name
			if n.Blocked != nil {
				c.Command = n.Blocked.Command
			}
			for _, ck := range n.Checks {
				if !ck.OK && ck.Command != "" {
					c.Command = ck.Command
					break
				}
			}
		}
		if len(n.Warnings) > 0 {
			c.Status, c.Detail = doctor.Warn, strings.TrimSpace(c.Detail+" "+strings.Join(n.Warnings, " "))
		}
		out = append(out, c)
	}
	if at, soon := s.nodes.Expiring(); soon {
		out = append(out, doctor.Check{ID: "node.authority", Group: doctor.GroupComponents, Title: "Node certificates", Status: doctor.Warn, Value: "end on " + at.UTC().Format("2 Jan 2006"),
			Detail: "This installation's own certificate authority ends then, and no node can connect any more. What runs on them goes on.",
			Fix:    "After that day, make a new command for each node and run it there: it gets its place back with what it runs", Command: "kild nodes add --replace " + list[0].Name})
	}
	return out
}

// ---- API ----

// NodeList is every machine, and whether more can join.
type NodeList struct {
	Nodes    []nodes.Node      `json:"nodes" nullable:"false" doc:"The server's own machine first, then the others, oldest first."`
	Listener nodes.Listener    `json:"listener" doc:"The addresses machines connect to."`
	Joining  []nodes.JoinToken `json:"joining" nullable:"false" doc:"Commands from Add a node that nobody ran yet."`
	Adding   bool              `json:"adding" doc:"Machines can be added: the nodes flag is on."`
	Version  string            `json:"version" doc:"The server's version, which nodes update to."`
}

// NodeJoin is a new join command.
type NodeJoin struct {
	nodes.JoinToken
	Command  string         `json:"command" doc:"Run on the new machine: installs the agent and joins. It works once."`
	Rejoin   string         `json:"rejoin" doc:"For a machine that has Kild installed already."`
	Ways     []NodeJoinWay  `json:"ways" nullable:"false" doc:"The same for each way. Only one of the commands can be used: they hold the same token."`
	Listener nodes.Listener `json:"listener"`
}

// NodeJoinWay is a new join command for one of the ways.
type NodeJoinWay struct {
	nodes.Way
	Command string `json:"command,omitempty" doc:"Missing while this way cannot be used: problem says why."`
	Rejoin  string `json:"rejoin,omitempty"`
}

// nodesAdmin: machines are for instance admins. A token whose scopes leave out
// managing the instance cannot change them, whoever owns it.
func (s *Server) nodesAdmin(ctx context.Context, act authz.Action) (context.Context, error) {
	p, err := me(ctx)
	if err != nil {
		return ctx, err
	}
	if !p.IsAdmin() {
		return ctx, problem(http.StatusForbidden, "admin_only", "Only instance admins can see nodes",
			"Nodes are the machines this Kild runs on. Ask an owner or admin, or to be made an admin in Settings, Users.")
	}
	return store.WithActor(ctx, p.UserID()), s.Authz.Check(ctx, p, act, authz.Resource{Kind: authz.KindInstance})
}

func (s *Server) serverNode() nodes.Node {
	f, u := agent.ThisMachine(cmp.Or(s.dataDir, "."))
	return nodes.Node{ID: nodes.ServerID, Name: nodes.ServerID, Server: true, Role: s.serverRole(), Region: placement.SetServerRegion.Get(s.cfg, config.Instance), Labels: s.serverLabels(), Swap: strings.TrimPrefix(deploy.SetSwapServer.Get(s.cfg, config.Instance), "default"), Public: true, CarriesPorts: true, PublicAddresses: []string{}, State: nodes.StateReady, Usable: true, Facts: nodes.FactsOf(f), Usage: nodes.UsageOf(u),
		Checks: []nodes.Check{}, Steps: []nodes.Step{}, Warnings: s.nodes.ServerWarnings(), Work: []nodes.Work{}}
}

// setServerSwap picks who manages the swap of the server's own machine (D408).
func (s *Server) setServerSwap(ctx context.Context, by string) error {
	at := config.Ref{Scope: config.ScopeInstance}
	if err := s.cfg.Set(at, deploy.SetSwapServer.Key, by, store.Actor(ctx)); err != nil {
		return err
	}
	s.auditQuiet(ctx, audit.Entry{Action: "node.serving", TargetKind: "node", TargetID: nodes.ServerID, TargetName: nodes.ServerID, Meta: map[string]string{"Swap": by}})
	s.publishSetting(ctx, at, deploy.SetSwapServer.Key)
	s.deploy.SwapChanged("")
	s.machineChanged(nodes.ServerID)
	return nil
}

// notServer refuses to change the server's own machine: it is where Kild itself runs.
func notServer(ref, what string) error {
	if ref != nodes.ServerID {
		return nil
	}
	return problem(http.StatusConflict, "server_machine", "This is the server's own machine",
		"Kild itself runs on it, so it cannot be "+what+". To keep new work off it, choose what it is for (kild nodes role server builds), and set sandbox.node to another node for sandboxes.")
}

// joinCommands are the two commands of one way. One for TCP or Tailscale also names the
// dashboard's address: where that is blocked, the machine says so there.
func (s *Server) joinCommands(t *nodes.JoinToken, via string) (install, rejoin string) {
	args, key := " --via "+via, ""
	if via == link.ViaTailscale && t.SignInKey != "" {
		key = "KILD_TAILSCALE_KEY=" + t.SignInKey + " " // as the token below
	}
	for _, v := range slices.Compact([]string{via, link.ViaHTTP}) {
		i := slices.IndexFunc(t.Ways, func(w nodes.Way) bool { return w.Via == v })
		if i < 0 {
			continue
		}
		for _, a := range t.Ways[i].Servers { // quoted: a shell reads the brackets of an IPv6 address as a pattern
			args += " --server '" + a + "'"
		}
	}
	if t.Replace != "" {
		rejoin = " --replace"
	}
	needs := "" // the installer does not ask for containerd and gVisor
	if t.Role == nodes.RoleBuilds {
		needs = " --only-builds"
	}
	version := "" // the server's own: a node newer than the server takes no work
	if v, ok := update.ParseVersion(s.version); ok {
		version = " --version " + v.String()
		if src := update.NewSource(); src.Base != "" && src.Base != update.DefaultBaseURL {
			version += " --base-url '" + src.Base + "'"
		}
	}
	login := ""
	if via == link.ViaTailscale && t.LoginServer != "" {
		login = " --login-server '" + t.LoginServer + "'"
	}
	// The token stays out of the process list, which everyone on that machine can read.
	return "curl -fsSL " + installURL + " | " + key + "KILD_JOIN_TOKEN=" + t.Token + " sh -s -- --node" + version + args + login + needs + rejoin,
		"echo " + t.Token + " | sudo kild agent join -" + args + rejoin
}

func workNames(work []nodes.Work, f func(nodes.Work) bool) string {
	var names []string
	for _, w := range work {
		if f(w) {
			names = append(names, w.Name+" ("+w.Kind+")")
		}
	}
	const most = 10
	if len(names) > most {
		names = append(names[:most], fmt.Sprintf("and %d more", len(names)-most))
	}
	return strings.Join(names, ", ")
}

func (s *Server) registerNodes() {
	s.registerEmulation()
	tags := []string{"Nodes"}
	s.mux.HandleFunc("GET "+link.Path, s.serveNodeLink)
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "node-link", Method: http.MethodGet, Path: link.Path, Tags: tags, Security: []map[string][]string{},
		Summary: "Where machines of this Kild connect over HTTP (WebSocket)",
		Description: "For Kild on other machines only. It upgrades to a WebSocket whose binary messages carry the same TLS 1.3 connection a machine makes to the node address: with this installation's own certificates on both " +
			"sides, so whatever stands in between can neither read nor change it. Needs no sign-in, and a login page or a firewall in front of Kild has to leave this path out. Open only while a node exists or a join command still works " +
			"(404 node_link_closed) and cluster.https.enabled is on (404 node_link_off). Refuses web pages (403 node_link_browser) and says when a proxy drops the headers of a WebSocket (426 upgrade_required).",
		Responses: map[string]*huma.Response{"101": {Description: "Switching to the WebSocket protocol."}},
	})
	type nodeOut struct{ Body nodes.Node }
	type nodePath struct {
		ID string `path:"id" doc:"A node's id or name."`
	}
	show := func(ctx context.Context, ref string) (*nodeOut, error) {
		n, err := s.nodes.Get(ctx, ref)
		if err != nil {
			return nil, s.fail(err)
		}
		s.nodeWarnings(n, s.deploy.CarriedPorts())
		if c, ok := s.routers.Check(n.ID, n.Public, firstAddresses(n)); ok {
			n.Checks = append(n.Checks, c)
		}
		return &nodeOut{*n}, nil
	}

	type nodeListIn struct {
		Fresh bool `query:"fresh" doc:"Ask the server's Tailscale now for the machines of the tailnet (listener.tailscale), and wait for it. Without it they are what it last said."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-nodes", Method: http.MethodGet, Path: "/v1/nodes", Tags: tags,
		Summary: "List nodes (instance admins)",
		Description: "The machines of this Kild with their state, load and what runs on them, from what the server knows already: a node that hangs does not slow the page down. " +
			"Live: node.changed on the nodes topic says when to read it again."},
		func(ctx context.Context, in *nodeListIn) (*struct{ Body NodeList }, error) {
			ctx, err := s.nodesAdmin(ctx, authz.Read)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Fresh {
				s.nodes.ReadTailnet(ctx)
			}
			list, err := s.listNodes(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			open, err := s.nodes.Tokens(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body NodeList }{NodeList{Nodes: append([]nodes.Node{s.serverNode()}, list...), Listener: s.nodes.Listener(ctx), Joining: open,
				Adding: nodes.Flag.On(s.cfg, config.Instance), Version: s.version}}, nil
		})

	type nodeTokenIn struct {
		Body struct {
			Name    string `json:"name,omitempty" maxLength:"40" doc:"What to call the machine. Empty: its host name."`
			Role    string `json:"role,omitempty" enum:"services_and_builds,services,builds" doc:"What the machine will be for. One that builds sees the source code, the build secrets and the logins for private base images of what it builds. Empty: services, or with replace what that node was for."`
			Replace string `json:"replace,omitempty" doc:"A node whose place the machine takes, with its name and id: after a new disk, or a restored backup."`
			Via     string `json:"via,omitempty" enum:"tcp,http,tailscale" doc:"How the machine connects. tcp: faster, best for moving built images. http: slower, works without an open port. tailscale: tcp over the tailnet both machines are on. Empty: tailscale where machines of the tailnet could become nodes, http where this Kild is reached through a tunnel or proxy, tcp otherwise. The machine keeps to it."`
			Server  string `json:"server,omitempty" maxLength:"300" doc:"For tcp: an address of this server that the machine reaches directly, such as 192.168.1.5, a Tailscale address or a public IP. Needed behind a tunnel or proxy (422 address_needed names this server's own)."`
			Keep    bool   `json:"keep,omitempty" doc:"Use that address for the next nodes too (the setting cluster.advertise)."`
			SignIn  bool   `json:"signIn,omitempty" doc:"For tailscale: the command also signs the machine in to the tailnet, where it is not. Kild has Tailscale make a key for it that works once, for the tag in cluster.tailscale.tag, and no longer than the command; it is only in this answer. Whoever has the command can bring one machine onto the tailnet. When no key can be made (listener.tailscale.signIn, signInProblem) the command works without."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-node-join-token", Method: http.MethodPost, Path: "/v1/nodes/join-tokens", Tags: tags, DefaultStatus: http.StatusCreated,
		Summary: "Make a command that adds a machine",
		Description: "The answer holds the whole command. It works once and for cluster.join.ttl, and its token is shown only here. " +
			"The token carries the hash of this installation's certificate, so the machine knows it talks to the right server before it sends the secret. Opens the node address if it was closed. " +
			"ways holds the command for each way a machine can connect, and command the one for via."},
		func(ctx context.Context, in *nodeTokenIn) (*struct {
			CacheControl string `header:"Cache-Control"`
			Body         NodeJoin
		}, error) {
			ctx, err := s.nodesAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Body.Replace != "" {
				if err := notServer(in.Body.Replace, "replaced"); err != nil {
					return nil, s.fail(err)
				}
			}
			t, err := s.nodes.CreateToken(ctx, nodes.NewToken{Name: strings.TrimSpace(in.Body.Name), Replace: strings.TrimSpace(in.Body.Replace), Role: in.Body.Role, SignIn: in.Body.SignIn,
				Via: nodes.Via{Via: in.Body.Via, Server: strings.TrimSpace(in.Body.Server), Keep: in.Body.Keep}})
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Body.Keep {
				s.publishSetting(ctx, config.Ref{Scope: config.ScopeInstance}, link.SetAdvertise.Key)
			}
			out := NodeJoin{JoinToken: *t, Ways: []NodeJoinWay{}, Listener: s.nodes.Listener(ctx)}
			for _, w := range t.Ways {
				jw := NodeJoinWay{Way: w}
				if len(w.Servers) > 0 {
					jw.Command, jw.Rejoin = s.joinCommands(t, w.Via)
				}
				if w.Via == t.Via {
					out.Command, out.Rejoin = jw.Command, jw.Rejoin
				}
				out.Ways = append(out.Ways, jw)
			}
			return &struct {
				CacheControl string `header:"Cache-Control"`
				Body         NodeJoin
			}{"no-store", out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-node-join-token", Method: http.MethodGet, Path: "/v1/nodes/join-tokens/{id}", Tags: tags,
		Summary: "A join command's progress", Description: "nodeId is set once a machine used it, and blocked while one says that TCP or Tailscale does not get through. The token itself is never shown again."},
		func(ctx context.Context, in *idPath) (*struct{ Body nodes.JoinToken }, error) {
			ctx, err := s.nodesAdmin(ctx, authz.Read)
			if err != nil {
				return nil, s.fail(err)
			}
			t, err := s.nodes.Token(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body nodes.JoinToken }{*t}, nil
		})

	type nodeTokenViaIn struct {
		ID   string `path:"id"`
		Body struct {
			Via string `json:"via" enum:"tcp,http,tailscale" doc:"http: the machine goes on that way. tcp, tailscale: it goes on trying the way of its command."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-node-join-token", Method: http.MethodPatch, Path: "/v1/nodes/join-tokens/{id}", Tags: tags,
		Summary: "Use HTTP instead for a machine that does not get through",
		Description: "For a machine that ran the command for tcp or tailscale, does not get through, and waits (blocked). It asks every few seconds and goes on by itself. " +
			"409 when no machine has said so: then run the command for http, which the answer to creating it holds too."},
		func(ctx context.Context, in *nodeTokenViaIn) (*struct{ Body nodes.JoinToken }, error) {
			ctx, err := s.nodesAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			t, err := s.nodes.SetTokenVia(ctx, in.ID, in.Body.Via)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body nodes.JoinToken }{*t}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "revoke-node-join-token", Method: http.MethodDelete, Path: "/v1/nodes/join-tokens/{id}", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Make a join command useless", Description: "For a command that went to the wrong place. One that was used already is refused: remove the node instead."},
		func(ctx context.Context, in *idPath) (*empty, error) {
			ctx, err := s.nodesAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			return nil, s.fail(s.nodes.RevokeToken(ctx, in.ID))
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-node", Method: http.MethodGet, Path: "/v1/nodes/{id}", Tags: tags, Summary: "Get a node"},
		func(ctx context.Context, in *nodePath) (*nodeOut, error) {
			ctx, err := s.nodesAdmin(ctx, authz.Read)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.ID == nodes.ServerID {
				return &nodeOut{s.serverNode()}, nil
			}
			return show(ctx, in.ID)
		})

	type nodeRenameIn struct {
		ID   string `path:"id" doc:"A node's id or name."`
		Body struct {
			Name            string    `json:"name,omitempty" maxLength:"40" doc:"Empty: as it is."`
			Region          *string   `json:"region,omitempty" maxLength:"40" doc:"Which region it counts for, like eu-west: services can ask for replicas per region. Empty text: none."`
			Public          *bool     `json:"public,omitempty" doc:"It serves public traffic: a router runs there with the certificates of the names it serves, and its address is published. Only for machines you trust with those."`
			PublicAddresses *[]string `json:"publicAddresses,omitempty" maxItems:"10" doc:"Where visitors reach it. Empty: the address its connection comes from; needed for a node that is connected over HTTP or Tailscale."`
			CarriesPorts    *bool     `json:"carriesPorts,omitempty" doc:"TCP and UDP ports of services that run on other machines may open on it. Off closes those that do, and asks first (428)."`
			PortName        *string   `json:"portName,omitempty" maxLength:"253" doc:"The name people connect to those ports by, such as tcp.example.com. You make its DNS record. Empty text: the one Kild makes, else its address."`
			Labels          *[]string `json:"labels,omitempty" maxItems:"200" doc:"What you call it by, such as ssd or office: all of them, which replaces those it has. Needs can ask for them (required and prefers). Lowercase letters, digits, dots, dashes and underscores."`
			AddLabels       *[]string `json:"addLabels,omitempty" maxItems:"200" doc:"Labels to give it beside those it has."`
			RemoveLabels    *[]string `json:"removeLabels,omitempty" maxItems:"200" doc:"Labels to take away."`
			Swap            string    `json:"swap,omitempty" enum:"kild,system,default" doc:"Who manages its swap. kild: shared out to services by memory priority, and it counts when deciding whether the machine is short of memory. system: Kild leaves it alone and goes by the memory alone, so services may be put to sleep while swap is free. default: what memory.swap.manage says. Works at once, without a restart."`
			Confirm         bool      `json:"confirm,omitempty" doc:"Required when ports of services open on it and people could not connect by the address they have any more, or at all."`
			Via             string    `json:"via,omitempty" enum:"tcp,http,tailscale" doc:"Connect that way from now on. The node proves it first: when it does not work nothing changes, and the answer says why (502 way_failed). A node that is away because TCP or Tailscale is blocked takes http the next time it asks."`
			Server          string    `json:"server,omitempty" maxLength:"300" doc:"For tcp: an address of this server that the node reaches directly. Needed behind a tunnel or proxy (422 address_needed names this server's own)."`
			Keep            bool      `json:"keep,omitempty" doc:"Use that address for the next nodes too (the setting cluster.advertise). Only once the node connects by it: 409 for one that is away."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-node-settings", Method: http.MethodPatch, Path: "/v1/nodes/{id}", Tags: tags,
		Summary: "Rename a node, or change its region, its labels, how it connects and whether it serves public traffic",
		Description: "Its id stays, and so does everything on it. Settings that name a node (sandbox.node) are not changed along. What runs there is not moved by a new region: that counts from the next deployment on. " +
			"For the server's own machine only region, labels and swap can be set (the settings placement.server_region, placement.server_labels and memory.swap.server)."},
		func(ctx context.Context, in *nodeRenameIn) (*nodeOut, error) {
			ctx, err := s.nodesAdmin(ctx, authz.Manage)
			if err == nil && in.Body.Keep { // it writes a setting, and those ask for this (settingTarget)
				err = s.Auth.Lasting(principalFrom(ctx))
			}
			b := in.Body
			if labels := b.Labels != nil || b.AddLabels != nil || b.RemoveLabels != nil; err == nil && in.ID == nodes.ServerID && (b.Region != nil || labels || b.Swap != "") && b.Name == "" && b.Public == nil && b.PublicAddresses == nil && b.CarriesPorts == nil && b.PortName == nil && b.Via+b.Server == "" {
				if b.Region != nil {
					err = nodes.CheckRegion(*b.Region)
				}
				if err == nil && labels { // first, as they can be refused, and then nothing is changed
					err = s.setServerLabels(ctx, b.Labels, b.AddLabels, b.RemoveLabels)
				}
				if err == nil && b.Region != nil {
					err = s.cfg.Set(config.Ref{Scope: config.ScopeInstance}, placement.SetServerRegion.Key, *b.Region, store.Actor(ctx))
				}
				if err == nil && b.Swap != "" {
					err = s.setServerSwap(ctx, b.Swap)
				}
				if err != nil {
					return nil, s.fail(err)
				}
				return &nodeOut{s.serverNode()}, nil
			}
			if err == nil && in.ID == nodes.ServerID && in.Body.PortName != nil {
				err = problem(http.StatusConflict, "server_machine", "This is the server's own machine",
					"The name people connect to ports on it by is a setting of its own, not one of a node. Set it: kild config set ui.forms.domains.tcp_host <name>")
			}
			if err == nil {
				err = notServer(in.ID, "renamed or connected another way, and it always serves public traffic")
			}
			if err != nil {
				return nil, s.fail(err)
			}
			n, err := s.nodes.Get(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			name := strings.TrimSpace(in.Body.Name)
			if !in.Body.Confirm {
				if err := s.confirmPorts(ctx, n, name, in.Body.CarriesPorts, in.Body.PortName); err != nil {
					return nil, s.fail(err)
				}
			}
			if in.Body.Public != nil && *in.Body.Public && !n.Public {
				web := slices.DeleteFunc(s.deploy.CarriedPorts()[n.ID], func(p nodes.CarriedPort) bool { return p.Kind != "tcp" || p.Port != 80 && p.Port != 443 })
				if len(web) > 0 {
					return nil, s.fail(problem(http.StatusConflict, "port_in_use", "Services have the ports for websites",
						"A server that accepts public traffic needs TCP ports 80 and 443 for websites, and on "+n.Name+" services have them: "+portNames(web)+". Open those on another server first: kild ports via <service> <port>/tcp <server>"))
				}
			}
			if name != "" && name != n.Name {
				if err := s.nodes.Rename(ctx, n.ID, name); err != nil {
					return nil, s.fail(err)
				}
			}
			v := nodes.Serving{Region: in.Body.Region, Public: in.Body.Public, Addresses: in.Body.PublicAddresses, CarriesPorts: in.Body.CarriesPorts, PortName: in.Body.PortName, Labels: b.Labels, AddLabels: b.AddLabels, RemoveLabels: b.RemoveLabels}
			if in.Body.Swap != "" {
				v.Swap = &in.Body.Swap
			}
			if v != (nodes.Serving{}) {
				if err := s.nodes.SetServing(ctx, n.ID, v); err != nil {
					return nil, s.fail(err)
				}
				s.deploy.ResyncRoutes() // who may carry ports, and the address people see
				if v.Swap != nil {
					s.deploy.SwapChanged(n.ID)
				}
			}
			if at := strings.TrimSpace(in.Body.Server); in.Body.Via != "" || at != "" { // last: it may fail
				if err := s.nodes.SetVia(ctx, n.ID, nodes.Via{Via: cmp.Or(in.Body.Via, link.ViaTCP), Server: at, Keep: in.Body.Keep}); err != nil {
					return nil, s.fail(err)
				}
				if in.Body.Keep {
					s.publishSetting(ctx, config.Ref{Scope: config.ScopeInstance}, link.SetAdvertise.Key)
				}
			}
			return show(ctx, n.ID)
		})

	type nodeRoleIn struct {
		ID      string `path:"id" doc:"A node's id or name, or server."`
		Confirm bool   `query:"confirm" doc:"Required when the machine begins to build, ends running services, closes public ports, or is the last one for what it stops doing. The answer without it says what that means (428)."`
		Body    struct {
			Role string `json:"role" enum:"services_and_builds,services,builds" doc:"services: services, databases, crons, sandboxes and dev boxes. builds: images are built there."`
		}
	}
	// Not a field of update-node-settings: it decides who sees source code and secrets (lastingOps).
	huma.Register(s.api, huma.Operation{OperationID: "set-node-role", Method: http.MethodPut, Path: "/v1/nodes/{id}/role", Tags: tags,
		Summary: "Choose what a machine is for",
		Description: "Running services, building images, or both. An image is built on a machine that may build and has the processor the image is for, else on one that emulates it, and Kild brings it to where it runs. " +
			"A machine that builds sees the source code, the build secrets and the logins for private base images of what it builds. What runs there stays, and a build there ends as it would have. " +
			"Public ports of services that run elsewhere close on a machine that only builds, unless carriesPorts is on for it (update-node-settings). " +
			"For the server's own machine this sets placement.use_server and build.nodes.use_server. In the audit log: node.role."},
		func(ctx context.Context, in *nodeRoleIn) (*nodeOut, error) {
			ctx, err := s.nodesAdmin(ctx, authz.Manage)
			if err == nil {
				err = s.setRole(ctx, in.ID, in.Body.Role, in.Confirm)
			}
			if err != nil {
				return nil, s.fail(err)
			}
			if in.ID == nodes.ServerID {
				return &nodeOut{s.serverNode()}, nil
			}
			return show(ctx, in.ID)
		})

	type nodeRemoveIn struct {
		ID      string `path:"id" doc:"A node's id or name."`
		Confirm string `query:"confirm" doc:"The node's name."`
		Work    string `query:"work" enum:"delete,leave" doc:"What happens to what is on it. delete: sandboxes and dev boxes are deleted and services start on other nodes first, which needs the node connected; refused while a volume of a service is there. leave: nothing there is stopped, its sandboxes are marked lost and its services start elsewhere at once, except those with a volume; also for a connected node that is broken or no longer trusted. Empty: delete while it is connected, leave once it is unreachable."`
	}
	type nodeRemoveOut struct {
		Body struct {
			Left string `json:"left,omitempty" doc:"What may still run on the machine because nothing there was stopped, and how to clean it up."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "remove-node", Method: http.MethodDelete, Path: "/v1/nodes/{id}", Tags: tags,
		Summary: "Remove a node",
		Description: "Moves services off it and deletes the sandboxes, snapshots and dev boxes on it (work=delete), then its certificate stops working. An image that is built there is built again on another machine. With work=leave nothing there is stopped: what was on it is marked lost, " +
			"and the answer says what may still run there. While a deployment that no other machine can take is on its way to it, nothing is changed (409 node_deploying): cancel it or wait for it first. When something cannot be deleted the node stays, closed for new work (502 node_work_stays). Needs confirm=<name>."},
		func(ctx context.Context, in *nodeRemoveIn) (*nodeRemoveOut, error) {
			ctx, err := s.nodesAdmin(ctx, authz.Manage)
			if err == nil {
				err = notServer(in.ID, "removed")
			}
			if err != nil {
				return nil, s.fail(err)
			}
			n, err := s.nodes.Get(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Confirm != n.Name {
				what := "Removing node “" + n.Name + "”"
				if names := workNames(n.Work, func(nodes.Work) bool { return true }); names != "" {
					what += " with " + names
				}
				if ports := s.deploy.CarriedPorts()[n.ID]; len(ports) > 0 {
					what += " closes the public ports that open on it, so nobody can connect to them until they open on another server: " + portNames(ports) + ". It"
				}
				if lists := s.listsWith(ctx, n.ID); lists != "" {
					what += " takes it out of the build lists " + lists + ". It"
				}
				return nil, confirmRequired(what, fmt.Sprintf("?confirm=%s (the node's name)", n.Name))
			}
			// Half a removal is worse than a slow one, so a closed page does not stop it.
			left, err := s.nodes.Remove(context.WithoutCancel(ctx), n.ID, in.Work)
			if err != nil {
				return nil, s.fail(err)
			}
			s.deploy.ResyncRoutes() // the ports that opened there say so
			if lists := s.builders.Lists(); lists != nil {
				if err := lists.Forget(context.WithoutCancel(ctx), n.ID); err != nil { // it builds nothing either way
					s.log.Warn("a node that was removed is still named by build lists", "node", n.ID, "err", err)
				}
			}
			out := &nodeRemoveOut{}
			out.Body.Left = left
			return out, nil
		})

	simple := func(id, action, what, summary, desc string, do func(ctx context.Context, ref string) error) {
		huma.Register(s.api, huma.Operation{OperationID: id, Method: http.MethodPost, Path: "/v1/nodes/{id}/" + action, Tags: tags, Summary: summary, Description: desc},
			func(ctx context.Context, in *nodePath) (*nodeOut, error) {
				ctx, err := s.nodesAdmin(ctx, authz.Manage)
				if err == nil {
					err = notServer(in.ID, what)
				}
				if err == nil {
					err = do(ctx, in.ID)
				}
				if err != nil {
					return nil, s.fail(err)
				}
				return show(ctx, in.ID)
			})
	}
	simple("cordon-node", "cordon", "closed for new work", "Stop new work on a node", "What runs there stays, and what is paused there may still wake up.",
		func(ctx context.Context, ref string) error { return s.nodes.Cordon(ctx, ref, true) })
	simple("uncordon-node", "uncordon", "opened for new work", "Allow new work on a node again", "Also ends a drain.",
		func(ctx context.Context, ref string) error { return s.nodes.Cordon(ctx, ref, false) })
	simple("check-node", "check", "checked here: use kild doctor", "Check what a node has installed", "Looks again at containerd, the network and gVisor, and starts a throwaway sandbox. Every failed check carries the command that fixes it.",
		func(ctx context.Context, ref string) error { _, err := s.nodes.Check(ctx, ref); return err })
	simple("update-node", "update", "updated here: use kild update", "Update a node to the server's version", "One node at a time. Its sandboxes keep running while its agent restarts.", s.nodes.Update)

	type nodeDrainIn struct {
		ID      string `path:"id" doc:"A node's id or name."`
		Force   bool   `query:"force" doc:"Do not wait for sandboxes in use and services with a volume: pause those and move these with their data, which stops them for the end of the copy."`
		Cancel  bool   `query:"cancel" doc:"End the drain and allow new work as before."`
		Confirm bool   `query:"confirm" doc:"Required, except with cancel: it pauses what runs there."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "drain-node", Method: http.MethodPost, Path: "/v1/nodes/{id}/drain", Tags: tags,
		Summary: "Move work away from a node",
		Description: "Closes it for new work, starts its services on other nodes without a gap, and pauses sandboxes nobody uses, with their memory and files kept on the node. Sandboxes in use, services with a volume there and images that are built there are waited for, " +
			"up to cluster.drain.timeout; then the node asks: force pauses those sandboxes, moves those services with their data and builds those images on another machine, cancel goes back. Drained, the machine can be switched off."},
		func(ctx context.Context, in *nodeDrainIn) (*nodeOut, error) {
			ctx, err := s.nodesAdmin(ctx, authz.Manage)
			if err == nil {
				err = notServer(in.ID, "drained")
			}
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Cancel {
				if err := s.nodes.CancelDrain(ctx, in.ID); err != nil {
					return nil, s.fail(err)
				}
				return show(ctx, in.ID)
			}
			n, err := s.nodes.Get(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if !in.Confirm {
				detail := "Node " + n.Name + " gets no new work"
				if names := workNames(n.Work, func(w nodes.Work) bool { return w.Kind == workService }); names != "" {
					detail += ". Started on other nodes without a gap: " + names
				}
				if names := workNames(n.Work, func(w nodes.Work) bool { return w.Kind == workBound }); names != "" {
					if in.Force {
						detail += ". Moved with their data, and stopped for the end of the copy: " + names
					} else {
						detail += ". Their data is there, so they stay until you move them: " + names
					}
				}
				if names := workNames(n.Work, func(w nodes.Work) bool { return w.Running && !w.InUse && w.Kind != workService && w.Kind != workBound }); names != "" {
					detail += ". Paused now: " + names
				}
				if names := workNames(n.Work, func(w nodes.Work) bool { return w.Kind == nodes.WorkBuild }); names != "" {
					if in.Force {
						detail += ". Built there, and started again on another machine: " + names
					} else {
						detail += ". Built there, and waited for: " + names
					}
				}
				if names := workNames(n.Work, func(w nodes.Work) bool {
					return w.Running && w.InUse && w.Kind != workBound && w.Kind != nodes.WorkBuild
				}); names != "" {
					if in.Force {
						detail += ". In use, and paused now too: " + names
					} else {
						detail += ". In use, and waited for: " + names
					}
				}
				if ports := s.deploy.CarriedPorts()[n.ID]; len(ports) > 0 {
					detail += ". Public ports that stay open there, and close when you switch it off: " + portNames(ports)
				}
				return nil, problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required", detail+". Repeat the request with ?confirm=true.")
			}
			if err := s.nodes.StartDrain(context.WithoutCancel(ctx), n.ID, in.Force); err != nil {
				return nil, s.fail(err)
			}
			return show(ctx, n.ID)
		})
}
