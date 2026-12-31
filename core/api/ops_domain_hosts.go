package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/dns"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/tcphttp"
)

// Web domain hosts are the instance's (D153): a host goes to one service.
// Staging refuses a new host (generated, custom or tunnel) that another
// resource of the draft or another environment's head already has, and
// applying checks again inside the write transaction, which every SQL engine
// runs one at a time (BeginWrite), so two drafts racing for one name can't
// both win: the first applied keeps it. GET /v1/domains/available asks the
// same question before staging, and also counts sandbox ports and Kild's own
// names, and says which publisher's wildcard already covers the host.

// covers is the name of the owner's that a wildcard would take in, "" when it is the host itself. old: only an
// older version of the owner's has it, which runs since a rollback (addOlder).
type hostOwner struct {
	env, id, name, covers string
	old                   bool
}

// clash says why a host can't go to a service: whose it is, in ownerWords.
func (o hostOwner) clash(words string) string {
	if o.covers != "" {
		return "covers " + o.covers + ", which belongs to " + words
	}
	return "already belongs to " + words + ", and a domain goes to one place only"
}

// hostKey is a host as hosts are compared: as DNS has it, so that no other spelling
// (capitals, full-width letters, a trailing dot) gets a name that somebody has.
// What is no name there is compared as it is written.
func hostKey(h string) string { return cmp.Or(dns.Canon(h), deploy.CanonHost(h)) }

// hostsOf lists the web domain hosts a document gives out, as compared (hostKey), by owner.
func hostsOf(doc *domain.Document, env string, add func(string, hostOwner)) {
	if doc == nil {
		return
	}
	for rid, r := range doc.Resources {
		if r == nil {
			continue
		}
		list, _ := specOf(r).Config["domains"].([]any)
		for _, raw := range list {
			m, _ := raw.(map[string]any)
			kind, _ := m["kind"].(string)
			if h, _ := m["host"].(string); kind != "tcp" && kind != "udp" && h != "" {
				add(hostKey(h), hostOwner{env: env, id: rid, name: r.Name})
			}
		}
	}
}

// hostShapeOK: a DNS name of valid labels, with at least one dot; a custom
// domain may start with *. (a wildcard custom domain).
func hostShapeOK(h string, wildcard bool) bool {
	if wildcard {
		h = strings.TrimPrefix(h, "*.")
	}
	if len(h) > 253 || !strings.Contains(h, ".") {
		return false
	}
	for l := range strings.SplitSeq(h, ".") {
		if !deploy.ValidLabel(l) {
			return false
		}
	}
	return true
}

// ownerWords names who has a host or a port, without naming another project's services.
func ownerWords(o hostOwner, e *domain.Environment, envs map[string]*domain.Environment) string {
	if o.old {
		o.old = false
		return ownerWords(o, e, envs) + " (an older version of it runs since a rollback and has it; its settings do not, so deploying it again gives it back)"
	}
	switch oe := envs[o.env]; {
	case o.env == "":
		return o.name
	case o.env == e.ID:
		return "“" + o.name + "” in this environment"
	case oe != nil && oe.ProjectID == e.ProjectID:
		return "“" + o.name + "” in the " + oe.Name + " environment"
	}
	return "a service in another project on this server"
}

// otherHosts adds the hosts that no document gives out, so no domain takes one.
// Of a TCP address (D324): its service would be sent the sign-ins of the address's
// clients. A server's own, by which people reach the ports it carries (D436):
// they would be the service's. And the dashboard's: the service would be sent the
// session cookie of everybody who signs in there, also by a wildcard that covers the
// name (unless Kild has a route of its own for it, which goes first).
func (s *Server) otherHosts(ctx context.Context, ops store.Ops, used map[string]hostOwner) error {
	list, err := tcphttp.HostOwners(ctx, ops)
	if err != nil {
		return err
	}
	for h, a := range list {
		used[hostKey(h)] = hostOwner{env: a.EnvironmentID, id: tcphttp.RoutePrefix + a.ID, name: "TCP address " + a.ID}
	}
	names, err := s.routers.names(ctx)
	if err != nil {
		return err
	}
	for h, node := range names {
		used[h] = hostOwner{name: "the server " + node + " (people reach the ports it carries by that name; an admin can give it another: kild nodes set " + node + " --port-name <host>)"}
	}
	routed := map[string]bool{}
	if s.deploy != nil {
		for _, h := range s.deploy.SelfHosts() {
			k := hostKey(h.Host)
			routed[k], used[k] = true, hostOwner{name: "Kild's own dashboard (net.publish.kild.hosts)"}
		}
	}
	if own := s.dashboardHost(); own != "" && !routed[own] {
		o := hostOwner{name: "Kild's own dashboard (its address, server.public_url: a service there would be sent people's sign-ins; an admin can move the dashboard: kild config set server.public_url https://<another name>)"}
		used[own] = o
		o.covers = own
		for _, up, ok := strings.Cut(own, "."); ok; _, up, ok = strings.Cut(up, ".") { // to some routers (nginx, Envoy) a star is several levels
			if _, has := used["*."+up]; !has {
				used["*."+up] = o
			}
		}
	}
	return nil
}

