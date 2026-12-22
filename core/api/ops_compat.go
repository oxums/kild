package api

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/compat"
	"github.com/lu2000luk/kild/core/compat/resp"
	"github.com/lu2000luk/kild/core/compat/sqs"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/queues"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/telemetry"
	"github.com/lu2000luk/kild/core/vars"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// Connection strings (P3c, D314 to D323, docs/32-kv-queue-compat-plan.md):
// Redis clients on key-value stores, SQS clients on queues. core/compat has
// the keys, listeners and counters, its resp and sqs packages the protocols.
// This file wires them to the core: private names, the public routes, the
// variables, the checks at staging and the API under /v1/compat/{id}.

// sqsPath is where the instance address answers the SQS API (public queues).
const sqsPath = "/sqs"

// The variables a connection string adds (vars.PlatformDefs); the last of each only while it is reachable from outside.
var compatVarNames = map[domain.ResourceKind][]string{
	domain.KindKV:    {"REDIS_URL", "REDIS_HOST", "REDIS_PORT", "REDIS_PASSWORD", "REDIS_PUBLIC_URL"},
	domain.KindQueue: {"SQS_QUEUE_URL", "AWS_ENDPOINT_URL_SQS", "AWS_REGION", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "SQS_ACCESS_KEY_ID", "SQS_SECRET_ACCESS_KEY", "SQS_PUBLIC_QUEUE_URL"},
}

// compatSchema is the compat object of a kv or queue config. The dashboard
// shows it as its own section, not in the generated form.
func compatSchema(kind domain.ResourceKind) map[string]any {
	props := x{
		"enabled": x{"type": "boolean", "title": "On", "default": false, "description": "Clients of the environment may connect with the connection string. Off: open connections close."},
		"public":  x{"type": "boolean", "title": "Reachable from outside", "default": false, "description": "Also over TLS from the internet, with a key."},
		"addresses": x{"type": "array", "title": "Allowed addresses", "maxItems": 100, "items": x{"type": "string", "maxLength": 64},
			"description": "The only addresses let in from outside: 203.0.113.7 or 203.0.113.0/24. Empty: any address with a key."},
	}
	about := "Lets Redis clients use this store."
	if kind == domain.KindQueue {
		about = "Lets SQS clients (AWS SDKs, Celery) use this queue."
		props["fifo"] = x{"type": "boolean", "title": "FIFO", "default": false, "description": "Answer as an SQS FIFO queue: the name ends in .fifo and every message needs a MessageGroupId."}
	}
	// deploy, as a bucket's public read (D74): it may expose data or cut clients off, and it waits in the draft with the variables it takes along.
	return x{"x-kild-impact": "deploy", "type": "object", "title": "Connection string", "description": about, "properties": props, "additionalProperties": false, "x-ui": x{"hidden": true}}
}

type compatState struct {
	svc    *compat.Service
	resp   *resp.Server
	sqs    *sqs.Server
	public atomic.Pointer[string] // where the router sends public Redis connections; nil until Start
}

func (c *compatState) publicAddr() string {
	if a := c.public.Load(); a != nil {
		return *a
	}
	return ""
}

// registerCompat wires connection strings onto the queues' data API and key (called by registerQueueResources).
func (s *Server) registerCompat(q *queuesState) {
	c := &compatState{}
	q.compat = c
	log := s.log.With("area", "compat")
	c.svc = compat.New(compat.Options{Store: s.st, Config: s.cfg, Log: log,
		Head: func(ctx context.Context, envID string) (*domain.Document, error) {
			doc, _, err := s.index.state(ctx, envID)
			return doc, err
		},
		EnvOf:   s.index.env,
		Envs:    s.index.envIDs,
		Project: q.svc.ProjectOf,
		EnvKey: func(envID string) (dataapi.Key, bool) {
			if len(q.root.Secret) == 0 {
				return dataapi.Key{}, false
			}
			return dataapi.EnvKey(q.root, envID), true
		},
		Expose:  s.compatExpose,
		Changed: s.compatChanged,
		Serve: map[domain.ResourceKind]func(net.Listener, string){
			domain.KindKV:    func(ln net.Listener, envID string) { c.resp.ServePrivate(ln, envID) },
			domain.KindQueue: func(ln net.Listener, envID string) { c.sqs.ServePrivate(ln, envID) },
		},
		Line: func(resID string, l compat.Line) {
			s.collectedLine(map[string]string{telemetry.LabelResource: resID}, telemetry.Line{Time: l.At, Stream: "http", Level: map[bool]string{true: "info", false: "warn"}[l.Result == compat.ResultOK], Text: l.Text(),
				Attrs: map[string]string{"gate": l.Gate, "command": l.Op, "key": l.Key, "result": l.Result, "count": fmt.Sprint(l.Count), "bytesIn": fmt.Sprint(l.In), "bytesOut": fmt.Sprint(l.Out),
					"durationMs": fmt.Sprintf("%.1f", float64(l.Took.Microseconds())/1000), "client": l.Client}})
		},
		Kept: func(ctx context.Context, kind domain.ResourceKind, resID string) bool {
			var err error
			if kind == domain.KindQueue {
				_, err = q.svc.Record(ctx, resID)
			} else {
				_, err = q.kv.Record(ctx, resID)
			}
			return !errors.Is(err, store.ErrNotFound)
		},
		Revised: func(ctx context.Context, envID string) {
			doc, _, err := s.index.state(ctx, envID)
			if err != nil || s.deploy == nil {
				return
			}
			for _, r := range doc.Resources {
				if r != nil && r.Kind == domain.KindKV {
					s.deploy.ResyncRoutes() // a public address may have come or gone; no deployment does it
					return
				}
			}
		},
	})
	c.resp = resp.New(c.svc, q.kv, s.cfg, log, s.version, q.data.Allow)
	c.sqs = sqs.New(sqs.Options{Compat: c.svc, Queues: q.svc, Config: s.cfg, Log: log, Allow: q.data.Allow, Client: s.clientIP, Endpoint: s.sqsEndpoint})
	s.mux.Handle(sqsPath, c.sqs)
	s.mux.Handle(sqsPath+"/", c.sqs)
	deploy.CompatRoutes = s.compatRoutes
	deploy.CompatBroken = s.compatBroken
	s.registerCompatAPI()
}

