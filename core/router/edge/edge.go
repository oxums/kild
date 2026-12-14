// Package edge is the core's side of router rules, custom pages, maintenance
// mode and uploaded certificates (D62): it keeps the project-level state in
// records, adds everything to the route tables the deploy engine computes
// (deploy.DecorateRoutes) and warns before uploaded certificates expire.
//
// Where things live:
//   - rules and a service's own pages: the service's config (routerRules,
//     errorPages), so they are staged, diffed, rolled back, copied into PR
//     environments and written to the IaC file. They take effect when the
//     change is applied, without a redeploy (the router reads the head
//     revision, not the deployment snapshot);
//   - project default pages (record router.pages), maintenance (record
//     router.maintenance, by resource id: an instant switch, audited) and
//     certificates (record router.cert, the key sealed with the project's key).
package edge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

var (
	scopes = config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject)

	SetMaxRules = config.NewInt("router.rules.max_per_service", 50,
		config.Desc("Router rules per service", "How many router rules one service may have."), config.Range(1, 500), scopes)
	SetMaxConditions = config.NewInt("router.rules.max_conditions", 20,
		config.Desc("Conditions per rule", "How many tests (groups included) one router rule may have."), config.Range(1, 200), scopes, config.IsAdvanced())
	SetMaxValues = config.NewInt("router.rules.max_values", 100,
		config.Desc("Values per list", "How many values an \"in list\" or address-range condition may have."), config.Range(1, 10_000), scopes, config.IsAdvanced())
	SetMaxBody = config.NewInt("router.rules.max_body_bytes", 64*1024,
		config.Desc("Rule response body size", "The largest body a block or respond rule may answer with."), config.UnitOf("B"), config.Range(0, 1<<20), scopes, config.IsAdvanced())
	SetMaxPattern = config.NewInt("router.rules.max_pattern", 512,
		config.Desc("Regular expression length", "The longest regular expression a rule may use."), config.Range(16, 8192), scopes, config.IsAdvanced())
	SetPagesMax = config.NewInt("router.pages.max_bytes", 64*1024,
		config.Desc("Custom page size", "The largest custom error or maintenance page (HTML). Larger assets belong at a URL."), config.UnitOf("B"), config.Range(1024, 1<<20), scopes)
	SetRetryAfter = config.NewInt("router.maintenance.retry_after", 300,
		config.Desc("Maintenance Retry-After", "Seconds sent in Retry-After (and shown on the page) while maintenance is on, unless the service sets its own."), config.UnitOf("s"), config.Range(0, 86400), scopes)
	SetMaxBypass = config.NewInt("router.maintenance.max_bypass", 50,
		config.Desc("Maintenance bypass entries", "How many addresses or ranges may skip a service's maintenance page."), config.Range(0, 1000), scopes, config.IsAdvanced())
	SetDeployingRetry = config.NewInt("router.pages.deploying_retry", 5,
		config.Desc("Starting page Retry-After", "Seconds the \"starting\" page asks clients to wait."), config.UnitOf("s"), config.Range(0, 3600), scopes, config.IsAdvanced())
	SetCertWarnDays = config.NewString("router.certs.warn_days", "30,14,7,1",
		config.Desc("Certificate expiry warnings", "Days before an uploaded certificate expires at which its project is notified, comma-separated."), scopes)
	SetCertCheck = config.NewDuration("router.certs.check_interval", 6*time.Hour,
		config.Desc("Certificate expiry check", "How often uploaded certificates are checked for expiry."), config.UnitOf("ms"), config.Range(60_000, 86_400_000), config.In(config.ScopeInstance), config.IsAdvanced())
	SetMaxCerts = config.NewInt("router.certs.max_per_project", 100,
		config.Desc("Certificates per project", "How many uploaded certificates (and pending signing requests) a project may keep."), config.Range(1, 10_000), scopes)
	SetCertMaxBytes = config.NewInt("router.certs.max_bytes", 64*1024,
		config.Desc("Certificate upload size", "The largest certificate chain or key accepted (PEM)."), config.UnitOf("B"), config.Range(4096, 1<<20), config.In(config.ScopeInstance), config.IsAdvanced())
)