// addOlder adds to used what services have that run an older version since a rollback, by of (hostsOf or portsOf):
// that leaves the settings alone, so no head says it. Of environment own it leaves out what skip says.
func addOlder[K comparable](ctx context.Context, ops store.Ops, used map[K]hostOwner, own string, skip func(K, hostOwner) bool, of func(*domain.Document, string, func(K, hostOwner))) error {
	for page := (store.Page{Limit: 500}); ; {
		list, err := ops.ListDeployments(ctx, store.DeploymentFilter{Rollbacks: true, Unfinished: true}, page)
		if err != nil {
			return err
		}
		for _, d := range list.Items {
			of(&domain.Document{Resources: map[string]*domain.Resource{d.ResourceID: deploy.ReadSnapshot(d).Resource}}, d.EnvironmentID, func(k K, o hostOwner) {
				if _, has := used[k]; !has && (o.env != own || !skip(k, o)) {
					o.old = true
					used[k] = o
				}
			})
		}
		if list.Next == "" {
			return nil
		}
		page.After = list.Next
	}
}

// atApply is what addOlder leaves out of the environment that is staged in: applying looks at that, since it knows
// which of its services are deployed again.
func atApply[K comparable](K, hostOwner) bool { return true }

// dashboardHost is the name people open this server's dashboard by, as compared
// (hostKey): "" when server.public_url is not set, or has localhost or an IP address.
func (s *Server) dashboardHost() string {
	h := config.PublicHost(s.cfg)
	if h == "" || net.ParseIP(h) != nil {
		return ""
	}
	return hostKey(h)
}

// usedHosts is every web host of the other environments' heads and rollbacks and
// of doc (this environment's draft or head), and those no document has, but not
// resource id's own.
func (s *Server) usedHosts(ctx context.Context, ops store.Ops, e *domain.Environment, doc *domain.Document, id string) (map[string]hostOwner, map[string]*domain.Environment, error) {
	heads, envs, err := otherHeads(ctx, ops, e.ID)
	if err != nil {
		return nil, nil, err
	}
	used := map[string]hostOwner{}
	for env, h := range heads {
		hostsOf(h.Document, env, func(h string, o hostOwner) { used[h] = o })
	}
	hostsOf(doc, e.ID, func(h string, o hostOwner) {
		if o.id != id {
			used[h] = o
		}
	})
	if err := addOlder(ctx, ops, used, e.ID, atApply, hostsOf); err != nil {
		return nil, nil, err
	}
	return used, envs, s.otherHosts(ctx, ops, used)
}

// prepareHosts refuses a domains edit whose new web hosts are malformed or
// already another resource's (in the draft or another environment).
func (s *Server) prepareHosts(ctx context.Context, tx store.Tx, e *domain.Environment, draft *domain.Document, id string, rp *ResourcePatch) error {
	list, ok := rp.Config["domains"].([]any)
	if !ok {
		return nil
	}
	had := map[string]bool{}
	if r := draft.Resources[id]; r != nil {
		hostsOf(&domain.Document{Resources: map[string]*domain.Resource{id: r}}, e.ID, func(h string, _ hostOwner) { had[h] = true })
	}
	var fresh []string
	for _, raw := range list {
		m, _ := raw.(map[string]any)
		kind, _ := m["kind"].(string)
		h, _ := m["host"].(string)
		if h = deploy.CanonHost(h); kind == "tcp" || kind == "udp" || h == "" {
			continue
		}
		m["host"] = h // Shop.Example.com. is stored as shop.example.com
		if had[hostKey(h)] {
			continue
		}
		if !hostShapeOK(h, kind == "custom") {
			return problem(http.StatusUnprocessableEntity, "invalid_domain", "Domain not valid",
				fmt.Sprintf("%q is not a domain name: each label is letters, digits and dashes (not at either end), up to 63 characters, 253 in all, like web.apps.example.com.", h))
		}
		fresh = append(fresh, h)
	}
	if len(fresh) == 0 {
		return nil
	}
	used, envs, err := s.usedHosts(ctx, tx, e, draft, id)
	if err != nil {
		return err
	}
	for _, h := range fresh {
		if o, ok := used[hostKey(h)]; ok {
			return problem(http.StatusConflict, "domain_taken", "Domain in use",
				fmt.Sprintf("%s %s. Pick another name, or remove it there first.", h, o.clash(ownerWords(o, e, envs))))
		}
	}
	return nil
}