// startCompat loads the keys, before deployments resolve their variables (called by startQueueResources).
func (s *Server) startCompat(ctx context.Context) {
	c := s.qr.compat
	if err := c.svc.Load(ctx); err != nil {
		s.log.Error("connection string keys: no client can sign in until they load; Kild tries again", "err", err)
	}
	addr, stop, err := c.resp.Public()
	if err != nil {
		s.log.Error("connection strings from outside: cannot listen on the loopback address, so public Redis addresses do not work", "err", err)
	} else {
		c.public.Store(&addr)
		if s.deploy != nil {
			s.deploy.ResyncRoutes() // the first tables may have been made without it
		}
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		c.svc.Run(ctx)
		if stop != nil {
			stop()
		}
	}()
}

// compatExpose publishes an environment's private names on its network and answers the gateway address to listen on.
func (s *Server) compatExpose(ctx context.Context, envID string, services []compat.NodeService) (string, error) {
	if s.deploy == nil {
		return "", errors.New("deployments are not available on this server")
	}
	e, err := s.st.GetEnvironment(ctx, envID)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil // deleted with its network
	}
	if err != nil {
		return "", err
	}
	doc, _, err := s.index.state(ctx, envID)
	if err != nil {
		return "", err
	}
	id, _, err := s.deploy.Binding(ctx, e, doc, nil, deploy.KindNetwork)
	if err != nil {
		return "", err
	}
	if id == "" {
		if len(services) == 0 {
			return "", nil
		}
		return "", errors.New("the environment has no network component. Add net/bridge in Settings › Components")
	}
	cl, err := s.deploy.Components().Network(id)
	if err != nil {
		return "", err
	}
	req := &networkv1.SetServicesRequest{NetworkId: envID}
	for _, x := range services {
		req.Services = append(req.Services, &networkv1.NodeService{Aliases: x.Aliases, Port: uint32(x.Port), TargetPort: uint32(x.TargetPort)}) //nolint:gosec // ports
	}
	res, err := cl.SetServices(ctx, connect.NewRequest(req))
	if connect.CodeOf(err) == connect.CodeNotFound && len(services) > 0 { // nothing was deployed here yet
		if _, err := cl.EnsureNetwork(ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{Id: e.ID, ProjectId: e.ProjectID, EnvironmentId: e.ID, Ipv4: true}})); err != nil {
			return "", err
		}
		res, err = cl.SetServices(ctx, connect.NewRequest(req))
	}
	switch connect.CodeOf(err) {
	case connect.CodeUnimplemented:
		if len(services) == 0 {
			return "", nil
		}
		return "", fmt.Errorf("the network component %s cannot carry connection strings (net/bridge can). Use net/bridge for this environment, or update the component", id)
	case connect.CodeNotFound:
		if len(services) == 0 {
			return "", nil
		}
	}
	if err != nil {
		return "", err
	}
	return res.Msg.GetGatewayIpv4(), nil
}

// ---- addresses and variables ----

func (s *Server) sqsEndpoint() string { return s.publicURL() + sqsPath }

// kvPublicHost is a store's name from outside; "" without a base for
// generated names. It always holds the store's own code: a project may set the
// template, and must not get the name of another project's site with it.
func (s *Server) kvPublicHost(r *compat.Resource, host string) string {
	base := strings.ToLower(strings.Trim(strings.TrimSpace(config.UIDomainsBase.Get(s.cfg, r.Chain())), "."))
	if base == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("kild.compat.host/" + r.ID))
	id := strings.ToLower(base32.StdEncoding.EncodeToString(sum[:5]))
	label := strings.ToLower(compat.SetPublicHost.Get(s.cfg, r.Chain()))
	if !strings.Contains(label, "{id}") {
		label += "-{id}"
	}
	label = strings.ReplaceAll(label, "{id}", id)
	if over := len(strings.ReplaceAll(label, "{name}", host)) - 63; over > 0 { // one DNS label
		host = strings.TrimRight(host[:max(len(host)-over, 1)], "-")
	}
	return strings.ReplaceAll(label, "{name}", host) + "." + base
}