// Record kinds.
const (
	KindPages       = "router.pages"       // id = project id
	KindMaintenance = "router.maintenance" // id = resource id, scope project
	KindCert        = "router.cert"        // scope project
)

func init() {
	for _, e := range []notify.EventType{
		{Name: "certificate.expiring", Group: "Networking", Title: "Uploaded certificate expiring", Description: "An uploaded certificate expires within router.certs.warn_days.", Severity: notify.Warning},
		{Name: "certificate.expired", Group: "Networking", Title: "Uploaded certificate expired", Description: "An uploaded certificate expired; its domains fall back to automatic certificates.", Severity: notify.Critical},
		{Name: "maintenance.changed", Group: "Networking", Title: "Maintenance mode changed", Description: "A service's maintenance mode was switched on, scheduled or off.", Severity: notify.Info},
	} {
		notify.RegisterEvent(e)
	}
}

// Service is the core's router-edge state.
type Service struct {
	st     store.Store
	cfg    *config.Resolver
	notify *notify.Service
	log    *slog.Logger
	now    func() time.Time
}

// New builds the service. notify may be nil (no expiry warnings).
func New(st store.Store, cfg *config.Resolver, n *notify.Service, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{st: st, cfg: cfg, notify: n, log: log.With("area", "router"), now: time.Now}
}

// Chain is the settings chain of a project.
func Chain(projectID string) config.Chain {
	c := config.Chain{{Scope: config.ScopeInstance}}
	if projectID != "" {
		c = append(c, config.Ref{Scope: config.ScopeProject, ID: projectID})
	}
	return c
}

// Limits are the rule limits for a project.
func (s *Service) Limits(c config.Chain) router.Limits {
	return router.Limits{MaxRules: SetMaxRules.Get(s.cfg, c), MaxConditions: SetMaxConditions.Get(s.cfg, c), MaxValues: SetMaxValues.Get(s.cfg, c),
		MaxBodyBytes: SetMaxBody.Get(s.cfg, c), MaxPattern: SetMaxPattern.Get(s.cfg, c)}
}

// ServiceConfig is the part of a service's config this package reads.
type ServiceConfig struct {
	Rules []router.Rule `json:"routerRules"`
	Pages router.Pages  `json:"errorPages"`
}

// ConfigOf reads a resource's router config (empty on malformed specs, which
// staging refuses).
func ConfigOf(r *domain.Resource) ServiceConfig {
	var s struct {
		Config ServiceConfig `json:"config"`
	}
	if r != nil && len(r.Spec) > 0 {
		_ = json.Unmarshal(r.Spec, &s)
	}
	return s.Config
}

// ---- project pages ----

// ProjectPages are a project's default pages.
func (s *Service) ProjectPages(ctx context.Context, ops store.Ops, projectID string) (router.Pages, error) {
	var p router.Pages
	rec, err := ops.GetRecord(ctx, KindPages, projectID)
	if errors.Is(err, store.ErrNotFound) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	return p, json.Unmarshal(rec.Data, &p)
}

// SetProjectPages validates and saves a project's default pages.
func (s *Service) SetProjectPages(ctx context.Context, ops store.Ops, projectID string, p router.Pages) error {
	if err := router.ValidatePages(p, SetPagesMax.Get(s.cfg, Chain(projectID))); err != nil {
		return fmt.Errorf("%w: %v", store.ErrInvalid, err)
	}
	data, _ := json.Marshal(p)
	return ops.PutRecord(ctx, &store.Record{Kind: KindPages, ID: projectID, Scope: "project", ScopeID: projectID, Data: data})
}

// ---- maintenance ----

