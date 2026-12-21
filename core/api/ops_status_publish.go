package api

// A static copy of the status page (D218, D286), published to a static site
// resource (D208) an admin picks. The site brings the rest: its custom
// domains (records written through core/dns when the zone is connected,
// shown to copy otherwise), their certificates, and its access policy,
// which is the page's protected mode (core/access, no second sign-in). The
// page at statuspage.page.path stays off or public (D187); to show only a
// protected copy, turn that page off and keep publishing.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/access"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/dns"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/monitors"
	"github.com/lu2000luk/kild/core/monitors/checks"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/static"
	"github.com/lu2000luk/kild/core/statuspage"
	"github.com/lu2000luk/kild/core/store"
)

var (
	setPublishSite = config.NewString("statuspage.publish.site", "", config.GroupOf("statuspage.page"),
		config.Desc("Publish a static copy to", "A static site resource (its id) that gets a copy of the page on every change and on a timer. The site's domains, certificate and access policy apply: that is how the page gets a custom domain or a protected mode. Empty: no copy."))
	setPublishInterval = config.NewDuration("statuspage.publish.interval", 5*time.Minute, config.GroupOf("statuspage.page"), config.UnitOf("ms"), config.Range(60_000, 86_400_000),
		config.Desc("Copy check interval", "How often the copy is compared with the page and published when it differs."))
	setPublishDebounce = config.NewDuration("statuspage.publish.debounce", 30*time.Second, config.GroupOf("statuspage.page"), config.UnitOf("ms"), config.Range(0, 3_600_000),
		config.Desc("Copy after a change", "After an incident or a setting changes, wait this long for more changes, then publish once."))
	setPublishStale = config.NewDuration("statuspage.publish.stale_after", time.Hour, config.GroupOf("statuspage.page"), config.UnitOf("ms"), config.Range(300_000, 30*86_400_000),
		config.Desc("Copy is old after", "The copy says it may be out of date when it is older than this; an unchanged page is republished at half of it so its time stays fresh."))
	setPublishAlert = config.NewInt("statuspage.publish.alert_after", 3, config.GroupOf("statuspage.page"), config.Range(1, 1000), config.IsAdvanced(),
		config.Desc("Alert after failed copies", "Instance admins get one notification after this many failed publishes in a row, and one when it works again."))
)

func init() {
	for _, e := range []notify.EventType{
		{Name: "status.confirm", Group: "Status page", Title: "Subscription confirmation", Description: "The confirmation link a status page subscriber gets.", Severity: notify.Info},
		{Name: "status.update", Group: "Status page", Title: "Incident update to subscribers", Description: "An incident update mailed to status page subscribers.", Severity: notify.Info},
		{Name: "status.publish_failed", Group: "Status page", Title: "Status page copy failing", Description: "The static copy of the status page could not be published several times in a row.", Severity: notify.Warning},
		{Name: "status.publish_recovered", Group: "Status page", Title: "Status page copy working again", Description: "The static copy of the status page was published again.", Severity: notify.Info},
	} {
		notify.RegisterEvent(e)
	}
}

// statusExtras is the state subscriptions and publishing keep (statusCache).
type statusExtras struct {
	subOnce sync.Once
	subs    *statuspage.Subscriptions
	wakeMu  sync.Mutex
	wake    chan struct{}
	pubOnce sync.Once
	pub     *statuspage.Publisher
	domMu   sync.Mutex
	domains map[string]domainProbe // host → last readiness check
	// domainProbe replaces the TLS check of a custom domain (tests).
	domainProbe func(host string) statuspage.DomainState
}

type domainProbe struct {
	at   time.Time
	st   statuspage.DomainState
	site string
}

func (c *statusCache) wakeCh() chan struct{} {
	c.wakeMu.Lock()
	defer c.wakeMu.Unlock()
	if c.wake == nil {
		c.wake = make(chan struct{}, 1)
	}
	return c.wake
}

func (c *statusCache) poke() {
	select {
	case c.wakeCh() <- struct{}{}:
	default:
	}
}

func (s *Server) touchPublish() {
	if p := s.statusCache().pub; p != nil {
		p.Touch()
	}
}