// compatValues are the values of a connection string signed in with secret. It reads memory only.
func (s *Server) compatValues(r *compat.Resource, host, keyID, secret string) map[string]string {
	if r.Kind == domain.KindQueue {
		ep := "http://" + compat.QueueAlias + ".internal"
		out := map[string]string{"SQS_QUEUE_URL": compat.QueueURL(ep, r), "AWS_ENDPOINT_URL_SQS": ep, "AWS_REGION": compat.SetRegion.Get(s.cfg, r.Chain()),
			"AWS_ACCESS_KEY_ID": keyID, "AWS_SECRET_ACCESS_KEY": secret, "SQS_ACCESS_KEY_ID": keyID, "SQS_SECRET_ACCESS_KEY": secret}
		if r.Config.Public && s.publicURL() != "" {
			out["SQS_PUBLIC_QUEUE_URL"] = compat.QueueURL(s.sqsEndpoint(), r)
		}
		return out
	}
	h := compat.Alias(host) + ".internal"
	out := map[string]string{"REDIS_URL": compat.RedisURL(h, compat.RedisPort, false, secret), "REDIS_HOST": h, "REDIS_PORT": fmt.Sprint(compat.RedisPort), "REDIS_PASSWORD": secret}
	if pub := s.kvPublicHost(r, host); r.Config.Public && pub != "" {
		out["REDIS_PUBLIC_URL"] = compat.RedisURL(pub, compat.SetPublicPort.Get(s.cfg, config.Instance), true, secret)
	}
	return out
}

// compatVars are the platform values a connection string adds to a store or queue.
func (s *Server) compatVars(p vars.Platform) map[string]string {
	if s.qr == nil || s.qr.compat == nil {
		return nil
	}
	c := compat.ConfigOf(p.Resource)
	r := &compat.Resource{ID: p.ResourceID, Env: p.Env.ID, Project: p.Project.ID, Name: p.Resource.Name, Kind: p.Resource.Kind, Config: c}
	if !c.Enabled || s.qr.compat.svc.Forbidden(r.Kind, r.Chain()) != "" {
		return nil
	}
	k := s.qr.compat.svc.Primary(r.Kind, r.Project, r.Env, r.ID)
	if k == nil {
		return nil
	}
	return s.compatValues(r, p.Host, k.ID, k.Plain())
}

// compatBroken says why a value of a connection string that is on is empty all
// the same ("" when it is off, so empty is right): a deployment must not
// replace a working service with one that has no REDIS_URL.
func (s *Server) compatBroken(projectID, envID, id string, r *domain.Resource) string {
	res := &compat.Resource{ID: id, Env: envID, Project: projectID, Kind: r.Kind, Config: compat.ConfigOf(r)}
	if s.qr == nil || s.qr.compat == nil || !res.Config.Enabled || s.qr.compat.svc.Forbidden(r.Kind, res.Chain()) != "" || s.qr.compat.svc.Primary(r.Kind, projectID, envID, id) != nil {
		return ""
	}
	return "the key of " + r.Name + "'s connection string cannot be read now. Retry in a moment; if it stays, rotate the key in the Settings of " + r.Name + ", under Connection string (Kild's log says why)"
}

// compatRoutes adds the public addresses of key-value stores to the routers' tables (deploy.CompatRoutes).
func (s *Server) compatRoutes(ctx context.Context, tables map[string]*ingressv1.RouteSnapshot, meta map[string]deploy.RouteMeta) {
	if s.qr == nil || s.qr.compat == nil || s.qr.compat.publicAddr() == "" {
		return
	}
	for _, envID := range s.index.envIDs(ctx) {
		doc, _, err := s.index.state(ctx, envID)
		if err != nil {
			continue
		}
		var hosts map[string]string
		for id, r := range doc.Resources {
			if r == nil || r.Kind != domain.KindKV {
				continue
			}
			c := compat.ConfigOf(r)
			if !c.Enabled || !c.Public {
				continue
			}
			pid, err := s.qr.svc.ProjectOf(ctx, envID)
			if err != nil {
				continue
			}
			res := &compat.Resource{ID: id, Env: envID, Project: pid, Name: r.Name, Kind: r.Kind, Config: c}
			if s.qr.compat.svc.Forbidden(r.Kind, res.Chain()) != "" {
				continue
			}
			rid, err := s.deploy.RouterFor(ctx, pid, envID, doc, r)
			t := tables[rid]
			if err != nil || t == nil {
				continue // the router is gone or off
			}
			if hosts == nil {
				hosts = domain.EffectiveHostnames(doc)
			}
			host := s.kvPublicHost(res, hosts[id])
			if host == "" {
				continue
			}
			meta[id] = deploy.RouteMeta{ProjectID: pid, EnvironmentID: envID, ResourceID: id, Name: r.Name} // for routes.status
			t.L4Routes = append(t.L4Routes, &ingressv1.L4Route{Id: "compat:" + id, Protocol: "tcp", ServerName: host, TlsTerminate: true, ProxyProtocol: true, ResourceId: id,
				Endpoints: []*ingressv1.Endpoint{{Address: s.qr.compat.publicAddr(), State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1}}})
		}
	}
}

// ---- staging ----