// MaintenanceOf is a service's maintenance setting (off when never set).
func (s *Service) MaintenanceOf(ctx context.Context, ops store.Ops, resourceID string) (router.Maintenance, time.Time, error) {
	var m router.Maintenance
	rec, err := ops.GetRecord(ctx, KindMaintenance, resourceID)
	if errors.Is(err, store.ErrNotFound) {
		return m, time.Time{}, nil
	}
	if err != nil {
		return m, time.Time{}, err
	}
	return m, rec.UpdatedAt, json.Unmarshal(rec.Data, &m)
}

// SetMaintenance validates and saves a service's maintenance setting.
func (s *Service) SetMaintenance(ctx context.Context, ops store.Ops, projectID, resourceID string, m router.Maintenance) error {
	if err := router.ValidateMaintenance(m, SetMaxBypass.Get(s.cfg, Chain(projectID))); err != nil {
		return fmt.Errorf("%w: %v", store.ErrInvalid, err)
	}
	for i, b := range m.Bypass {
		m.Bypass[i] = router.NormalizeCIDR(b)
	}
	data, _ := json.Marshal(m)
	return ops.PutRecord(ctx, &store.Record{Kind: KindMaintenance, ID: resourceID, Scope: "project", ScopeID: projectID, Data: data})
}

// ---- certificates ----

// Certificate is an uploaded certificate (or a pending signing request) as
// the API shows it: never the key.
type Certificate struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	Name      string `json:"name"`
	router.CertInfo
	Pending  bool      `json:"pending,omitempty" doc:"A signing request waiting for its certificate."`
	CSR      string    `json:"csr,omitempty" doc:"The signing request (PEM), while pending."`
	Warnings []string  `json:"warnings,omitempty" doc:"What to know about it (not publicly trusted, root included)."`
	Created  time.Time `json:"createdAt"`
	Updated  time.Time `json:"updatedAt"`
	InUse    []string  `json:"inUse,omitempty" doc:"Hosts of this project's services it serves now."`
}

type certRecord struct {
	Certificate
	CertPEM string `json:"certPem,omitempty"`
	Key     string `json:"key"`              // sealed
	Warned  int    `json:"warned,omitempty"` // the smallest warn_days threshold already notified (0: none)
}

func keyAD(id string) string { return "router.cert:" + id }

func certOf(rec *store.Record) (*certRecord, error) {
	var c certRecord
	if err := json.Unmarshal(rec.Data, &c); err != nil {
		return nil, err
	}
	c.ID, c.ProjectID, c.Created, c.Updated = rec.ID, rec.ScopeID, rec.CreatedAt, rec.UpdatedAt
	return &c, nil
}

func (s *Service) listCerts(ctx context.Context, ops store.Ops, projectIDs []string) ([]*certRecord, error) {
	var out []*certRecord
	for page := (store.Page{Limit: 500}); ; {
		list, err := ops.ListRecords(ctx, store.RecordFilter{Kind: KindCert, Scope: "project", ScopeIDs: projectIDs}, page)
		if err != nil {
			return nil, err
		}
		for _, r := range list.Items {
			c, err := certOf(r)
			if err != nil {
				s.log.Warn("unreadable certificate record", "id", r.ID, "err", err)
				continue
			}
			out = append(out, c)
		}
		if list.Next == "" {
			return out, nil
		}
		page.After = list.Next
	}
}

// Certificates lists a project's certificates, newest expiry first.
func (s *Service) Certificates(ctx context.Context, ops store.Ops, projectID string) ([]Certificate, error) {
	recs, err := s.listCerts(ctx, ops, []string{projectID})
	if err != nil {
		return nil, err
	}
	out := make([]Certificate, 0, len(recs))
	for _, c := range recs {
		out = append(out, c.Certificate)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].NotAfter.After(out[j].NotAfter) })
	return out, nil
}

