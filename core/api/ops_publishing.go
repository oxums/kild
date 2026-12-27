package api

// Publishing (D126, core/deploy/publish.go): where Kild makes new generated
// names, and so how they are published: the router (names under
// ui.forms.domains.base), Cloudflare Tunnel (an n/cf with a wildcard: names
// under it, one DNS record and one tunnel rule for all of them) or Tailscale
// (an n/ts: names on the tailnet, each a Tailscale Service). The publisher is
// picked when a name is made (a generated domain's via, a sandbox port's
// via); net.publish.via and net.publish.sandbox_ports are the defaults.
// Settings › Networking › Publishing reads, checks and sets it through these
// operations; the deploy engine routes every host by its suffix, so moving
// a base to Cloudflare needs no document change.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

const evPublishingSet = "publishing.set"

// PublishProblem is something wrong or worth knowing, with the fix.
type PublishProblem struct {
	Code     string `json:"code"`
	Severity string `json:"severity" enum:"error,warning"`
	What     string `json:"what"`
	Why      string `json:"why,omitempty"`
	Fix      string `json:"fix,omitempty"`
	Command  string `json:"command,omitempty" doc:"A command or setting to copy."`
	Host     string `json:"host,omitempty" doc:"The name it is about; empty: the publisher."`
}

// PublisherView is one publisher with what it reports about itself.
type PublisherView struct {
	deploy.Publisher
	Example           string           `json:"example,omitempty" doc:"What a new name looks like: https://web-ab12.<base>."`
	Certificate       string           `json:"certificate,omitempty" enum:"ok,missing,unknown,override," doc:"n/cf: Cloudflare's edge certificate for the wildcard."`
	DNSRecords        int              `json:"dnsRecords,omitempty" doc:"n/cf: DNS records in the zone (Free zones hold 200)."`
	DNSRecordsKild    int              `json:"dnsRecordsKild,omitempty" doc:"n/cf: of those, Kild's."`
	RecordTarget      string           `json:"recordTarget,omitempty" doc:"n/cf: the CNAME target its names point at, <tunnel id>.cfargotunnel.com (empty until the tunnel exists)."`
	WildcardRecord    string           `json:"wildcardRecord,omitempty" enum:"ok,missing,wrong,unknown," doc:"n/cf in DNS-free mode: the * record you made, as Cloudflare shows it (unknown: the token can't read the zone's DNS; problems say why)."`
	CertificatesWeek  int              `json:"certificatesWeek,omitempty" doc:"n/ts: new Tailscale Services (each one certificate) in the last 7 days."`
	CertificateLimit  int              `json:"certificateLimit,omitempty" doc:"n/ts: Let's Encrypt's weekly limit per tailnet, as configured."`
	NextCertificateAt *time.Time       `json:"nextCertificateAt,omitempty" doc:"n/ts: when the next certificate slot frees, at the limit."`
	Tunnel            *PublishTunnel   `json:"tunnel,omitempty" doc:"n/cf running cloudflared: the tunnel leg to Cloudflare's edge, as cloudflared reports it (D168). Absent until it connects."`
	Problems          []PublishProblem `json:"problems"`
	Unreachable       string           `json:"unreachable,omitempty" doc:"Why it could not be asked (stopped, crashed, still starting)."`
}

// PublishTunnel is the tunnel leg between Cloudflare's edge and this host (D168).
type PublishTunnel struct {
	Connections int      `json:"connections" doc:"Registered connections to the edge (4 when healthy)."`
	Locations   []string `json:"locations" doc:"The edge locations they connect to, like fra06."`
	Protocol    string   `json:"protocol,omitempty" doc:"The transport: quic or http2."`
	RTTMs       float64  `json:"rttMs,omitempty" doc:"QUIC's smoothed round trip to the edge in ms, averaged over the connections; absent over HTTP/2."`
	LostPackets int64    `json:"lostPackets" doc:"QUIC packets lost since cloudflared started."`
	MetricsURL  string   `json:"metricsUrl,omitempty" doc:"cloudflared's metrics endpoint on the Kild host: curl it there for every figure."`
}

// PublishStale counts generated domains outside the default publisher's base.
type PublishStale struct {
	Count int      `json:"count" doc:"Generated domains whose host is not under base (they keep working where their DNS points)."`
	Base  string   `json:"base" doc:"The default publisher's base."`
	From  []string `json:"from" doc:"The bases they are on."`
}