// prepareCompat checks a staged config.compat and answers the patches that go
// with it: turning a connection string off takes the variables that read it
// from the services, in the same draft, so the diff shows them. Turning it on
// again before the draft was applied puts them back as base (the revision the
// draft began at; nil for a new resource) has them. It runs inside the
// staging transaction, like preparePorts.
func (s *Server) prepareCompat(ctx context.Context, e *domain.Environment, base, draft *domain.Document, id string, kind domain.ResourceKind, cfg map[string]any) ([]domain.Patch, error) {
	raw, ok := cfg["compat"]
	if !ok || kind != domain.KindKV && kind != domain.KindQueue {
		return nil, nil
	}
	cur := compat.ConfigOf(draft.Resources[id])
	var next compat.Config
	if set, _ := raw.(map[string]any); set != nil { // a merge patch: null and absent keys as in RFC 7386
		m := map[string]any{}
		if err := remarshal(cur, &m); err != nil {
			return nil, err
		}
		for k, v := range set {
			if m[k] = v; v == nil {
				delete(m, k)
			}
		}
		if err := remarshal(m, &next); err != nil {
			return nil, fmt.Errorf("%w: config.compat: %v", store.ErrInvalid, err)
		}
	}
	for _, a := range next.Addresses {
		if _, err := compat.ParseAddress(a); err != nil {
			return nil, problem(http.StatusUnprocessableEntity, "bad_address", "Not an address", err.Error()+". Use the address clients connect from, like 203.0.113.7.")
		}
	}
	res := &compat.Resource{ID: id, Env: e.ID, Project: e.ProjectID, Kind: kind, Config: next}
	if next.Enabled && !cur.Enabled {
		if why := s.qr.compat.svc.Forbidden(kind, res.Chain()); why != "" {
			return nil, problem(http.StatusConflict, "compat_off", "Connection strings are turned off", why+".")
		}
		if err := s.checkCompatNetwork(ctx, e, draft); err != nil {
			return nil, err
		}
	}
	if next.Enabled && next.Public && (!cur.Enabled || !cur.Public) {
		if err := s.checkCompatPublic(ctx, e, draft, res); err != nil {
			return nil, err
		}
	}
	if next.FIFO && !cur.FIFO && draft.Resources[id] != nil {
		if err := s.checkCompatFIFO(ctx, id); err != nil {
			return nil, err
		}
	}
	had, has := compatNamesOf(kind, cur), compatNamesOf(kind, next)
	if len(had) > len(has) {
		return dropRefs(draft, id, without(had, has)), nil
	}
	if base == nil || base.Resources[id] == nil {
		return nil, nil
	}
	return restoreRefs(base, draft, id, without(has, had)), nil
}

// compatNamesOf are the variables that have a value under a config.
func compatNamesOf(kind domain.ResourceKind, c compat.Config) []string {
	names := compatVarNames[kind]
	switch {
	case !c.Enabled:
		return nil
	case !c.Public:
		return names[:len(names)-1]
	}
	return names
}

func without(list, drop []string) []string {
	return slices.DeleteFunc(slices.Clone(list), func(n string) bool { return slices.Contains(drop, n) })
}