// startStatusExtras runs the subscription fan-out and the publisher.
func (s *Server) startStatusExtras(ctx context.Context) {
	s.wg.Add(2)
	go func() { defer s.wg.Done(); s.runStatusSubscriptions(ctx) }()
	go func() { defer s.wg.Done(); s.publisher().Run(ctx) }()
	s.cfg.OnChange(func(_ config.Ref, key string) {
		if strings.HasPrefix(key, "statuspage.page.") || key == setPublishSite.Key || strings.HasPrefix(key, "statuspage.subscribers.") {
			s.touchPublish()
		}
	})
}

func (s *Server) publisher() *statuspage.Publisher {
	c := s.statusCache()
	c.pubOnce.Do(func() {
		c.pub = &statuspage.Publisher{
			Target: func(ctx context.Context) (statuspage.Target, error) {
				if !monitors.Flag.On(s.cfg, config.Instance) {
					return nil, nil
				}
				id := setPublishSite.Get(s.cfg, config.Instance)
				if id == "" {
					return nil, nil
				}
				if _, _, _, _, err := s.publishSite(ctx, id); err != nil {
					return nil, err
				}
				return staticTarget{s, id}, nil
			},
			Render:     s.renderCopy,
			Interval:   func() time.Duration { return setPublishInterval.Get(s.cfg, config.Instance) },
			Debounce:   func() time.Duration { return setPublishDebounce.Get(s.cfg, config.Instance) },
			Refresh:    func() time.Duration { return setPublishStale.Get(s.cfg, config.Instance) / 2 },
			AlertAfter: func() int { return setPublishAlert.Get(s.cfg, config.Instance) },
			Alert: func(ctx context.Context, failed bool, st statuspage.PublishState) {
				if s.p2.notify == nil {
					return
				}
				n := notify.Notification{Event: "status.publish_recovered", Severity: notify.Info, Title: "The status page copy is published again", Link: "/settings?section=statuspage.page"}
				if failed {
					n = notify.Notification{Event: "status.publish_failed", Severity: notify.Warning, Title: "The status page copy is not updating",
						Body: fmt.Sprintf("%d publishes in a row failed. The copy keeps showing %s. Last error: %s", st.Failures, lastCopy(st), st.LastError),
						Link: "/settings?section=statuspage.page"}
				}
				if err := s.p2.notify.Send(context.WithoutCancel(ctx), n); err != nil {
					s.log.Warn("status page: alerting about the copy", "err", err)
				}
			},
		}
	})
	return c.pub
}

func lastCopy(st statuspage.PublishState) string {
	if st.LastSuccess.IsZero() {
		return "nothing yet (no copy was ever made)"
	}
	return "the page of " + st.LastSuccess.Format(time.RFC3339)
}