// Certificate reads one certificate.
func (s *Service) Certificate(ctx context.Context, ops store.Ops, id string) (*Certificate, error) {
	rec, err := ops.GetRecord(ctx, KindCert, id)
	if err != nil {
		return nil, err
	}
	c, err := certOf(rec)
	if err != nil {
		return nil, err
	}
	return &c.Certificate, nil
}

func (s *Service) room(ctx context.Context, ops store.Ops, projectID string) error {
	recs, err := s.listCerts(ctx, ops, []string{projectID})
	if err != nil {
		return err
	}
	if max := SetMaxCerts.Get(s.cfg, Chain(projectID)); len(recs) >= max {
		return fmt.Errorf("%w: the project already keeps %d certificates (router.certs.max_per_project); delete expired or unused ones first", store.ErrInvalid, len(recs))
	}
	return nil
}

func (s *Service) checkSize(projectID string, vals ...string) error {
	max := SetCertMaxBytes.Get(s.cfg, config.Instance)
	for _, v := range vals {
		if len(v) > max {
			return fmt.Errorf("%w: the upload is %d bytes; at most %d (router.certs.max_bytes). Paste only the PEM text", store.ErrInvalid, len(v), max)
		}
	}
	return nil
}

// Upload validates and stores a certificate. With id it completes a pending
// signing request (keyPEM empty: the request's own key) or replaces a
// certificate (renewal) keeping its id.
func (s *Service) Upload(ctx context.Context, ops store.Ops, sealer secrets.Sealer, ks secrets.KeyStore, projectID, id, name, certPEM, keyPEM string) (*Certificate, error) {
	if err := s.checkSize(projectID, certPEM, keyPEM); err != nil {
		return nil, err
	}
	var prev *certRecord
	if id != "" {
		rec, err := ops.GetRecord(ctx, KindCert, id)
		if err != nil {
			return nil, err
		}
		if rec.ScopeID != projectID {
			return nil, store.ErrNotFound
		}
		if prev, err = certOf(rec); err != nil {
			return nil, err
		}
		if keyPEM == "" {
			k, err := sealer.Open(ctx, ks, keyAD(id), prev.Key)
			if err != nil {
				return nil, fmt.Errorf("open the stored key: %w", err)
			}
			keyPEM = string(k)
		}
	} else if err := s.room(ctx, ops, projectID); err != nil {
		return nil, err
	}
	info, warns, err := router.ParseBundle(certPEM, keyPEM, nil, s.now())
	if err != nil {
		return nil, fmt.Errorf("%w: %v", store.ErrInvalid, err)
	}
	rec := &store.Record{Kind: KindCert, ID: id, Scope: "project", ScopeID: projectID}
	c := certRecord{Certificate: Certificate{Name: strings.TrimSpace(name), CertInfo: *info, Warnings: warns}, CertPEM: strings.TrimSpace(certPEM) + "\n"}
	if c.Name == "" && prev != nil {
		c.Name = prev.Name
	}
	if c.Name == "" {
		c.Name = info.Hosts[0]
	}
	if rec.ID == "" {
		rec.ID = domain.NewID("cert")
	}
	if c.Key, err = sealer.Seal(ctx, ks, secrets.Project(projectID), keyAD(rec.ID), []byte(keyPEM)); err != nil {
		return nil, fmt.Errorf("seal the key: %w", err)
	}
	if rec.Data, err = json.Marshal(c); err != nil {
		return nil, err
	}
	if err := ops.PutRecord(ctx, rec); err != nil {
		return nil, err
	}
	c.ID, c.ProjectID = rec.ID, projectID
	return &c.Certificate, nil
}