func (s *Server) checkCompatNetwork(ctx context.Context, e *domain.Environment, draft *domain.Document) error {
	if s.deploy == nil {
		return nil
	}
	id, _, err := s.deploy.Binding(ctx, e, draft, nil, deploy.KindNetwork)
	if err != nil || id == "" {
		return nil //nolint:nilerr // no network yet: the resource's panel says so
	}
	cl, err := s.deploy.Components().Network(id)
	if err != nil {
		return nil //nolint:nilerr // not running: can't tell
	}
	cctx, cancel := context.WithTimeout(ctx, compat.SetNetworkTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	caps, err := cl.GetCapabilities(cctx, connect.NewRequest(&networkv1.GetCapabilitiesRequest{}))
	if err != nil || caps.Msg.GetCapabilities().GetServices() {
		return nil //nolint:nilerr // can't tell
	}
	return problem(http.StatusUnprocessableEntity, "network_no_services", "This network can't carry connection strings",
		"The environment's network component, "+id+", cannot give Kild a private name, so no service would reach the connection string. Use net/bridge for this environment (Settings › Components), or update the component.")
}

func (s *Server) checkCompatPublic(ctx context.Context, e *domain.Environment, draft *domain.Document, res *compat.Resource) error {
	if res.Kind == domain.KindQueue {
		if s.publicURL() == "" {
			return problem(http.StatusUnprocessableEntity, "no_public_url", "Kild has no public address",
				"A queue is reached from outside on Kild's own address, and "+publicURLKey+" is not set. Set it: kild config set "+publicURLKey+" https://kild.example.com")
		}
		return nil
	}
	if s.kvPublicHost(res, "store") == "" {
		return problem(http.StatusUnprocessableEntity, "no_base_domain", "No domain for public names",
			"A store reached from outside gets a name under ui.forms.domains.base, which is empty. Point a wildcard DNS record at this server and set it: kild config set ui.forms.domains.base apps.example.com")
	}
	if s.deploy == nil {
		return nil
	}
	rid, err := s.deploy.RouterFor(ctx, e.ProjectID, e.ID, draft, draft.Resources[res.ID])
	if err != nil {
		return nil //nolint:nilerr // the deployment explains that
	}
	if rid == "" {
		return problem(http.StatusUnprocessableEntity, "no_router", "No router", "A store is reached from outside through the environment's router, and none is set up. Add n/caddy in Settings › Components.")
	}
	c, err := s.deploy.Components().Ingress(rid)
	if err != nil {
		return nil //nolint:nilerr // not running: can't tell
	}
	cctx, cancel := context.WithTimeout(ctx, compat.SetNetworkTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	caps, err := c.GetCapabilities(cctx, connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
	if err != nil || caps.Msg.GetCapabilities().GetL4TlsTerminate() {
		return nil //nolint:nilerr // can't tell
	}
	return problem(http.StatusUnprocessableEntity, "router_no_tls_tcp", "This router can't serve Redis over TLS",
		"The environment's router, "+rid+", cannot share its HTTPS port with TLS TCP connections, so the address would never open. Use n/caddy (Settings › Components › Router), or leave Reachable from outside off.")
}

func (s *Server) checkCompatFIFO(ctx context.Context, id string) error {
	q, err := s.qr.svc.Get(ctx, id)
	if err != nil {
		return nil //nolint:nilerr // not deployed yet or its store is down: can't tell
	}
	ok, err := queues.Ordered(ctx, q)
	if err != nil || ok {
		return nil //nolint:nilerr // can't tell
	}
	return problem(http.StatusUnprocessableEntity, "store_no_ordering", "This queue's store keeps no order",
		"A FIFO queue needs a store with ordering keys, and "+cmp.Or(q.Instance, "builtin")+" has none. Use the built-in store (q/builtin) for this queue, or leave FIFO off.")
}

// checkCompatNames refuses a change after which a service has the private name
// of a connection string (one that was so before is not held against it).
func checkCompatNames(before, after *domain.Document) error {
	service, host, owner := compat.Clash(after)
	if service == "" {
		return nil
	}
	if _, old, _ := compat.Clash(before); old == host {
		return nil
	}
	return problem(http.StatusConflict, "hostname_taken", "That private name is taken",
		fmt.Sprintf("%s.internal is where the connection string of %s answers, and the service %s has the hostname %s too. Give the service another hostname (its Settings › Networking), or turn the connection string off.", host, owner, service, host))
}

// compatReaders finds the variables that read one of a resource's names: resource id → variables.
func compatReaders(doc *domain.Document, id string, names []string) map[string][]string {
	v := vars.NewResolver(doc)
	out := map[string][]string{}
	for sid := range doc.Resources {
		if sid == id {
			continue
		}
		v.Edges(sid, func(from, to string) {
			rid, key, _ := strings.Cut(to, "/")
			_, name, _ := strings.Cut(from, "/")
			if _, own := doc.Resources[sid].Variables[name]; own && rid == id && slices.Contains(names, key) && !slices.Contains(out[sid], name) {
				out[sid] = append(out[sid], name)
			}
		})
	}
	return out
}

func dropRefs(doc *domain.Document, id string, names []string) []domain.Patch {
	readers := compatReaders(doc, id, names)
	var out []domain.Patch
	for _, sid := range slices.Sorted(maps.Keys(readers)) {
		vs := map[string]any{}
		for _, n := range readers[sid] {
			vs[n] = nil
		}
		out = append(out, domain.Patch{ResourceID: sid, Op: domain.PatchUpdate, Value: mustJSON(map[string]any{"variables": vs})})
	}
	return out
}

// compatFollow are the patches that go with a discard: it turned connection
// strings on or off again, as staging that would.
func compatFollow(base, before, after *domain.Document) []domain.Patch {
	var out []domain.Patch
	for _, id := range slices.Sorted(maps.Keys(after.Resources)) {
		a, b := after.Resources[id], before.Resources[id]
		if a == nil || b == nil || compatVarNames[a.Kind] == nil {
			continue
		}
		had, has := compatNamesOf(a.Kind, compat.ConfigOf(b)), compatNamesOf(a.Kind, compat.ConfigOf(a))
		if len(had) > len(has) {
			out = append(out, dropRefs(after, id, without(had, has))...)
		} else if base.Resources[id] != nil {
			out = append(out, restoreRefs(base, after, id, without(has, had))...)
		}
	}
	return out
}

// restoreRefs undoes a dropRefs of the same draft: variables of base that read
// the names and that the draft lost.
func restoreRefs(base, draft *domain.Document, id string, names []string) []domain.Patch {
	readers := compatReaders(base, id, names)
	var out []domain.Patch
	for _, sid := range slices.Sorted(maps.Keys(readers)) {
		if draft.Resources[sid] == nil {
			continue
		}
		vs := map[string]any{}
		for _, n := range readers[sid] {
			if _, kept := draft.Resources[sid].Variables[n]; !kept {
				vs[n] = base.Resources[sid].Variables[n]
			}
		}
		if len(vs) > 0 {
			out = append(out, domain.Patch{ResourceID: sid, Op: domain.PatchUpdate, Value: mustJSON(map[string]any{"variables": vs})})
		}
	}
	return out
}

// compatProblem is why a connection string that is on does not work now ("" when it does).
func (s *Server) compatProblem(r *compat.Resource, host string) string {
	why := []string{s.qr.compat.svc.Problem(r.Env), s.compatOutside(r, host)}
	return strings.Join(slices.DeleteFunc(why, func(p string) bool { return p == "" }), ". Also, ")
}

// compatOutside is the same for the outside address alone.
func (s *Server) compatOutside(r *compat.Resource, host string) string {
	if !r.Config.Public || r.Kind != domain.KindKV {
		return ""
	}
	pub := s.kvPublicHost(r, host)
	switch {
	case s.qr.compat.publicAddr() == "":
		return "Kild could not open its own listener for connections from outside, so the outside address does not work. Restart Kild; its log says why"
	case pub == "":
		return "there is no domain for the outside address. Set one with a wildcard DNS record for this server: kild config set ui.forms.domains.base apps.example.com"
	}
	if s.deploy != nil {
		if errs := s.deploy.RouteErrors(r.ID); len(errs) > 0 {
			return "the outside address does not work: " + errs[0].Message
		}
	}
	if strings.HasSuffix(pub, ".localhost") {
		return "the outside address ends in .localhost, which only this machine knows. For other machines, point a wildcard DNS record at this server and set it: kild config set ui.forms.domains.base apps.example.com"
	}
	return ""
}

// ---- API ----

// CompatVariable is one variable a connection string gives services.
type CompatVariable struct {
	Name   string `json:"name"`
	Value  string `json:"value" doc:"With the key masked; reveal answers the real one."`
	Secret bool   `json:"secret"`
	About  string `json:"about"`
}

// CompatKeyView is one key, without its secret.
type CompatKeyView struct {
	ID         string     `json:"id" doc:"For a queue, the access key id."`
	Name       string     `json:"name"`
	Permission string     `json:"permission" enum:"read,readwrite"`
	Primary    bool       `json:"primary" doc:"The one in the variables."`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty"`
}

// CompatView is the connection string of a key-value store or queue.
type CompatView struct {
	ID            string              `json:"id"`
	Name          string              `json:"name"`
	Kind          domain.ResourceKind `json:"kind" enum:"kv,queue"`
	EnvironmentID string              `json:"environmentId"`
	Enabled       bool                `json:"enabled" doc:"As deployed. Change it in the resource's config, compat.enabled."`
	Public        bool                `json:"public"`
	FIFO          bool                `json:"fifo"`
	Addresses     []string            `json:"addresses" nullable:"false"`
	Setting       string              `json:"setting" doc:"The setting that allows connection strings: kv.compat.enabled or queue.compat.enabled."`
	Blocked       string              `json:"blocked,omitempty" doc:"Why an admin's setting keeps it off, and how to turn it on."`
	Problem       string              `json:"problem,omitempty" doc:"Why it does not work now, and what to do."`
	Variables     []CompatVariable    `json:"variables" nullable:"false" doc:"What services get. Shown also while it is off."`
	Keys          []CompatKeyView     `json:"keys" nullable:"false" doc:"Oldest first."`
	MaxKeys       int                 `json:"maxKeys"`
	Supported     []compat.Supported  `json:"supported" nullable:"false" doc:"The Redis commands or SQS actions it answers."`
}

// CompatTraffic is what came through a connection string.
type CompatTraffic struct {
	Points  []compat.Point   `json:"points" nullable:"false" doc:"Oldest first, one every kv.metrics.interval."`
	Clients int              `json:"clients" doc:"Open Redis connections."`
	Refused []compat.Refused `json:"refused" nullable:"false" doc:"Unsupported commands or actions clients tried, most tried first."`
}

// CompatSecret is a key with everything a client needs to sign in with it.
type CompatSecret struct {
	Key    CompatKeyView     `json:"key"`
	Values map[string]string `json:"values" doc:"The variables with this key's secret: REDIS_URL, or AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY."`
}

// CompatRotation is a changed key and the services it concerns.
type CompatRotation struct {
	Key        CompatKeyView `json:"key" doc:"The primary key now."`
	Old        string        `json:"old,omitempty" doc:"The key before: it works until it is revoked."`
	Connected  []string      `json:"connected" nullable:"false" doc:"Services that read the connection string."`
	Redeployed []string      `json:"redeployed" nullable:"false"`
}

func compatKeyView(k *compat.Key) CompatKeyView {
	return CompatKeyView{ID: k.ID, Name: k.Name, Permission: k.Permission, Primary: k.Primary, CreatedAt: k.CreatedAt, LastUsedAt: k.LastUsedAt}
}

const mask = "••••••••"

// compatRes resolves a store or queue for a connection string operation.
func (s *Server) compatRes(ctx context.Context, act authz.Action, id string) (*domain.Environment, *domain.Project, *compat.Resource, string, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, nil, nil, "", s.fail(err)
	}
	e, pr, head, r, err := s.resource(ctx, p, act, id)
	if err != nil {
		return nil, nil, nil, "", s.fail(err)
	}
	if r.Kind != domain.KindKV && r.Kind != domain.KindQueue {
		return nil, nil, nil, "", problem(http.StatusNotFound, "no_connection_string", "No connection string", fmt.Sprintf("%s is a %s. Key-value stores and queues have connection strings.", r.Name, r.Kind))
	}
	return e, pr, &compat.Resource{ID: id, Env: e.ID, Project: pr.ID, Name: r.Name, Kind: r.Kind, Config: compat.ConfigOf(r)}, domain.EffectiveHostnames(head.Document)[id], nil
}

func (s *Server) compatFail(err error) error {
	switch {
	case errors.Is(err, compat.ErrNoKey):
		return problem(http.StatusNotFound, "no_such_key", "No such key", err.Error()+".")
	case errors.Is(err, compat.ErrTooManyKeys):
		return problem(http.StatusConflict, "too_many_keys", "Too many keys", err.Error()+".")
	}
	return s.fail(err)
}

func (s *Server) compatAudit(ctx context.Context, tx store.Ops, pr *domain.Project, r *compat.Resource, action string, meta map[string]any) error {
	return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "compat." + action, TargetKind: string(r.Kind), TargetID: r.ID, TargetName: r.Name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Meta: meta})
}