// checkHostsAtDeploy refuses applying a document in which a resource has a web host
// that it does not have in prev, the head it replaces, and that another
// environment's head has (it may have taken it after it was staged here), or a
// rollback brought back (addOlder), nobody gets (otherHosts), or another of its
// resources has.
func (s *Server) checkHostsAtDeploy(ctx context.Context, tx store.Ops, e *domain.Environment, prev, doc *domain.Document) error {
	had := map[string]bool{}
	hostsOf(prev, e.ID, func(h string, o hostOwner) { had[o.id+" "+h] = true })
	mine, all := map[string]hostOwner{}, map[string][]hostOwner{}
	hostsOf(doc, e.ID, func(h string, o hostOwner) {
		all[h] = append(all[h], o)
		if !had[o.id+" "+h] {
			mine[h] = o
		}
	})
	var dup, other string
	for h, o := range mine {
		if i := slices.IndexFunc(all[h], func(x hostOwner) bool { return x.id != o.id }); i >= 0 && (dup == "" || h < dup) {
			dup, other = h, all[h][i].name
		}
	}
	if dup != "" {
		return problem(http.StatusConflict, "domain_taken", "Domain in use twice",
			fmt.Sprintf("“%s” and “%s” in %s would both have %s, and a domain goes to one place only. Remove it from one of them (Settings › Networking, or the project file), then apply.", mine[dup].name, other, e.Name, dup))
	}
	if len(mine) == 0 {
		return nil
	}
	heads, envs, err := otherHeads(ctx, tx, e.ID)
	if err != nil {
		return err
	}
	used := map[string]hostOwner{}
	for env, h := range heads {
		hostsOf(h.Document, env, func(h string, o hostOwner) { used[h] = o })
	}
	skip := func(h string, o hostOwner) bool { return had[o.id+" "+h] || mine[h].id == o.id } // it is deployed again without it, or is the one that asks
	if err := addOlder(ctx, tx, used, e.ID, skip, hostsOf); err != nil {
		return err
	}
	if err := s.otherHosts(ctx, tx, used); err != nil {
		return err
	}
	hosts := make([]string, 0, len(mine))
	for h := range mine {
		hosts = append(hosts, h)
	}
	slices.Sort(hosts)
	for _, h := range hosts {
		if o, ok := used[h]; ok {
			return problem(http.StatusConflict, "domain_taken", "Domain in use",
				fmt.Sprintf("“%s” in %s has %s, which %s. Give “%s” another name (Settings › Networking, or the project file), then apply.",
					mine[h].name, e.Name, h, o.clash(ownerWords(o, e, envs)), mine[h].name))
		}
	}
	return nil
}

// checkRollback refuses to deploy an earlier version again whose domains or public
// ports the service does not have any more, and somebody else has by now.
func (s *Server) checkRollback(ctx context.Context, tx store.Ops, to *domain.Deployment) error {
	was := deploy.ReadSnapshot(to).Resource
	if was == nil {
		return nil // Rollback says so
	}
	e, err := tx.GetEnvironment(ctx, to.EnvironmentID)
	if err != nil {
		return err
	}
	head, err := tx.GetRevision(ctx, e.ID, 0)
	if err != nil {
		return err
	}
	doc := cmp.Or(head.Document, &domain.Document{}).Clone() // also without the service: a deleted one runs again after this
	doc.Resources[to.ResourceID] = was
	for _, check := range []func(context.Context, store.Ops, *domain.Environment, *domain.Document, *domain.Document) error{s.checkPortsAtDeploy, s.checkHostsAtDeploy} {
		if err := check(ctx, tx, e, head.Document, doc); err != nil {
			var p *Problem
			if errors.As(err, &p) { // the change it asks for is one of the settings, and these are of the past
				what, _, _ := strings.Cut(p.Detail, " Give “")
				what, _, _ = strings.Cut(what, " Remove it from one of them")
				p.Detail = what + fmt.Sprintf(" “%s” had it in the version you want back, and does not have it in its settings of today. Roll back to a version without it, or free it where it is now.", was.Name)
			}
			return err
		}
	}
	return nil
}