// CreateCSR makes a key and signing request; the certificate is uploaded
// against it later.
func (s *Service) CreateCSR(ctx context.Context, ops store.Ops, sealer secrets.Sealer, ks secrets.KeyStore, projectID, name string, hosts []string, keyType string) (*Certificate, error) {
	if err := s.room(ctx, ops, projectID); err != nil {
		return nil, err
	}
	for _, h := range hosts {
		if !validName(h) {
			return nil, fmt.Errorf("%w: %q is not a host name; write it like app.example.com or *.example.com", store.ErrInvalid, h)
		}
	}
	keyPEM, csr, err := router.NewCSR(hosts, keyType)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", store.ErrInvalid, err)
	}
	id := domain.NewID("cert")
	c := certRecord{Certificate: Certificate{Name: strings.TrimSpace(name), Pending: true, CSR: csr, CertInfo: router.CertInfo{Hosts: hosts}}}
	if c.Name == "" {
		c.Name = hosts[0]
	}
	if c.Key, err = sealer.Seal(ctx, ks, secrets.Project(projectID), keyAD(id), []byte(keyPEM)); err != nil {
		return nil, fmt.Errorf("seal the key: %w", err)
	}
	data, _ := json.Marshal(c)
	if err := ops.PutRecord(ctx, &store.Record{Kind: KindCert, ID: id, Scope: "project", ScopeID: projectID, Data: data}); err != nil {
		return nil, err
	}
	c.ID, c.ProjectID = id, projectID
	return &c.Certificate, nil
}

func validName(h string) bool {
	h = strings.TrimPrefix(h, "*.")
	if h == "" || len(h) > 253 || !strings.Contains(h, ".") {
		return false
	}
	for _, l := range strings.Split(h, ".") {
		if l == "" || len(l) > 63 || strings.HasPrefix(l, "-") || strings.HasSuffix(l, "-") {
			return false
		}
		for _, r := range l {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
				return false
			}
		}
	}
	return true
}

// Delete removes a certificate; its hosts fall back to automatic ones.
func (s *Service) Delete(ctx context.Context, ops store.Ops, id string) error {
	return ops.DeleteRecord(ctx, KindCert, id)
}

// ---- route tables ----