// compatChanged tells open dashboards that a resource's keys changed.
func (s *Server) compatChanged(ctx context.Context, r *compat.Resource) {
	s.bus.PublishEphemeral(store.NewEvent(ctx, domain.TopicEnv(r.Env), "compat.updated", r.ID, map[string]any{"id": r.ID}))
}

// compatRedeploy names the services that read the connection string, and redeploys them.
func (s *Server) compatRedeploy(ctx context.Context, e *domain.Environment, r *compat.Resource, redeploy bool, why string) (connected, redeployed []string, err error) {
	connected, redeployed = []string{}, []string{}
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		connected, redeployed = []string{}, []string{}
		rev, err := tx.GetRevision(ctx, e.ID, 0)
		if err != nil {
			return err
		}
		readers := compatReaders(rev.Document, r.ID, compatVarNames[r.Kind])
		for _, sid := range slices.Sorted(maps.Keys(readers)) {
			sr := rev.Document.Resources[sid]
			if !deployable(sr.Kind) {
				continue
			}
			connected = append(connected, sr.Name)
			if !redeploy {
				continue
			}
			if _, err := s.createDeployment(ctx, tx, e, rev.Number, rev.Document, sid, why); err != nil {
				return err
			}
			redeployed = append(redeployed, sr.Name)
		}
		return nil
	})
	return connected, redeployed, err
}