// publishSite reads the chosen static site without a caller (the publisher
// runs in the background); every failure says how to fix it.
func (s *Server) publishSite(ctx context.Context, id string) (*domain.Environment, *domain.Project, *domain.Revision, *domain.Resource, error) {
	fix := " Pick another site in Settings › Status page › Static copy, or clear statuspage.publish.site."
	envID, err := s.index.env(ctx, id)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("the static site %s no longer exists.%s", id, fix)
	}
	e, err := s.st.GetEnvironment(ctx, envID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	proj, err := s.st.GetProject(ctx, e.ProjectID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	head, err := s.st.GetRevision(ctx, envID, 0)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	r := head.Document.Resources[id]
	switch {
	case r == nil:
		return nil, nil, nil, nil, fmt.Errorf("the static site %s no longer exists.%s", id, fix)
	case r.Kind != domain.KindStatic:
		return nil, nil, nil, nil, fmt.Errorf("%s is a %s, not a static site.%s", r.Name, r.Kind, fix)
	case s.static == nil || !static.Flag.OnFor(s.cfg, e.ProjectID):
		return nil, nil, nil, nil, errors.New("static sites are off (flags.static). Turn them on with kild config set flags.static true, or clear statuspage.publish.site")
	}
	return e, proj, head, r, nil
}

// staticTarget puts files into the content-addressed store and deploys the
// set as an upload: the live site switches in one atomic step (D208).
type staticTarget struct {
	s  *Server
	id string
}

func (t staticTarget) Put(_ context.Context, f statuspage.File) (string, error) {
	h, _, err := t.s.static.Blobs.Put(bytes.NewReader(f.Data), "", int64(len(f.Data))+1)
	return h, err
}

func (t staticTarget) Switch(ctx context.Context, files map[string]string, sizes map[string]int64) error {
	s := t.s
	e, proj, head, r, err := s.publishSite(ctx, t.id)
	if err != nil {
		return err
	}
	var entries []static.Entry
	for p, h := range files {
		entries = append(entries, static.Entry{Path: p, Hash: h, Size: sizes[p]})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	now := time.Now().UTC()
	u := &static.Upload{ID: static.NewUploadID(), Environment: e.ID, Resource: t.id, Entries: entries, Message: "Status page copy", By: "Kild status page", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	st, _, err := s.static.Commit(u, proj.ID)
	if err != nil {
		return fmt.Errorf("making the copy's file set: %w", err)
	}
	nr, err := static.WithState(r, st)
	if err != nil {
		return err
	}
	doc := *head.Document
	doc.Resources = maps.Clone(head.Document.Resources)
	doc.Resources[t.id] = nr
	return s.st.Tx(ctx, func(tx store.Tx) error {
		_, err := s.deploy.Create(ctx, tx, deploy.Request{Project: proj, Env: e, Doc: &doc, Revision: head.Number, Resource: t.id,
			Title: "Status page copy", Author: "Kild status page", Branch: "status-page"})
		return err
	})
}

// renderCopy draws the copy: the page at the site's root, its JSON, feed,
// font and the security headers the core page sends (_headers).
func (s *Server) renderCopy(ctx context.Context) ([]statuspage.File, string, error) {
	p, err := s.buildStatusPage(ctx)
	if err != nil {
		return nil, "", err
	}
	page := s.statusPageURL(ctx)
	o := s.statusOptions(time.Time{})
	o.Path, o.FeedURL, o.JSONURL = "", "/feed.atom", "/status.json"
	o.CopyStale = int(setPublishStale.Get(s.cfg, config.Instance) / time.Second)
	o.SubscribeURL = ""
	if l := s.subscriptions().Limits(); l.EmailConfigured && (l.EmailOn || l.WebhookOn) {
		o.SubscribeURL, o.SubEmail, o.SubWebhook = s.statusLink("subscribe", ""), l.EmailOn, l.WebhookOn
	}
	r, err := statuspage.Render(p, o)
	if err != nil {
		return nil, "", err
	}
	js, err := json.Marshal(p)
	if err != nil {
		return nil, "", err
	}
	feed, err := statuspage.Atom(p, page, 50)
	if err != nil {
		return nil, "", err
	}
	frame := "DENY"
	if setStatusEmbed.Get(s.cfg, config.Instance) {
		frame = ""
	}
	hdr := "/*\n  X-Content-Type-Options: nosniff\n  Referrer-Policy: strict-origin-when-cross-origin\n"
	if frame != "" {
		hdr += "  X-Frame-Options: " + frame + "\n"
	}
	hdr += "/index.html\n  Content-Security-Policy: " + r.CSP + frameAncestors(setStatusEmbed.Get(s.cfg, config.Instance)) + "\n  Cache-Control: no-cache\n" +
		"/\n  Content-Security-Policy: " + r.CSP + frameAncestors(setStatusEmbed.Get(s.cfg, config.Instance)) + "\n  Cache-Control: no-cache\n"
	files := []statuspage.File{
		{Path: "cal-sans.woff2", Data: statuspage.Font()},
		{Path: "status.json", Data: js},
		{Path: "feed.atom", Data: feed},
		{Path: "_headers", Data: []byte(hdr)},
		{Path: statuspage.IndexFile, Data: r.HTML},
	}
	return files, r.ETag + o.SubscribeURL + page, nil
}

// statusPageURL is where links in mail and feeds point: a ready custom
// domain of the copy's site, otherwise the page on this server.
func (s *Server) statusPageURL(ctx context.Context) string {
	def := notify.DashboardURL(s.cfg) + s.statusPath()
	if setPublishSite.Get(s.cfg, config.Instance) == "" {
		return def
	}
	return statuspage.PageURL(def, s.cachedDomains(ctx, false))
}

// cachedDomains are the copy site's domains with their readiness, probed at
// most every five minutes (or now, when fresh): ready means a valid
// certificate for the name is served there, so DNS points at a router.
func (s *Server) cachedDomains(ctx context.Context, fresh bool) []statuspage.DomainState {
	id := setPublishSite.Get(s.cfg, config.Instance)
	if id == "" {
		return nil
	}
	_, _, _, r, err := s.publishSite(ctx, id)
	if err != nil {
		return nil
	}
	var hosts []string
	hostsOf(&domain.Document{Resources: map[string]*domain.Resource{id: r}}, "", func(h string, _ hostOwner) { hosts = append(hosts, h) })
	sort.Strings(hosts)
	c := s.statusCache()
	var out []statuspage.DomainState
	for _, h := range hosts {
		if strings.HasPrefix(h, "*.") {
			continue
		}
		c.domMu.Lock()
		p, ok := c.domains[h]
		c.domMu.Unlock()
		if !ok || p.site != id || fresh || time.Since(p.at) > 5*time.Minute {
			p = domainProbe{at: time.Now(), site: id, st: s.probeDomain(ctx, h)}
			c.domMu.Lock()
			if c.domains == nil {
				c.domains = map[string]domainProbe{}
			}
			c.domains[h] = p
			c.domMu.Unlock()
		}
		out = append(out, p.st)
	}
	return out
}

// probeDomain checks one custom domain: a TLS handshake that verifies.
func (s *Server) probeDomain(ctx context.Context, host string) statuspage.DomainState {
	if p := s.statusCache().domainProbe; p != nil {
		return p(host)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	r := checks.Run(ctx, checks.Spec{Type: checks.Cert, Host: host, Port: 443}, checks.Options{Timeout: 5 * time.Second})
	st := statuspage.DomainState{Host: host, Ready: r.Up}
	if !r.Up {
		st.Step = "Not ready: " + r.Message + " Until it is, links keep the default address."
	}
	return st
}

// PublishView is the copy's settings card.
type PublishView struct {
	Site       *PublishSiteView        `json:"site,omitempty" doc:"The chosen static site; absent when none is chosen."`
	Error      string                  `json:"error,omitempty" doc:"Why the chosen site cannot be used, with the fix."`
	Domains    []PublishDomainView     `json:"domains" doc:"The site's custom domains and whether each is ready."`
	State      statuspage.PublishState `json:"state"`
	PageURL    string                  `json:"pageUrl" doc:"Where links in mail and feeds point: a ready custom domain, otherwise the page on this server."`
	StaleAfter int                     `json:"staleAfterSeconds"`
	Choices    []PublishSiteView       `json:"choices" doc:"Every static site on the instance."`
	PagePublic bool                    `json:"pagePublic" doc:"statuspage.page.enabled: the page on this server is public too."`
}

// PublishSiteView is a static site the copy can go to.
type PublishSiteView struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	ProjectID       string `json:"projectId"`
	ProjectName     string `json:"projectName"`
	EnvironmentID   string `json:"environmentId"`
	EnvironmentName string `json:"environmentName"`
	Protected       bool   `json:"protected" doc:"The site has an access policy: the copy is the page's protected mode."`
}

// PublishDomainView is one custom domain of the site.
type PublishDomainView struct {
	statuspage.DomainState
	Mode    string    `json:"mode,omitempty" enum:"auto,manual,none," doc:"auto: Kild writes the records (core/dns); manual or none: add them by hand."`
	Records []dns.Rec `json:"records,omitempty" doc:"The records to add by hand; names are relative to the zone (@: its apex)."`
	Message string    `json:"message,omitempty"`
}

func (s *Server) publishView(ctx context.Context, fresh bool) (*PublishView, error) {
	v := &PublishView{Domains: []PublishDomainView{}, Choices: []PublishSiteView{}, State: s.publisher().State(),
		StaleAfter: int(setPublishStale.Get(s.cfg, config.Instance) / time.Second), PagePublic: setStatusEnabled.Get(s.cfg, config.Instance)}
	projects, err := s.st.ListProjects(ctx, store.ProjectFilter{}, store.Page{Limit: 100_000})
	if err != nil {
		return nil, err
	}
	ids, names := make([]string, len(projects.Items)), map[string]string{}
	for i, p := range projects.Items {
		ids[i], names[p.ID] = p.ID, p.Name
	}
	envs, err := s.st.ListEnvironments(ctx, ids...)
	if err != nil {
		return nil, err
	}
	envIDs := make([]string, len(envs))
	for i, e := range envs {
		envIDs[i] = e.ID
	}
	heads, err := s.st.HeadDocuments(ctx, envIDs)
	if err != nil {
		return nil, err
	}
	chosen := setPublishSite.Get(s.cfg, config.Instance)
	for _, e := range envs {
		h := heads[e.ID]
		if h == nil || h.Document == nil {
			continue
		}
		for id, r := range h.Document.Resources {
			if r == nil || r.Kind != domain.KindStatic {
				continue
			}
			pol, _ := access.Of(r)
			sv := PublishSiteView{ID: id, Name: r.Name, ProjectID: e.ProjectID, ProjectName: names[e.ProjectID], EnvironmentID: e.ID, EnvironmentName: e.Name, Protected: pol.Protected}
			v.Choices = append(v.Choices, sv)
			if id == chosen {
				v.Site = &sv
			}
		}
	}
	sort.Slice(v.Choices, func(i, j int) bool {
		a, b := v.Choices[i], v.Choices[j]
		return a.ProjectName+a.EnvironmentName+a.Name < b.ProjectName+b.EnvironmentName+b.Name
	})
	if chosen != "" && v.Site == nil {
		v.Error = "The chosen static site " + chosen + " no longer exists. Pick another one, or clear statuspage.publish.site."
	}
	doms := s.cachedDomains(ctx, fresh)
	for _, d := range doms {
		dv := PublishDomainView{DomainState: d}
		if s.dnsOn() == nil {
			if st, err := s.dns.Status(ctx, d.Host, "", false); err == nil {
				dv.Mode, dv.Message = st.Mode, st.Message
				dv.Records = st.Fallback
				if st.Mode == "auto" {
					dv.Records = nil // Kild writes them
				}
			}
		}
		v.Domains = append(v.Domains, dv)
	}
	v.PageURL = statuspage.PageURL(notify.DashboardURL(s.cfg)+s.statusPath(), doms)
	return v, nil
}

func (s *Server) registerStatusPublish() {
	tags := []string{"Status page"}
	admin := func(ctx context.Context) error {
		p, err := me(ctx)
		if err != nil {
			return err
		}
		return s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance})
	}
	type statusPublishGetIn struct {
		Fresh bool `query:"fresh" doc:"Check the custom domains now instead of using the last check (at most five minutes old)."`
	}
	type statusPublishOut struct{ Body *PublishView }
	huma.Register(s.api, huma.Operation{OperationID: "get-status-publish", Method: http.MethodGet, Path: "/v1/status-page/publish", Tags: tags,
		Summary: "The status page's static copy (admins)", Description: "The chosen static site, its domains and whether each is ready, the last publish, and every static site that could take the copy. Choose with statuspage.publish.site."},
		func(ctx context.Context, in *statusPublishGetIn) (*statusPublishOut, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			v, err := s.publishView(ctx, in.Fresh)
			if err != nil {
				return nil, s.fail(err)
			}
			return &statusPublishOut{Body: v}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "publish-status-page", Method: http.MethodPost, Path: "/v1/status-page/publish", Tags: tags,
		Summary: "Publish the static copy now (admins)", Description: "Uploads the files the site lacks and switches to them at once; the old copy serves until the switch."},
		func(ctx context.Context, _ *empty) (*statusPublishOut, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if setPublishSite.Get(s.cfg, config.Instance) == "" {
				return nil, problem(http.StatusConflict, "no_site", "No static site chosen", "Pick one in Settings › Status page › Static copy, or kild config set statuspage.publish.site <static site id>.")
			}
			if err := s.publisher().Once(ctx, true); err != nil {
				return nil, problem(http.StatusBadGateway, "publish_failed", "The copy was not published", err.Error()+" The previous copy still serves.")
			}
			s.auditStatus(ctx, "statuspage.published", setPublishSite.Get(s.cfg, config.Instance))
			v, err := s.publishView(ctx, false)
			if err != nil {
				return nil, s.fail(err)
			}
			return &statusPublishOut{Body: v}, nil
		})
}

// auditStatus records an admin action on the status page.
func (s *Server) auditStatus(ctx context.Context, action, target string) {
	e := audit.Entry{Action: action, TargetKind: "status_page", TargetID: target}
	if err := audit.RecordWith(context.WithoutCancel(ctx), s.cfg, s.st, e); err != nil {
		s.log.Warn("audit", "action", action, "target", target, "err", err)
	}
}