// Decorate adds rules, pages, maintenance and certificates to the tables
// (deploy.DecorateRoutes). It reads one head revision per environment and
// three record lists for all projects, whatever the number of routes.
func (s *Service) Decorate(ctx context.Context, tables map[string]*ingressv1.RouteSnapshot, meta map[string]deploy.RouteMeta, ups map[string][]*ingressv1.Endpoint) {
	envs, projects := map[string]*domain.Document{}, map[string]bool{}
	for _, m := range meta {
		envs[m.EnvironmentID] = nil
		projects[m.ProjectID] = true
	}
	for id := range envs {
		rev, err := s.st.GetRevision(ctx, id, 0)
		if err != nil {
			s.log.Warn("router rules: read environment", "environment", id, "err", err)
			continue
		}
		envs[id] = rev.Document
	}
	pids := make([]string, 0, len(projects))
	for id := range projects {
		pids = append(pids, id)
	}
	pages := map[string]router.Pages{}
	maint := map[string]router.Maintenance{}
	for _, kind := range []string{KindPages, KindMaintenance} {
		for page := (store.Page{Limit: 500}); len(pids) > 0; {
			list, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: kind, Scope: "project", ScopeIDs: pids}, page)
			if err != nil {
				s.log.Warn("router: read "+kind, "err", err)
				break
			}
			for _, r := range list.Items {
				if kind == KindPages {
					var p router.Pages
					if json.Unmarshal(r.Data, &p) == nil {
						pages[r.ID] = p
					}
				} else {
					var m router.Maintenance
					if json.Unmarshal(r.Data, &m) == nil {
						maint[r.ID] = m
					}
				}
			}
			if list.Next == "" {
				break
			}
			page.After = list.Next
		}
	}
	var certs []*certRecord
	if len(pids) > 0 {
		var err error
		if certs, err = s.listCerts(ctx, s.st, pids); err != nil {
			s.log.Warn("router: read certificates", "err", err)
		}
	}
	now := s.now()
	builtin := router.BuiltinPages()
	for _, t := range tables {
		for _, rt := range t.HttpRoutes {
			m, ok := meta[rt.ResourceId]
			if !ok {
				continue
			}
			c := Chain(m.ProjectID)
			var res *domain.Resource
			if doc := envs[m.EnvironmentID]; doc != nil {
				res = doc.Resources[rt.ResourceId]
			}
			sc := ConfigOf(res)
			name := m.Name
			if res != nil {
				name = res.Name
			}
			// Rules: only targets in the same environment that serve HTTP.
			services := map[string]bool{}
			for id, mm := range meta {
				if mm.EnvironmentID == m.EnvironmentID && id != rt.ResourceId && len(ups[id]) > 0 {
					services[id] = true
				}
			}
			if len(sc.Rules) > 0 {
				if err := router.Validate(sc.Rules, s.Limits(c), router.Caps{}, services); err != nil {
					s.log.Warn("router rules left out", "resource", rt.ResourceId, "err", err)
				} else {
					raw, _ := json.Marshal(sc.Rules)
					rt.RulesJson = string(raw)
					for _, r := range sc.Rules {
						if r.Then.Type == "route" && !r.Disabled {
							if rt.RuleTargets == nil {
								rt.RuleTargets = map[string]*ingressv1.RuleTarget{}
							}
							rt.RuleTargets[r.Then.Service] = &ingressv1.RuleTarget{Endpoints: ups[r.Then.Service]}
						}
					}
				}
			}
			// Pages: the service's, else the project's, else Kild's.
			mt := maint[rt.ResourceId]
			retry := mt.RetryAfter
			if retry == 0 {
				retry = SetRetryAfter.Get(s.cfg, c)
			}
			p := sc.Pages.Merge(pages[m.ProjectID]).Merge(builtin)
			rt.Pages = &ingressv1.RoutePages{
				UpstreamErrorHtml: router.Fill(p.UpstreamError, name, 0),
				DeployingHtml:     router.Fill(p.Deploying, name, SetDeployingRetry.Get(s.cfg, c)),
				WakingHtml:        router.Fill(p.Waking, name, 0),
				MaintenanceHtml:   router.Fill(p.Maintenance, name, retry),
			}
			if mt.Active(now) {
				rt.Maintenance = &ingressv1.Maintenance{Active: true, BypassCidrs: mt.Bypass, RetryAfterSeconds: uint32(retry)}
			}
			// Certificate: the project's uploaded one that covers most of the
			// route's hosts, the later expiry on a tie.
			if rt.GetTls().GetMode() != ingressv1.TlsMode_TLS_MODE_OFF {
				if best := pickCert(certs, m.ProjectID, rt.Hosts, now); best != nil {
					key, err := s.st.Sealer().Open(ctx, s.st, keyAD(best.ID), best.Key)
					if err != nil {
						s.log.Warn("uploaded certificate: open key", "certificate", best.ID, "err", err)
					} else {
						rt.Tls = &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_PROVIDED, CertificateRef: best.ID, CertificatePem: best.CertPEM, PrivateKeyPem: string(key)}
					}
				}
			}
		}
	}
}

// pickCert chooses the certificate for a route's hosts. shortcut: one
// certificate per route (routers take one per route); hosts it does not cover
// keep automatic certificates in n/caddy. Upgrade when a route needs two.
func pickCert(certs []*certRecord, projectID string, hosts []string, now time.Time) *certRecord {
	var best *certRecord
	bestN := 0
	for _, c := range certs {
		if c.ProjectID != projectID || c.Pending || c.CertPEM == "" || !now.Before(c.NotAfter) {
			continue
		}
		n := 0
		for _, h := range hosts {
			if router.Covers(c.Hosts, h) {
				n++
			}
		}
		if n > bestN || n == bestN && n > 0 && c.NotAfter.After(best.NotAfter) {
			best, bestN = c, n
		}
	}
	return best
}