func (s *Server) registerCompatAPI() {
	tags := []string{"Connection strings"}
	type compatIDIn struct {
		ID string `path:"id" doc:"The key-value store's or queue's resource id."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-compat", Method: http.MethodGet, Path: "/v1/compat/{id}", Tags: tags,
		Summary: "The connection string of a key-value store or queue",
		Description: "Redis clients use a key-value store, SQS clients a queue. Whether it is on, the variables services get (secrets masked), the keys and the supported commands or actions. " +
			"Turn it on by staging the resource's config: {\"compat\": {\"enabled\": true}}. Live: compat.updated on env.<id> when its keys change."},
		func(ctx context.Context, in *compatIDIn) (*struct{ Body CompatView }, error) {
			_, _, r, host, err := s.compatRes(ctx, authz.Read, in.ID)
			if err != nil {
				return nil, err
			}
			svc := s.qr.compat.svc
			v := CompatView{ID: r.ID, Name: r.Name, Kind: r.Kind, EnvironmentID: r.Env, Enabled: r.Config.Enabled, Public: r.Config.Public, FIFO: r.Config.FIFO, Addresses: append([]string{}, r.Config.Addresses...),
				Setting: compat.Switch(r.Kind).Key, Blocked: svc.Forbidden(r.Kind, r.Chain()), Variables: []CompatVariable{}, Keys: []CompatKeyView{}, MaxKeys: compat.SetMaxKeys.Get(s.cfg, r.Chain()), Supported: resp.Commands()}
			if r.Kind == domain.KindQueue {
				v.Supported = sqs.Actions()
			}
			if r.Config.Enabled {
				v.Problem = s.compatProblem(r, host)
			}
			keyID := mask
			for _, k := range svc.Keys(r.ID) {
				v.Keys = append(v.Keys, compatKeyView(k))
				if k.Primary {
					keyID = k.ID
				}
			}
			values := s.compatValues(r, host, keyID, "KEY")
			for _, d := range vars.PlatformDefs {
				if val := values[d.Name]; val != "" && d.Kind == r.Kind {
					if d.Secret {
						val = strings.Replace(val, "KEY", mask, 1)
					}
					v.Variables = append(v.Variables, CompatVariable{Name: d.Name, Value: val, Secret: d.Secret, About: d.Description})
				}
			}
			return &struct{ Body CompatView }{v}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-compat-traffic", Method: http.MethodGet, Path: "/v1/compat/{id}/traffic", Tags: tags,
		Summary: "Traffic through a connection string", Description: "Commands or requests a second, apart from the data API's, open connections, and the unsupported commands or actions clients tried. Kept in memory: compat.metrics.points samples."},
		func(ctx context.Context, in *compatIDIn) (*struct{ Body CompatTraffic }, error) {
			_, _, r, _, err := s.compatRes(ctx, authz.Read, in.ID)
			if err != nil {
				return nil, err
			}
			var out CompatTraffic
			out.Points, out.Clients, out.Refused = s.qr.compat.svc.Traffic(r.ID)
			return &struct{ Body CompatTraffic }{out}, nil
		})

	type compatRevealIn struct {
		ID   string `path:"id"`
		Body struct {
			Key string `json:"key,omitempty" doc:"A key's id; empty: the primary one."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "reveal-compat", Method: http.MethodPost, Path: "/v1/compat/{id}/reveal", Tags: tags,
		Summary: "Read a connection string with its key", Description: "For a client outside Kild. Services connected on the canvas get it as variables. Needs manage permission; audited."},
		func(ctx context.Context, in *compatRevealIn) (*struct{ Body CompatSecret }, error) {
			_, pr, r, host, err := s.compatRes(ctx, authz.Manage, in.ID)
			if err != nil {
				return nil, err
			}
			if !r.Config.Enabled {
				return nil, problem(http.StatusConflict, "compat_not_on", "The connection string is off", "Turn it on in the Settings of "+r.Name+", under Connection string, and deploy the change: its first key is made then.")
			}
			var key *compat.Key
			for _, k := range s.qr.compat.svc.Keys(r.ID) {
				if k.ID == in.Body.Key || in.Body.Key == "" && k.Primary {
					key = k
				}
			}
			if key == nil && in.Body.Key == "" { // turned on a moment ago: not stored yet
				key = s.qr.compat.svc.Primary(r.Kind, r.Project, r.Env, r.ID)
			}
			if key == nil {
				return nil, problem(http.StatusNotFound, "no_such_key", "No such key", "It may have been revoked. List the keys again.")
			}
			if key.Plain() == "" {
				return nil, problem(http.StatusConflict, "key_unreadable", "This key can't be read", "It was sealed with another master key (was the server restored without its key?). Rotate it, then redeploy the connected services.")
			}
			if err := s.compatAudit(ctx, s.st, pr, r, "revealed", map[string]any{"key": key.ID}); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body CompatSecret }{CompatSecret{compatKeyView(key), s.compatValues(r, host, key.ID, key.Plain())}}, nil
		})

	type compatKeyIn struct {
		ID   string `path:"id"`
		Body struct {
			Name       string `json:"name,omitempty" maxLength:"100" doc:"Who or what uses it."`
			Permission string `json:"permission,omitempty" enum:"read,readwrite" default:"readwrite" doc:"A queue's keys always have readwrite."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-compat-key", Method: http.MethodPost, Path: "/v1/compat/{id}/keys", Tags: tags, DefaultStatus: http.StatusCreated,
		Summary: "Make another key", Description: "It works beside the others, at once. Needs manage permission; audited. At most compat.keys.max per resource."},
		func(ctx context.Context, in *compatKeyIn) (*struct{ Body CompatSecret }, error) {
			_, pr, r, host, err := s.compatRes(ctx, authz.Manage, in.ID)
			if err != nil {
				return nil, err
			}
			perm := cmp.Or(in.Body.Permission, compat.PermReadWrite)
			if r.Kind == domain.KindQueue && perm != compat.PermReadWrite {
				return nil, problem(http.StatusUnprocessableEntity, "queue_key_permission", "A queue key can't be read-only", "Receiving a message changes the queue, so its keys always read and write. Leave the permission out.")
			}
			k, err := s.qr.compat.svc.NewKey(ctx, r, in.Body.Name, perm, principalFrom(ctx).UserID())
			if err != nil {
				return nil, s.compatFail(err)
			}
			if err := s.compatAudit(ctx, s.st, pr, r, "key_created", map[string]any{"key": k.ID, "name": k.Name, "permission": k.Permission}); err != nil {
				return nil, s.fail(err)
			}
			s.compatChanged(ctx, r)
			return &struct{ Body CompatSecret }{CompatSecret{compatKeyView(k), s.compatValues(r, host, k.ID, k.Plain())}}, nil
		})

	type compatRotateIn struct {
		ID   string `path:"id"`
		Body struct {
			Redeploy bool `json:"redeploy,omitempty" doc:"Redeploy the services that read the connection string, so they use the new key."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "rotate-compat-key", Method: http.MethodPost, Path: "/v1/compat/{id}/rotate", Tags: tags,
		Summary: "Rotate the primary key", Description: "Makes a new primary key: the one in the variables. The old one works until you revoke it, so nothing breaks before the services are redeployed. Needs manage permission; audited."},
		func(ctx context.Context, in *compatRotateIn) (*struct{ Body CompatRotation }, error) {
			e, pr, r, _, err := s.compatRes(ctx, authz.Manage, in.ID)
			if err != nil {
				return nil, err
			}
			k, old, err := s.qr.compat.svc.Rotate(ctx, r, principalFrom(ctx).UserID())
			if err != nil {
				return nil, s.compatFail(err)
			}
			s.compatChanged(ctx, r)
			if err := s.compatAudit(ctx, s.st, pr, r, "key_rotated", map[string]any{"key": k.ID, "old": old, "redeploy": in.Body.Redeploy}); err != nil { // before the redeploy, which may fail
				return nil, s.fail(err)
			}
			out := CompatRotation{Key: compatKeyView(k), Old: old}
			if out.Connected, out.Redeployed, err = s.compatRedeploy(ctx, e, r, in.Body.Redeploy, r.Name+" got a new connection string key: redeploy"); err != nil {
				return nil, s.fail(fmt.Errorf("the key was rotated, but redeploying the services failed: %w", err))
			}
			return &struct{ Body CompatRotation }{out}, nil
		})

	type compatRevokeIn struct {
		ID       string `path:"id"`
		Key      string `path:"key"`
		Confirm  bool   `query:"confirm" doc:"Needed always: clients signed in with the key are disconnected at once."`
		Redeploy bool   `query:"redeploy" doc:"When it is the primary key: redeploy the services that read the connection string, so they use the new primary."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "revoke-compat-key", Method: http.MethodDelete, Path: "/v1/compat/{id}/keys/{key}", Tags: tags,
		Summary: "Revoke a key", Description: "It stops working at once, and connections signed in with it close. Revoking the primary key makes another one primary. Needs manage permission; audited."},
		func(ctx context.Context, in *compatRevokeIn) (*struct{ Body CompatRotation }, error) {
			e, pr, r, _, err := s.compatRes(ctx, authz.Manage, in.ID)
			if err != nil {
				return nil, err
			}
			if !in.Confirm {
				return nil, confirmRequired("Revoking a key (clients that use it are disconnected at once)", "?confirm=true")
			}
			gone, primary, err := s.qr.compat.svc.Revoke(ctx, r, in.Key, principalFrom(ctx).UserID())
			if err != nil {
				return nil, s.compatFail(err)
			}
			s.compatChanged(ctx, r)
			if err := s.compatAudit(ctx, s.st, pr, r, "key_revoked", map[string]any{"key": gone.ID, "name": gone.Name, "redeploy": in.Redeploy}); err != nil {
				return nil, s.fail(err)
			}
			out := CompatRotation{Connected: []string{}, Redeployed: []string{}}
			if primary != nil {
				out.Key = compatKeyView(primary)
				if out.Connected, out.Redeployed, err = s.compatRedeploy(ctx, e, r, in.Redeploy, r.Name+"'s connection string key was revoked: redeploy"); err != nil {
					return nil, s.fail(fmt.Errorf("the key was revoked, but redeploying the services failed: %w", err))
				}
			} else if k := s.qr.compat.svc.Primary(r.Kind, r.Project, r.Env, r.ID); k != nil {
				out.Key = compatKeyView(k)
			}
			return &struct{ Body CompatRotation }{out}, nil
		})
}