// PublishingView is how names are published at a scope.
type PublishingView struct {
	Via          string          `json:"via" doc:"net.publish.via in effect: where Generate makes names by default."`
	SandboxVia   string          `json:"sandboxVia" doc:"Where sandbox ports get names by default (net.publish.sandbox_ports, else net.publish.via)."`
	Publishers   []PublisherView `json:"publishers" doc:"The router first, then every n/cf and n/ts."`
	Stale        *PublishStale   `json:"stale,omitempty" doc:"With environmentId or projectId: generated domains still on another base."`
	ExposureOnly bool            `json:"exposureOnly" doc:"net.publish.exposure_only: tunnel names answer only through the tunnel."`
}

// PublishCheck is one check of a publisher.
type PublishCheck struct {
	ID      string `json:"id"`
	State   string `json:"state" enum:"ok,warn,error,skipped"`
	What    string `json:"what"`
	Why     string `json:"why,omitempty"`
	Fix     string `json:"fix,omitempty"`
	Command string `json:"command,omitempty"`
}

// PublishCreate is a new n/cf or n/ts instance made with the change.
type PublishCreate struct {
	Component string          `json:"component" enum:"n/cf,n/ts"`
	Name      string          `json:"name,omitempty" maxLength:"64" doc:"Default: Cloudflare or Tailscale."`
	Config    json.RawMessage `json:"config" doc:"Its instance config (n/cf: apiToken, zone, wildcard…; n/ts: OAuth client or API key…)."`
}

// PublishExposureEdit changes an exposure's publishing keys.
type PublishExposureEdit struct {
	ID                    string  `json:"id" doc:"The n/cf instance."`
	Wildcard              *string `json:"wildcard,omitempty" maxLength:"253" doc:"*.apps.example.com; empty removes it (names go back to one record each)."`
	ReplaceWildcardRecord *bool   `json:"replaceWildcardRecord,omitempty" doc:"Replace a * record Kild didn't make with the tunnel's. Needs confirm."`
	HaveCertificate       *bool   `json:"haveCertificate,omitempty" doc:"The token can't read certificate packs, and you have a certificate for the wildcard."`
	DNSFree               *bool   `json:"dnsFree,omitempty" doc:"DNS-free mode (D137): you made the * record; Kild never creates, changes or deletes DNS records, and publishes only names one label under the wildcard. Turning it on runs the checks (it needs a wildcard). Records Kild made before stay."`
}