// DomainAvailability is whether a host can be given to a service.
type DomainAvailability struct {
	Host      string `json:"host" doc:"The host as checked: lower case, no trailing dot."`
	Available bool   `json:"available"`
	Code      string `json:"code,omitempty" enum:"invalid,taken" doc:"Why not."`
	Message   string `json:"message,omitempty" doc:"Why it can't be used and what to do instead."`
	// Wildcard: the publisher whose wildcard already answers the host, so it
	// needs no DNS record and is served at once.
	Wildcard *deploy.Publisher `json:"wildcard,omitempty" doc:"The publisher (router, n/cf or n/ts) whose wildcard covers host, one label under its base: no DNS record is needed. Absent: host needs its own DNS record."`
	Note     string            `json:"note,omitempty" doc:"Why a host under a publisher's base is still not covered (the apex, or more than one level deep)."`
}

func (s *Server) registerDomainAvailability() {
	type in struct {
		Host          string `query:"host" required:"true" maxLength:"255" doc:"The domain to check, e.g. web.apps.example.com."`
		EnvironmentID string `query:"environmentId" doc:"The environment the domain is for: its publishers, and your draft there, count."`
		ResourceID    string `query:"resourceId" doc:"The resource the domain is for: its own domains don't count as taken."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "check-domain-available", Method: http.MethodGet, Path: "/v1/domains/available", Tags: []string{"Networking"},
		Summary: "Check whether a domain is free",
		Description: "Whether host can be given to a service: a valid name that no other service (in any environment, or your draft), sandbox port, TCP address, server whose ports people reach by it, or Kild's own name has. " +
			"Staging and applying enforce the same rule (409 domain_taken). wildcard names the publisher whose wildcard already covers host: such a custom domain needs no DNS record."},
		func(ctx context.Context, q *in) (*struct{ Body DomainAvailability }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e := &domain.Environment{}
			chain := config.Instance
			if q.EnvironmentID != "" {
				if e, _, err = s.Authz.Env(ctx, p, authz.Read, q.EnvironmentID); err != nil {
					return nil, s.fail(err)
				}
				chain = s.edge.Chain(ctx, e.ProjectID, e.ID)
			}
			out := DomainAvailability{Host: deploy.CanonHost(q.Host), Available: true}
			if s.deploy != nil {
				if pubs, err := s.deploy.Publishers(ctx, chain); err == nil {
					if c, ok := deploy.WildcardCover(pubs, out.Host); ok {
						out.Wildcard = &c
					} else {
						out.Note = deploy.CoverNote(pubs, out.Host)
					}
				}
			}
			if !hostShapeOK(out.Host, true) {
				out.Available, out.Code = false, "invalid"
				out.Message = "Not a domain name: each label is letters, digits and dashes (not at either end), up to 63 characters, 253 in all, like web.apps.example.com."
				return &struct{ Body DomainAvailability }{out}, nil
			}
			var doc *domain.Document
			if e.ID != "" {
				if cs, err := myDraft(ctx, s.st, p, e.ID); err != nil {
					return nil, s.fail(err)
				} else if cs != nil {
					if doc, _, err = s.st.DraftDocument(ctx, cs.ID); err != nil {
						return nil, s.fail(err)
					}
				} else if head, err := s.st.GetRevision(ctx, e.ID, 0); err == nil {
					doc = head.Document
				}
			}
			used, envs, err := s.usedHosts(ctx, s.st, e, doc, q.ResourceID)
			if err != nil {
				return nil, s.fail(err)
			}
			taken := ""
			if o, ok := used[hostKey(out.Host)]; ok {
				taken = o.clash(ownerWords(o, e, envs))
			} else if s.deploy != nil {
				if tables, err := s.deploy.RouteTables(ctx); err == nil {
				scan:
					for _, t := range tables {
						for _, r := range t.HttpRoutes {
							if strings.HasPrefix(r.ResourceId, "sandbox_") && slices.ContainsFunc(r.Hosts, func(h string) bool { return hostKey(h) == hostKey(out.Host) }) {
								taken = hostOwner{}.clash("a sandbox's exposed port")
								break scan
							}
						}
					}
				}
			}
			if taken != "" {
				out.Available, out.Code = false, "taken"
				out.Message = out.Host + " " + taken + ". Pick another name, or remove it there first."
			}
			return &struct{ Body DomainAvailability }{out}, nil
		})
}