// InUse fills each certificate's hosts in use from the current tables.
func InUse(cs []Certificate, tables map[string]*ingressv1.RouteSnapshot) {
	for i := range cs {
		for _, t := range tables {
			for _, rt := range t.HttpRoutes {
				if rt.GetTls().GetCertificateRef() != cs[i].ID {
					continue
				}
				for _, h := range rt.Hosts {
					if router.Covers(cs[i].Hosts, h) && !slices.Contains(cs[i].InUse, h) {
						cs[i].InUse = append(cs[i].InUse, h)
					}
				}
			}
		}
	}
}

// ---- expiry ----

// warnDays parses router.certs.warn_days, largest first.
func warnDays(s string) []int {
	var out []int
	for _, f := range strings.Split(s, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(f)); err == nil && n > 0 {
			out = append(out, n)
		}
	}
	sort.Sort(sort.Reverse(sort.IntSlice(out)))
	return out
}

// Run checks uploaded certificates every router.certs.check_interval and
// notifies each threshold once (and once more when one expires).
func (s *Service) Run(ctx context.Context) {
	for {
		if err := s.CheckExpiry(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("certificate expiry check", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(SetCertCheck.Get(s.cfg, config.Instance)):
		}
	}
}

// CheckExpiry runs one expiry check.
func (s *Service) CheckExpiry(ctx context.Context) error {
	if s.notify == nil {
		return nil
	}
	certs, err := s.listCerts(ctx, s.st, nil)
	if err != nil {
		return err
	}
	now := s.now()
	for _, c := range certs {
		if c.Pending || c.NotAfter.IsZero() {
			continue
		}
		left := int(c.NotAfter.Sub(now).Hours() / 24)
		level := 0 // the smallest threshold reached; -1: expired
		if !now.Before(c.NotAfter) {
			level = -1
		} else {
			for _, d := range warnDays(SetCertWarnDays.Get(s.cfg, Chain(c.ProjectID))) {
				if left < d {
					level = d
				}
			}
		}
		if level == 0 || c.Warned != 0 && (level == -1 && c.Warned == -1 || level > 0 && c.Warned > 0 && c.Warned <= level) {
			continue
		}
		n := notify.Notification{Event: "certificate.expiring", Severity: notify.Warning, ProjectID: c.ProjectID, Link: "/p/" + c.ProjectID + "/settings/certificates",
			Title:    fmt.Sprintf("Certificate %s expires in %d days", c.Name, left),
			Body:     fmt.Sprintf("The uploaded certificate for %s expires on %s. Renew it with its issuer and upload the new one on the certificate (Replace keeps its id), or delete it to go back to automatic certificates.", strings.Join(c.Hosts, ", "), c.NotAfter.Format(time.DateOnly)),
			Fields:   map[string]string{"Expires": c.NotAfter.Format(time.RFC3339), "Issuer": c.Issuer},
			DedupKey: fmt.Sprintf("router.cert:%s:%d", c.ID, level)}
		if level == -1 {
			n.Event, n.Severity = "certificate.expired", notify.Critical
			n.Title = "Certificate " + c.Name + " expired"
			n.Body = fmt.Sprintf("The uploaded certificate for %s expired on %s, so Kild serves automatic certificates for those domains instead (where they can be issued). Upload a renewed one to switch back.", strings.Join(c.Hosts, ", "), c.NotAfter.Format(time.DateOnly))
		}
		if err := s.notify.Send(ctx, n); err != nil {
			s.log.Warn("certificate notification not sent", "certificate", c.ID, "err", err)
			continue
		}
		c.Warned = level
		data, _ := json.Marshal(c)
		if err := s.st.PutRecord(ctx, &store.Record{Kind: KindCert, ID: c.ID, Scope: "project", ScopeID: c.ProjectID, Data: data}); err != nil {
			return err
		}
	}
	return nil
}