func (s *Server) registerPublishing() {
	tags := []string{"Networking"}

	type getIn struct {
		ChainQuery
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-publishing", Method: http.MethodGet, Path: "/v1/publishing", Tags: tags,
		Summary: "How generated names are published",
		Description: "The publishers (the router, every n/cf and n/ts) with the base each makes names under and what each reports (certificate, DNS records, " +
			"Tailscale certificate budget, problems with their fixes), the defaults in effect at the scope, and with environmentId or projectId how many generated domains " +
			"are still on another base. Generate (a domain {\"kind\":\"generated\",\"via\":\"<id>\"}) and sandbox ports ({\"via\":\"<id>\"}) pick a publisher by its via."},
		func(ctx context.Context, in *getIn) (*struct{ Body PublishingView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.publishingView(ctx, p, in.ChainQuery)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body PublishingView }{v}, nil
		})

	type checkIn struct {
		Body struct {
			Via             string         `json:"via,omitempty" doc:"router or an instance id; empty with create."`
			Create          *PublishCreate `json:"create,omitempty" doc:"Check an instance not made yet."`
			Wildcard        *string        `json:"wildcard,omitempty" doc:"n/cf: check with this wildcard instead of its own."`
			HaveCertificate *bool          `json:"haveCertificate,omitempty"`
			DNSFree         *bool          `json:"dnsFree,omitempty" doc:"n/cf: check as if DNS-free mode were on (or off)."`
		}
	}
	type checkOut struct {
		Body struct {
			OK     bool           `json:"ok" doc:"No check failed."`
			Checks []PublishCheck `json:"checks"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "check-publishing", Method: http.MethodPost, Path: "/v1/publishing/check", Tags: tags,
		Summary: "Check a publisher (admins)",
		Description: "A dry run: changes nothing. n/cf: the token, the zone, tunnel permission, the wildcard's shape, a * record Kild didn't make, records that would shadow it, " +
			"the edge certificate and the zone's record count. n/ts: tailscaled, HTTPS, the host's tags, the API credentials, auto-approval and the certificate budget. " +
			"Takes up to net.publish.check_timeout."},
		func(ctx context.Context, in *checkIn) (*checkOut, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			checks, err := s.publishChecks(ctx, in.Body.Via, in.Body.Create, in.Body.Wildcard, in.Body.HaveCertificate, in.Body.DNSFree)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &checkOut{}
			out.Body.Checks, out.Body.OK = checks, !failed(checks)
			return out, nil
		})

	type putIn struct {
		Body struct {
			Scope      config.Scope         `json:"scope,omitempty" enum:"instance,workspace,project,environment" doc:"Where via and sandboxVia are set. Default instance."`
			ScopeID    string               `json:"scopeId,omitempty"`
			Via        *string              `json:"via,omitempty" doc:"net.publish.via: router, an instance id, or \"new\" for the instance create makes."`
			SandboxVia *string              `json:"sandboxVia,omitempty" doc:"net.publish.sandbox_ports (empty: as via)."`
			Create     *PublishCreate       `json:"create,omitempty"`
			Exposure   *PublishExposureEdit `json:"exposure,omitempty"`
			Confirm    bool                 `json:"confirm,omitempty" doc:"Required with replaceWildcardRecord: true, and to turn dnsFree on for an n/cf that publishes names outside its wildcard (they stop being published)."`
		}
	}
	type putOut struct {
		Body struct {
			Publishing PublishingView `json:"publishing"`
			Checks     []PublishCheck `json:"checks"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-publishing", Method: http.MethodPut, Path: "/v1/publishing", Tags: tags,
		Summary: "Set how generated names are published (admins)",
		Description: "In one call: create an n/cf or n/ts, set an n/cf's wildcard (refused when Cloudflare has no certificate covering a wildcard deeper than the zone, " +
			"unless the token can't read certificates and haveCertificate is set), set net.publish.via and net.publish.sandbox_ports at a scope, and resync the routers. " +
			"Existing names keep working where their DNS points; hosts under a tunnelled base move to the tunnel at once. Audited (publishing.set)."},
		func(ctx context.Context, in *putIn) (*putOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			b := in.Body
			if b.Exposure != nil && b.Exposure.ReplaceWildcardRecord != nil && *b.Exposure.ReplaceWildcardRecord && !b.Confirm {
				return nil, confirmRequired("Replacing the * DNS record Kild didn't make", `"confirm": true`)
			}
			var checks []PublishCheck
			created := ""
			if b.Create != nil {
				if b.Create.Component != "n/cf" && b.Create.Component != "n/ts" {
					return nil, problem(http.StatusUnprocessableEntity, "invalid", "Not a publisher", "create.component is n/cf (Cloudflare Tunnel) or n/ts (Tailscale).")
				}
				if checks, err = s.publishChecks(ctx, "", b.Create, nil, nil, nil); err != nil {
					return nil, s.fail(err)
				}
				if failed(checks) {
					return nil, checksProblem(checks)
				}
				name := strings.TrimSpace(b.Create.Name)
				if name == "" {
					name = map[string]string{"n/cf": "Cloudflare", "n/ts": "Tailscale"}[b.Create.Component]
				}
				snap, err := s.host.Create(ctx, component.CreateRequest{Component: b.Create.Component, Name: name, Config: b.Create.Config})
				if err != nil {
					return nil, s.fail(err)
				}
				created = snap.ID
			}
			if b.Exposure != nil {
				if checks, err = s.editExposure(ctx, b.Exposure, b.Confirm); err != nil {
					return nil, s.fail(err)
				}
			}
			chain := config.Chain{{Scope: config.ScopeInstance}}
			for _, kv := range []struct {
				key string
				v   *string
			}{{deploy.SetPublishVia.Key, b.Via}, {deploy.SetPublishSandbox.Key, b.SandboxVia}} {
				if kv.v == nil {
					continue
				}
				via := strings.TrimSpace(*kv.v)
				if via == "new" {
					via = created
				}
				_, ref, _, err := s.settingTarget(ctx, orScope(b.Scope), kv.key, b.ScopeID)
				if err != nil {
					return nil, s.fail(err)
				}
				if ref.Scope != config.ScopeInstance {
					chain = append(chain, ref)
				}
				if via != "" || kv.key == deploy.SetPublishVia.Key {
					if _, err := s.deploy.PublishTarget(ctx, chain, via); err != nil && created == "" { // a new instance may still be starting
						return nil, s.fail(publishProblem(err))
					}
				}
				if err := s.cfg.Set(ref, kv.key, via, p.User.ID); err != nil {
					return nil, s.fail(err)
				}
				s.publishSetting(ctx, ref, kv.key)
			}
			s.deploy.ResyncRoutes()
			_ = s.audit(ctx, p, evPublishingSet, map[string]any{"scope": orScope(b.Scope), "scopeId": b.ScopeID, "via": b.Via, "sandboxVia": b.SandboxVia,
				"created": created, "exposure": b.Exposure})
			out := &putOut{}
			q := ChainQuery{}
			switch orScope(b.Scope) {
			case config.ScopeWorkspace:
				q.WorkspaceID = b.ScopeID
			case config.ScopeProject:
				q.ProjectID = b.ScopeID
			case config.ScopeEnvironment:
				q.EnvironmentID = b.ScopeID
			}
			if out.Body.Publishing, err = s.publishingView(ctx, p, q); err != nil {
				return nil, s.fail(err)
			}
			out.Body.Checks = checks
			if out.Body.Checks == nil {
				out.Body.Checks = []PublishCheck{}
			}
			return out, nil
		})

	type migrateIn struct {
		Body struct {
			EnvironmentID string `json:"environmentId,omitempty"`
			ProjectID     string `json:"projectId,omitempty" doc:"Every environment of the project."`
			Via           string `json:"via,omitempty" doc:"Move them to this publisher's base. Default: net.publish.via there."`
			DryRun        bool   `json:"dryRun,omitempty" doc:"List the changes; stage nothing."`
		}
	}
	type migrateOut struct {
		Body struct {
			Changes []PublishMove `json:"changes"`
			Staged  []string      `json:"staged" doc:"Environments whose draft got the moves: review and apply them there (protected environments ask for approval as usual)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "migrate-publishing", Method: http.MethodPost, Path: "/v1/publishing/migrate", Tags: tags,
		Summary: "Move generated domains to the publisher's base",
		Description: "Each generated domain whose host is not under the publisher's base gets the same first label under it (web-ab12.kild.localhost → web-ab12.apps.example.com). " +
			"Staged in your draft of each environment, one change per environment, so it is reviewed and applied (or approved) like any change. dryRun lists them only. " +
			"Moving to Cloudflare on the same base needs none of this: those hosts already go through the tunnel."},
		func(ctx context.Context, in *migrateIn) (*migrateOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			envs, err := s.publishEnvs(ctx, p, in.Body.EnvironmentID, in.Body.ProjectID, authz.Stage)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &migrateOut{}
			out.Body.Changes, out.Body.Staged = []PublishMove{}, []string{}
			for _, e := range envs {
				chain := s.edge.Chain(ctx, e.ProjectID, e.ID)
				via := in.Body.Via
				if via == "" {
					via = deploy.DefaultVia(s.cfg, chain, "services")
				}
				pub, err := s.deploy.PublishTarget(ctx, chain, via)
				if err != nil {
					return nil, s.fail(publishProblem(err))
				}
				var moves []PublishMove
				err = s.st.Tx(ctx, func(tx store.Tx) error {
					doc := (*domain.Document)(nil)
					var cs *domain.Changeset
					if !in.Body.DryRun {
						if cs, err = tx.OpenChangeset(ctx, e.ID, p.User.ID); err != nil {
							return err
						}
						if doc, _, err = tx.DraftDocument(ctx, cs.ID); err != nil {
							return err
						}
					} else if rev, err := tx.GetRevision(ctx, e.ID, 0); err == nil {
						doc = rev.Document
					} else {
						return err
					}
					for id, r := range doc.Resources {
						put, mv := moveGenerated(e, id, r, pub)
						moves = append(moves, mv...)
						if put != nil && cs != nil {
							if _, err := tx.AddPatch(ctx, cs.ID, domain.Patch{ResourceID: id, Op: domain.PatchPut, Value: mustJSON(put)}); err != nil {
								return err
							}
						}
					}
					return nil
				})
				if err != nil {
					return nil, s.fail(err)
				}
				out.Body.Changes = append(out.Body.Changes, moves...)
				if len(moves) > 0 && !in.Body.DryRun {
					out.Body.Staged = append(out.Body.Staged, e.ID)
				}
			}
			if !in.Body.DryRun && len(out.Body.Changes) > 0 {
				_ = s.audit(ctx, p, evPublishingSet, map[string]any{"migrated": len(out.Body.Changes), "environments": out.Body.Staged})
			}
			return out, nil
		})
}

// PublishMove is one generated domain moved to another base.
type PublishMove struct {
	EnvironmentID string `json:"environmentId"`
	ResourceID    string `json:"resourceId"`
	ResourceName  string `json:"resourceName"`
	From          string `json:"from"`
	To            string `json:"to"`
}

// moveGenerated rewrites a resource's generated domains to pub's base; put
// is the resource to stage (nil: nothing to move).
func moveGenerated(e *domain.Environment, id string, r *domain.Resource, pub deploy.Publisher) (*domain.Resource, []PublishMove) {
	if r == nil || len(r.Spec) == 0 || pub.Base == "" {
		return nil, nil
	}
	var spec map[string]any
	if json.Unmarshal(r.Spec, &spec) != nil {
		return nil, nil
	}
	cfg, _ := spec["config"].(map[string]any)
	list, _ := cfg["domains"].([]any)
	var moves []PublishMove
	for _, raw := range list {
		m, ok := raw.(map[string]any)
		h, _ := m["host"].(string)
		if !ok || m["kind"] != "generated" || h == "" {
			continue
		}
		label, rest, ok := strings.Cut(strings.ToLower(h), ".")
		if !ok || rest == pub.Base {
			continue
		}
		to := label + "." + pub.Base
		moves = append(moves, PublishMove{EnvironmentID: e.ID, ResourceID: id, ResourceName: r.Name, From: h, To: to})
		m["host"], m["via"] = to, pub.Via
	}
	if len(moves) == 0 {
		return nil, nil
	}
	cp := *r
	cp.Spec = mustJSON(spec)
	return &cp, moves
}

func orScope(s config.Scope) config.Scope {
	if s == "" {
		return config.ScopeInstance
	}
	return s
}

func failed(checks []PublishCheck) bool {
	for _, c := range checks {
		if c.State == "error" {
			return true
		}
	}
	return false
}

// checksProblem is the first failed check as a problem.
func checksProblem(checks []PublishCheck) error {
	for _, c := range checks {
		if c.State == "error" {
			detail := c.What
			if c.Why != "" {
				detail += ": " + c.Why
			}
			if c.Fix != "" {
				detail += ". " + c.Fix
			}
			if c.Command != "" {
				detail += " (" + c.Command + ")"
			}
			return problem(http.StatusConflict, c.ID, "Check failed", detail)
		}
	}
	return nil
}

// deployPublish resolves via ("" = net.publish.via) when the engine runs.
func (s *Server) deployPublish(ctx context.Context, chain config.Chain, via string) (deploy.Publisher, error) {
	if s.deploy == nil {
		return deploy.Publisher{}, errors.New("no deploy engine")
	}
	if via == "" {
		via = deploy.DefaultVia(s.cfg, chain, "services")
	}
	return s.deploy.PublishTarget(ctx, chain, via)
}

// publishEnvs are the environments a request names, checked for act.
func (s *Server) publishEnvs(ctx context.Context, p *auth.Principal, envID, projectID string, act authz.Action) ([]*domain.Environment, error) {
	switch {
	case envID != "":
		e, _, err := s.Authz.Env(ctx, p, act, envID)
		if err != nil {
			return nil, err
		}
		return []*domain.Environment{e}, nil
	case projectID != "":
		list, err := s.st.ListEnvironments(ctx, projectID)
		if err != nil {
			return nil, err
		}
		var out []*domain.Environment
		for _, e := range list {
			if _, _, err := s.Authz.Env(ctx, p, act, e.ID); err == nil {
				out = append(out, e)
			}
		}
		return out, nil
	}
	return nil, problem(http.StatusUnprocessableEntity, "invalid", "Which environments?", "Name environmentId, or projectId for every environment of a project.")
}

func (s *Server) publishingView(ctx context.Context, p *auth.Principal, q ChainQuery) (PublishingView, error) {
	chain, err := s.chain(ctx, p, q)
	if err != nil {
		return PublishingView{}, err
	}
	if q.ProjectID == "" && q.EnvironmentID != "" { // the environment's project and workspace settings count too
		if e, _, err := s.Authz.Env(ctx, p, authz.Read, q.EnvironmentID); err == nil {
			chain = s.edge.Chain(ctx, e.ProjectID, e.ID)
		}
	}
	pubs, err := s.deploy.Publishers(ctx, chain)
	if err != nil {
		return PublishingView{}, err
	}
	v := PublishingView{Via: deploy.DefaultVia(s.cfg, chain, "services"), SandboxVia: deploy.DefaultVia(s.cfg, chain, "sandbox_ports"),
		ExposureOnly: deploy.SetExposureOnly.Get(s.cfg, config.Instance), Publishers: []PublisherView{}}
	admin := authz.Admin(p, authz.Read)
	var def deploy.Publisher
	for _, pb := range pubs {
		pv := PublisherView{Publisher: pb, Problems: []PublishProblem{}}
		if pb.Base != "" {
			pv.Example = "https://web-ab12." + pb.Base
		}
		if pb.Via != deploy.PublishRouter && pb.Enabled {
			s.fillPublisher(ctx, &pv, admin)
		}
		if !admin { // members see what to pick, not the exposures' inner state
			pv.Problems, pv.Unreachable, pv.Tunnel = []PublishProblem{}, "", nil
		}
		if pb.Via == v.Via {
			def = pb
		}
		v.Publishers = append(v.Publishers, pv)
	}
	if q.EnvironmentID != "" || q.ProjectID != "" {
		envs, err := s.publishEnvs(ctx, p, q.EnvironmentID, q.ProjectID, authz.Read)
		if err == nil && def.Base != "" {
			st := &PublishStale{Base: def.Base, From: []string{}}
			seen := map[string]bool{}
			for _, e := range envs {
				rev, err := s.st.GetRevision(ctx, e.ID, 0)
				if err != nil {
					continue
				}
				for id, r := range rev.Document.Resources {
					_, mv := moveGenerated(e, id, r, def)
					st.Count += len(mv)
					for _, m := range mv {
						if _, rest, _ := strings.Cut(m.From, "."); !seen[rest] {
							seen[rest] = true
							st.From = append(st.From, rest)
						}
					}
				}
			}
			v.Stale = st
		}
	}
	return v, nil
}

// fillPublisher adds what an exposure reports about itself.
func (s *Server) fillPublisher(ctx context.Context, pv *PublisherView, admin bool) {
	x, why := s.exposureStatus(ctx, pv.Via)
	pv.Unreachable = why
	if x == nil {
		return
	}
	if pv.Kind == "cf" {
		pv.Certificate, pv.RecordTarget, pv.WildcardRecord = x.Certificate, x.RecordTarget, x.WildcardRecord
	}
	pv.DNSRecords, pv.DNSRecordsKild = int(x.DnsRecords), int(x.DnsRecordsKild)
	pv.CertificatesWeek, pv.CertificateLimit = int(x.CertificatesWeek), int(x.CertificateLimit)
	if x.NextCertificateMs > 0 {
		t := time.UnixMilli(x.NextCertificateMs).UTC()
		pv.NextCertificateAt = &t
	}
	if t := x.GetTunnel(); t != nil {
		pv.Tunnel = &PublishTunnel{Connections: int(t.Connections), Locations: append([]string{}, t.Locations...), Protocol: t.Protocol, RTTMs: t.RttMs,
			LostPackets: int64(min(t.LostPackets, 1<<62)), MetricsURL: t.MetricsUrl} //nolint:gosec // bounded
	}
	pv.Problems = problemsOf(x.Problems)
}

func problemsOf(ps []*ingressv1.Problem) []PublishProblem {
	out := []PublishProblem{}
	for _, p := range ps {
		out = append(out, PublishProblem{Code: p.Code, Severity: p.Severity, What: p.What, Why: p.Why, Fix: p.Fix, Command: p.Command, Host: p.Host})
	}
	return out
}

// exposureStatus asks an exposure how it is (nil and why when it can't be asked).
func (s *Server) exposureStatus(ctx context.Context, id string) (*ingressv1.ExposureStatus, string) {
	c, err := s.deploy.Components().Ingress(id)
	if err != nil {
		return nil, err.Error()
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	st, err := c.GetStatus(cctx, connect.NewRequest(&ingressv1.GetStatusRequest{}))
	if err != nil {
		return nil, "it did not answer (" + err.Error() + "); open it in Settings › Components for its state and logs"
	}
	return st.Msg.Exposure, ""
}

// publishChecks runs a publisher's checks: the router's here, an exposure's
// through its Test (a dry run in the component).
func (s *Server) publishChecks(ctx context.Context, via string, create *PublishCreate, wildcard *string, haveCert, dnsFree *bool) ([]PublishCheck, error) {
	ctx, cancel := context.WithTimeout(ctx, deploy.SetPublishCheckTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	if create == nil && (via == "" || via == deploy.PublishRouter) {
		return s.routerChecks(ctx), nil
	}
	var comp, inst string
	var cfg json.RawMessage
	unreachable := func(err error) []PublishCheck {
		return []PublishCheck{{ID: "reachable", State: "error", What: comp + " could not run its checks", Why: err.Error(),
			Fix: "Open it in Settings › Components for its state and logs; for a new one, check the component is installed (kild components)."}}
	}
	if create != nil {
		comp, cfg = create.Component, create.Config
	} else {
		insts, err := s.deploy.Components().Instances(ctx, deploy.KindIngress)
		if err != nil {
			return nil, err
		}
		for _, ci := range insts {
			if ci.ID == via && deploy.PublishKind(ci) != "" {
				comp, inst = ci.Component, ci.ID
			}
		}
		if comp == "" {
			return nil, problem(http.StatusNotFound, "publish_via_missing", "No such publisher",
				fmt.Sprintf("%q is neither router nor an n/cf or n/ts instance. Pick one from GET /v1/publishing.", via))
		}
		saved, err := s.host.Config(ctx, inst) // not the stored row, whose secrets are encrypted: the host fills in the real ones
		if err != nil {
			return unreachable(err), nil
		}
		cfg = saved.Config
	}
	cfg, err := withKeys(cfg, map[string]any{"wildcard": wildcard, "haveCertificate": haveCert, "dnsFree": dnsFree})
	if err != nil {
		return nil, err
	}
	res, err := s.host.TestConfig(ctx, comp, inst, cfg)
	if err != nil {
		return unreachable(err), nil
	}
	return stepsToChecks(res), nil
}

func stepsToChecks(res *componentv1.TestConfigResponse) []PublishCheck {
	out := []PublishCheck{}
	for _, st := range res.GetSteps() {
		state := st.GetState()
		if state == "" {
			state = map[bool]string{true: "ok", false: "error"}[st.GetOk()]
		}
		id := st.GetId()
		if id == "" {
			id = strings.ToLower(strings.ReplaceAll(st.GetName(), " ", "_"))
		}
		out = append(out, PublishCheck{ID: id, State: state, What: st.GetName(), Why: st.GetMessage(), Fix: st.GetFix(), Command: st.GetCommand()})
	}
	if len(out) == 0 {
		state := map[bool]string{true: "ok", false: "error"}[res.GetOk()]
		out = append(out, PublishCheck{ID: "test", State: state, What: "Test connection", Why: res.GetMessage()})
	}
	return out
}

// routerChecks: the router can make names when it has a base.
func (s *Server) routerChecks(ctx context.Context) []PublishCheck {
	base := strings.Trim(strings.TrimSpace(config.UIDomainsBase.Get(s.cfg, config.Instance)), ".")
	if base == "" {
		return []PublishCheck{{ID: "base", State: "error", What: "No generated-domain base", Why: "ui.forms.domains.base is empty, so new names have nowhere to go",
			Fix: "Set it and point a wildcard DNS record for it at this server", Command: "kild config set ui.forms.domains.base apps.example.com"}}
	}
	checks := []PublishCheck{{ID: "base", State: "ok", What: "Names go under " + base, Why: "Point *." + base + " at this server (a wildcard A or AAAA record) so every name resolves here."}}
	insts, err := s.deploy.Components().Instances(ctx, deploy.KindIngress)
	routers := 0
	for _, ci := range insts {
		if ci.Enabled && !deploy.IsExposure(ci) {
			routers++
		}
	}
	if err != nil || routers == 0 {
		checks = append(checks, PublishCheck{ID: "router", State: "error", What: "No router is running", Why: "names on the router need one to serve them",
			Fix: "Add a router in Settings › Components (n/caddy is the default) and enable it"})
	} else {
		checks = append(checks, PublishCheck{ID: "router", State: "ok", What: fmt.Sprintf("%d router(s) enabled", routers)})
	}
	return checks
}

// withKeys sets the non-nil values in a JSON object.
func withKeys(raw json.RawMessage, kv map[string]any) (json.RawMessage, error) {
	m := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, fmt.Errorf("%w: the config is not a JSON object: %v", store.ErrInvalid, err)
		}
	}
	changed := false
	for k, v := range kv {
		switch x := v.(type) {
		case *string:
			if x != nil {
				m[k], changed = *x, true
			}
		case *bool:
			if x != nil {
				m[k], changed = *x, true
			}
		}
	}
	if !changed {
		return raw, nil
	}
	return json.Marshal(m)
}

// editExposure checks and saves an n/cf's publishing keys. A wildcard is
// refused when its checks fail (the owner's D5: a wildcard deeper than the
// zone needs a certificate Kild can see, or the "I have a certificate"
// override when it can't look).
func (s *Server) editExposure(ctx context.Context, ed *PublishExposureEdit, confirm bool) ([]PublishCheck, error) {
	insts, err := s.deploy.Components().Instances(ctx, deploy.KindIngress)
	if err != nil {
		return nil, err
	}
	var ci *domain.ComponentInstance
	for _, c := range insts {
		if c.ID == ed.ID {
			ci = c
		}
	}
	if ci == nil || deploy.PublishKind(ci) != "cf" {
		return nil, problem(http.StatusNotFound, "not_found", "No such Cloudflare Tunnel", fmt.Sprintf("%q is not an n/cf instance. GET /v1/publishing lists them.", ed.ID))
	}
	saved, err := s.host.Config(ctx, ci.ID) // as in publishChecks: never the stored row's encrypted secrets
	if err != nil {
		return nil, err
	}
	cfg, err := withKeys(saved.Config, map[string]any{"wildcard": ed.Wildcard, "replaceWildcardRecord": ed.ReplaceWildcardRecord, "haveCertificate": ed.HaveCertificate, "dnsFree": ed.DNSFree})
	if err != nil {
		return nil, err
	}
	if err := s.dnsFreeConfirm(ctx, ci, cfg, confirm, `"confirm": true`); err != nil {
		return nil, err
	}
	var checks []PublishCheck
	// A new wildcard, or turning DNS-free on (it needs one), is checked first; turning DNS-free off needs no check.
	if ed.Wildcard != nil && strings.TrimSpace(*ed.Wildcard) != "" || ed.DNSFree != nil && *ed.DNSFree {
		if checks, err = s.publishChecks(ctx, ci.ID, nil, ed.Wildcard, ed.HaveCertificate, ed.DNSFree); err != nil {
			return nil, err
		}
		if failed(checks) {
			return checks, checksProblem(checks)
		}
	}
	if _, err := s.host.Update(ctx, ci.ID, component.UpdateRequest{Config: cfg}); err != nil {
		return checks, err
	}
	return checks, nil
}

// dnsFreeConfirm guards turning DNS-free mode on for an n/cf (D137): the
// names it publishes outside the wildcard stop being published, so without
// confirm it answers 428 listing them (one error per name, value = the name).
// Turning it off, or on for a tunnel with no such names, needs no confirmation.
func (s *Server) dnsFreeConfirm(ctx context.Context, ci *domain.ComponentInstance, next json.RawMessage, confirm bool, how string) error {
	type cf struct {
		DNSFree  bool   `json:"dnsFree"`
		Wildcard string `json:"wildcard"`
	}
	var was, will cf
	_ = json.Unmarshal(ci.Config, &was) // unreadable: as if off
	if confirm || ci.Component != "n/cf" || was.DNSFree || json.Unmarshal(next, &will) != nil || !will.DNSFree {
		return nil
	}
	ev := ExposureView{ID: ci.ID}
	s.fillExposure(ctx, &ev)
	return dnsFreeProblem(ci.Name, will.Wildcard, ev.Routes, how)
}

// dnsFreeProblem is the 428 for turning DNS-free on when routes publish names
// outside the wildcard (nil when none would stop).
func dnsFreeProblem(name, wildcard string, routes []ExposureRouteView, how string) error {
	base := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(wildcard), "*."))
	var outside []string
	seen := map[string]bool{}
	for _, r := range routes {
		for _, u := range r.PublicURLs {
			h := hostOf(u)
			if h == "" || seen[h] || underWildcard(h, base) {
				continue
			}
			seen[h] = true
			outside = append(outside, h)
		}
	}
	if len(outside) == 0 {
		return nil
	}
	p := problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required",
		fmt.Sprintf("Turning DNS-free on for %s stops publishing %d name(s) the wildcard *.%s doesn't cover: %s. Kild publishes only names one label under the wildcard in DNS-free mode. "+
			"Move generated names under the wildcard first (POST /v1/publishing/migrate), or repeat the request with %s to go ahead.", name, len(outside), base, strings.Join(outside, ", "), how))
	for _, h := range outside {
		p.Errors = append(p.Errors, &huma.ErrorDetail{Message: "stops being published", Location: "host", Value: h})
	}
	return p
}

// hostOf is the host name of a URL ("" when it has none).
func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// underWildcard reports a name exactly one label under base (web/src/publishing/logic.ts).
func underWildcard(host, base string) bool {
	label, ok := strings.CutSuffix(host, "."+base)
	return base != "" && ok && label != "" && !strings.ContainsAny(label, ".*")
}
