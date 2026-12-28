package api

// The Instances page (core/peers, D377), both sides of it:
//   - /v1/peers: the other Kilds this one knows, each admin's own access to
//     them, and watching them. Admins only.
//   - /v1/instance…: what the page of another Kild asks here, with a token
//     somebody here allowed (core/auth/peer.go, cors.go). Everybody sees what
//     they may see on this instance, never more.
// Live: peer.updated and peer.deleted on the instance topic, for admins.

import (
	"cmp"
	"context"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/monitors"
	"github.com/lu2000luk/kild/core/monitors/checks"
	"github.com/lu2000luk/kild/core/peers"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/tokens"
	"github.com/lu2000luk/kild/core/update"
)

func (s *Server) initPeers() {
	s.peers = peers.New(peers.Options{Store: s.st, Config: s.cfg, Logger: s.log.With("area", "peers"), Notify: lazyNotify{s}, Version: s.version,
		Self: s.instanceID, Name: func() string { return s.instanceName(context.Background()) }, Newest: s.newerKild,
		Checks: func() checks.Options { return s.obs2.monitors.CheckOptions() }, Publish: s.bus.PublishEphemeral})
}

func (s *Server) startPeers(ctx context.Context) {
	s.wg.Go(func() { s.peers.Start(ctx) })
}

// instanceID never changes while the server runs, and /v1/health is asked all the time.
func (s *Server) instanceID(ctx context.Context) string {
	if id, ok := s.instID.Load().(string); ok {
		return id
	}
	in, err := s.st.GetInstance(ctx)
	if err != nil {
		return ""
	}
	s.instID.Store(in.ID)
	return in.ID
}

func (s *Server) instanceName(ctx context.Context) string {
	if in, err := s.st.GetInstance(ctx); err == nil && in.Name != "" {
		return in.Name
	}
	return "Kild"
}

// newerKild is the newest release by this instance's own last check, when it is newer than version.
func (s *Server) newerKild(version string) (string, bool) {
	st := s.updates.Status(context.Background())
	v, ok := update.ParseVersion(version)
	if !ok || st.Latest == nil {
		return "", false
	}
	n, ok := update.ParseVersion(st.Latest.Version)
	return st.Latest.Version, ok && n.Compare(v) > 0
}

type healthOut struct {
	Body struct {
		Status   string `json:"status"`
		Version  string `json:"version"`
		Instance string `json:"instance,omitempty" doc:"This instance's id. Not a secret."`
	}
}

// InstanceUpdate is whether a newer Kild is out for an instance.
type InstanceUpdate struct {
	Available bool   `json:"available"`
	Latest    string `json:"latest,omitempty"`
	Ready     bool   `json:"ready" doc:"It can be installed from the dashboard; otherwise GET /v1/admin/update says why not."`
}

// InstanceInfo says which Kild this is.
type InstanceInfo struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Address      string          `json:"address,omitempty" doc:"server.public_url."`
	Version      string          `json:"version"`
	Architecture string          `json:"architecture"`
	Admin        bool            `json:"admin" doc:"You may see the doctor and the update status here."`
	MayUpdate    bool            `json:"mayUpdate" doc:"You, with this token, may install updates here."`
	Update       *InstanceUpdate `json:"update,omitempty" doc:"Admins only."`
}

func (s *Server) instanceInfo(ctx context.Context, p *auth.Principal) InstanceInfo {
	out := InstanceInfo{ID: s.instanceID(ctx), Name: s.instanceName(ctx), Address: s.publicURL(), Version: s.version, Architecture: runtime.GOARCH,
		Admin: authz.Admin(p, authz.Read), MayUpdate: authz.Admin(p, authz.Update)}
	if out.Admin {
		st := s.updates.Status(ctx)
		out.Update = &InstanceUpdate{Available: st.Available, Ready: st.Dashboard.Enabled}
		if st.Latest != nil {
			out.Update.Latest = st.Latest.Version
		}
	}
	return out
}

// InstanceAlert is one open alert, with where it is.
type InstanceAlert struct {
	ID              string    `json:"id" doc:"The monitor."`
	Name            string    `json:"name"`
	State           string    `json:"state" enum:"firing,resolving"`
	Since           time.Time `json:"since"`
	Message         string    `json:"message,omitempty"`
	Acknowledged    bool      `json:"acknowledged,omitempty"`
	Silenced        bool      `json:"silenced,omitempty"`
	ProjectID       string    `json:"projectId"`
	ProjectName     string    `json:"projectName"`
	EnvironmentID   string    `json:"environmentId,omitempty"`
	EnvironmentName string    `json:"environmentName,omitempty"`
	ServiceID       string    `json:"serviceId,omitempty"`
}

// InstanceAlerts is what is wrong on an instance, as one person sees it.
type InstanceAlerts struct {
	Items    []InstanceAlert `json:"items" nullable:"false" doc:"Newest first."`
	Total    int             `json:"total" doc:"Items is cut at peers.alerts.max."`
	Projects int             `json:"projects" doc:"Projects you may see."`
	Services int             `json:"services" doc:"Services, databases and the rest in them."`
}

// InstanceHit is a project or a service found by name.
type InstanceHit struct {
	Kind            string `json:"kind" doc:"project, or the kind of the resource."`
	ID              string `json:"id"`
	Name            string `json:"name"`
	ProjectID       string `json:"projectId"`
	ProjectName     string `json:"projectName"`
	EnvironmentID   string `json:"environmentId,omitempty"`
	EnvironmentName string `json:"environmentName,omitempty"`
}

var setInstanceAlerts = config.NewInt("peers.alerts.max", 200, config.GroupOf("Instances"),
	config.Desc("Alerts per instance", "Most open alerts this instance hands to an Instances page at once. The number of all of them is always right."),
	config.Range(1, 5000), config.IsAdvanced())

// ofPeer: p came with a token that was made for another Kild's Instances page.
func ofPeer(p *auth.Principal) bool {
	return p.Token != nil && p.Token.Source == domain.SourcePeer
}

// seenBy is everything p may see on this instance: a few queries, whatever its size.
func (s *Server) seenBy(ctx context.Context, p *auth.Principal) (map[string]*domain.Project, []*domain.Environment, error) {
	if !authz.CredentialMay(p, authz.Read, authz.KindProject) {
		return nil, nil, problem(http.StatusForbidden, "token_limited", "This token may not do this", "It is limited to scopes that do not include seeing projects. Use one with the scope project:read.")
	}
	projects, envs := map[string]*domain.Project{}, []*domain.Environment{}
	page := store.Page{Limit: 500}
	for {
		ps, es, next, err := s.visibleProjects(ctx, p, "", page)
		if err != nil {
			return nil, nil, err
		}
		for _, pr := range ps {
			projects[pr.ID] = pr
		}
		envs = append(envs, es...)
		if next == "" {
			return projects, envs, nil
		}
		page.After = next
	}
}

func (s *Server) instanceAlerts(ctx context.Context, p *auth.Principal) (*InstanceAlerts, error) {
	projects, envs, err := s.seenBy(ctx, p)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, e := range envs {
		names[e.ID] = e.Name
	}
	out := &InstanceAlerts{Items: []InstanceAlert{}, Projects: len(projects)}
	if out.Services, err = s.index.count(ctx, names); err != nil {
		return nil, err
	}
	ms, err := s.obs2.monitors.List(ctx, "")
	if err != nil {
		return nil, err
	}
	now := time.Now()
	for _, m := range ms {
		pr := projects[m.ProjectID]
		if pr == nil || m.State == nil || m.State.State != monitors.StateFiring && m.State.State != monitors.StateResolving {
			continue
		}
		if t := p.Token; t != nil && t.EnvironmentID != "" && m.EnvironmentID != t.EnvironmentID {
			continue
		}
		since := m.State.FiredAt
		if since.IsZero() {
			since = m.State.Since
		}
		out.Items = append(out.Items, InstanceAlert{ID: m.ID, Name: m.Name, State: m.State.State, Since: since, Message: m.State.Message, Acknowledged: m.State.AckBy != "",
			Silenced: m.State.SilencedUntil.After(now), ProjectID: pr.ID, ProjectName: pr.Name, EnvironmentID: m.EnvironmentID, EnvironmentName: names[m.EnvironmentID], ServiceID: m.ServiceID})
	}
	slices.SortFunc(out.Items, func(a, b InstanceAlert) int { return cmp.Or(b.Since.Compare(a.Since), strings.Compare(a.ID, b.ID)) })
	out.Total = len(out.Items)
	out.Items = out.Items[:min(out.Total, setInstanceAlerts.Get(s.cfg, config.Instance))]
	return out, nil
}

func (s *Server) instanceSearch(ctx context.Context, p *auth.Principal, q string, limit int) ([]InstanceHit, error) {
	projects, envs, err := s.seenBy(ctx, p)
	if err != nil {
		return nil, err
	}
	q = strings.ToLower(strings.TrimSpace(q))
	hits := []InstanceHit{}
	if q == "" {
		return hits, nil
	}
	has := func(name string) bool { return strings.Contains(strings.ToLower(name), q) }
	for _, pr := range projects {
		if has(pr.Name) {
			hits = append(hits, InstanceHit{Kind: "project", ID: pr.ID, Name: pr.Name, ProjectID: pr.ID, ProjectName: pr.Name})
		}
	}
	ids := make([]string, len(envs))
	for i, e := range envs {
		ids[i] = e.ID
	}
	heads, err := s.st.HeadDocuments(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, e := range envs {
		rev, pr := heads[e.ID], projects[e.ProjectID]
		if rev == nil || rev.Document == nil || pr == nil {
			continue
		}
		for id, r := range rev.Document.Resources {
			if has(r.Name) || has(r.Hostname) {
				hits = append(hits, InstanceHit{Kind: string(r.Kind), ID: id, Name: r.Name, ProjectID: pr.ID, ProjectName: pr.Name, EnvironmentID: e.ID, EnvironmentName: e.Name})
			}
		}
	}
	rank := func(h InstanceHit) int { // the name itself, then its beginning, then projects
		n := strings.ToLower(h.Name)
		switch {
		case n == q:
			return 0
		case strings.HasPrefix(n, q):
			return 1
		case h.Kind == "project":
			return 2
		}
		return 3
	}
	slices.SortFunc(hits, func(a, b InstanceHit) int {
		return cmp.Or(rank(a)-rank(b), strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), strings.Compare(a.ID, b.ID))
	})
	return hits[:min(len(hits), limit)], nil
}

// AllowedOrigin is another Kild that somebody here gave access to this one.
type AllowedOrigin struct {
	Origin string                `json:"origin" doc:"The address of its dashboard. Browsers may ask this instance from there."`
	People []AllowedOriginPerson `json:"people" nullable:"false"`
}

// AllowedOriginPerson is one person's access from there.
type AllowedOriginPerson struct {
	UserID     string     `json:"userId"`
	Name       string     `json:"name"`
	TokenID    string     `json:"tokenId"`
	Scopes     []string   `json:"scopes" nullable:"false"`
	CreatedAt  time.Time  `json:"createdAt"`
	ExpiresAt  time.Time  `json:"expiresAt"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty"`
}

func (s *Server) allowedOrigins(ctx context.Context) ([]AllowedOrigin, error) {
	list, err := s.p2.tokens.PeerAccesses(ctx)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	out := []AllowedOrigin{}
	for _, a := range list { // sorted by origin
		t := a.Token
		if _, ok := names[t.UserID]; !ok {
			names[t.UserID] = t.UserID
			if u, err := s.st.GetUser(ctx, t.UserID); err == nil {
				names[t.UserID] = cmp.Or(u.Name, u.Email)
			}
		}
		if n := len(out); n == 0 || out[n-1].Origin != a.Origin {
			out = append(out, AllowedOrigin{Origin: a.Origin})
		}
		o := &out[len(out)-1]
		o.People = append(o.People, AllowedOriginPerson{UserID: t.UserID, Name: names[t.UserID], TokenID: t.ID, Scopes: t.Scopes, CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt, LastUsedAt: t.LastUsedAt})
	}
	return out, nil
}

// PeerView is another instance on the page, with your own access to it.
type PeerView struct {
	Peer   *peers.Peer  `json:"peer"`
	Access peers.Access `json:"access"`
	SeenAt time.Time    `json:"seenAt,omitzero" doc:"When this server last asked it, since it started."`
	Ms     int64        `json:"ms,omitempty" doc:"How long that answer took."`
	Main   bool         `json:"main,omitempty" doc:"People sign in here with their account there (GET /v1/peers/main)."`
	SignIn string       `json:"signIn,omitempty" enum:"offered,on,left" doc:"People sign in there with their account here (GET /v1/peers/issuer). offered: a setup code waits to be entered there. on: they do, so <url>/v1/peers/signin/start?to=<path> opens it without a password. left: it stopped using this sign-in."`
}

func (s *Server) peerView(p *peers.Peer, a peers.Access) PeerView {
	c := *p
	c.Probes = slices.Clone(p.Probes)
	for i := range c.Probes {
		c.Probes[i].Token = ""
	}
	if c.Probes == nil {
		c.Probes = []peers.Probe{}
	}
	if a.Scopes == nil {
		a.Scopes = []string{}
	}
	seen, _ := s.peers.Seen(p.ID)
	return PeerView{Peer: &c, Access: a, SeenAt: seen.At, Ms: seen.Ms}
}

func (s *Server) registerPeers() {
	s.registerInstance()
	tags := []string{"Instances"}
	type peerPath struct {
		ID string `path:"id" doc:"The instance on the page (peer_…)."`
	}
	type peerOut struct{ Body PeerView }
	show := func(ctx context.Context, user string, p *peers.Peer, err error) (*peerOut, error) {
		if err != nil {
			return nil, s.fail(err)
		}
		acc, err := s.peers.Accesses(ctx, user)
		if err != nil {
			return nil, s.fail(err)
		}
		mark, err := s.peerSignIns(ctx)
		if err != nil {
			return nil, s.fail(err)
		}
		v := s.peerView(p, acc[p.ID])
		mark(&v)
		return &peerOut{v}, nil
	}

	type peerListOut struct {
		Body struct {
			Enabled bool         `json:"enabled" doc:"peers.enabled."`
			Self    InstanceInfo `json:"self" doc:"This instance, always the first card."`
			Items   []PeerView   `json:"items" nullable:"false"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-peers", Method: http.MethodGet, Path: "/v1/peers", Tags: tags,
		Summary: "Your Kild instances (admins)",
		Description: "The other instances on the Instances page, what this server last saw of each, and your own access to it. The page asks each instance itself, with the token from GET /v1/peers/{id}/token. " +
			"Live: peer.updated and peer.deleted on the instance topic."},
		func(ctx context.Context, _ *empty) (*peerListOut, error) {
			p, err := s.instanceAdmin(ctx, authz.Read)
			if err != nil {
				return nil, s.fail(err)
			}
			list, err := s.peers.List(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			acc, err := s.peers.Accesses(ctx, p.User.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			mark, err := s.peerSignIns(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &peerListOut{}
			out.Body.Enabled, out.Body.Self, out.Body.Items = peers.SetEnabled.Get(s.cfg, config.Instance), s.instanceInfo(ctx, p), []PeerView{}
			for _, x := range list {
				v := s.peerView(x, acc[x.ID])
				mark(&v)
				out.Body.Items = append(out.Body.Items, v)
			}
			return out, nil
		})

	type peerLookIn struct {
		Body struct {
			Address string `json:"address" minLength:"1" maxLength:"500" doc:"Where you open its dashboard."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "look-at-peer", Method: http.MethodPost, Path: "/v1/peers/look", Tags: tags,
		Summary: "Which Kild is at an address", Description: "Asks it from this server and keeps nothing. When something is wrong the answer says what, and how to fix it."},
		func(ctx context.Context, in *peerLookIn) (*struct{ Body *peers.Found }, error) {
			if _, err := s.instanceAdmin(ctx, authz.Manage); err != nil {
				return nil, s.fail(err)
			}
			f, err := s.peers.Look(ctx, in.Body.Address)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *peers.Found }{f}, nil
		})

	type peerAddIn struct {
		Body struct {
			Address string `json:"address" minLength:"1" maxLength:"500"`
			Name    string `json:"name,omitempty" maxLength:"60" doc:"Empty: its address, and what it calls itself once somebody signed in there."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "add-peer", Method: http.MethodPost, Path: "/v1/peers", Tags: tags, DefaultStatus: http.StatusCreated,
		Summary: "Put another instance on the page", Description: "Nobody has access to it yet: everybody signs in there themselves (POST /v1/peers/{id}/link)."},
		func(ctx context.Context, in *peerAddIn) (*peerOut, error) {
			p, err := s.instanceAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			x, err := s.peers.Add(ctx, p.User.ID, in.Body.Address, in.Body.Name)
			if err == nil {
				s.auditQuiet(ctx, audit.Entry{Action: "peer.added", TargetKind: "peer", TargetID: x.ID, TargetName: x.Name, After: map[string]any{"url": x.URL, "instanceId": x.InstanceID}})
			}
			return show(ctx, p.User.ID, x, err)
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-peer", Method: http.MethodGet, Path: "/v1/peers/{id}", Tags: tags, Summary: "One other instance"},
		func(ctx context.Context, in *peerPath) (*peerOut, error) {
			p, err := s.instanceAdmin(ctx, authz.Read)
			if err != nil {
				return nil, s.fail(err)
			}
			x, err := s.peers.Get(ctx, in.ID)
			return show(ctx, p.User.ID, x, err)
		})

	type peerRenameIn struct {
		ID   string `path:"id"`
		Body struct {
			Name string `json:"name" maxLength:"60" doc:"Empty: what it calls itself, or its address while you are not signed in there."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "rename-peer", Method: http.MethodPatch, Path: "/v1/peers/{id}", Tags: tags, Summary: "Name another instance", Description: "Here only. The instance keeps its own name."},
		func(ctx context.Context, in *peerRenameIn) (*peerOut, error) {
			p, err := s.instanceAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			x, err := s.peers.Rename(ctx, in.ID, p.User.ID, in.Body.Name)
			if err == nil {
				s.auditQuiet(ctx, audit.Entry{Action: "peer.renamed", TargetKind: "peer", TargetID: x.ID, TargetName: x.Name, After: map[string]any{"name": x.Name}})
			}
			return show(ctx, p.User.ID, x, err)
		})

	type peerRemoveIn struct {
		ID      string `path:"id"`
		Confirm string `query:"confirm" doc:"Its name on the page."`
	}
	type peerRemoveOut struct {
		Body struct {
			Left []peers.Left `json:"left" nullable:"false" doc:"Access over there that could not be revoked, and where each person does it by hand."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "remove-peer", Method: http.MethodDelete, Path: "/v1/peers/{id}", Tags: tags,
		Summary: "Take an instance off the page", Description: "Gives everybody's access to it back, stops signing people in there with their account here (DELETE /v1/peers/{id}/signin), and stops watching it. Also works when it does not answer. The instance itself is not touched. Needs confirm=<name>."},
		func(ctx context.Context, in *peerRemoveIn) (*peerRemoveOut, error) {
			if _, err := s.instanceAdmin(ctx, authz.Manage); err != nil {
				return nil, s.fail(err)
			}
			x, err := s.peers.Get(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Confirm != x.Name {
				return nil, problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required",
					"Everybody here loses their access to "+x.Name+", nobody signs in there with their account here any more, and nobody is told when it is silent. The instance itself keeps running. Repeat the request with ?confirm="+url.QueryEscape(x.Name)+".")
			}
			if err := s.issuer.Stop(context.WithoutCancel(ctx), in.ID, x.Name); err != nil && codeOf(s.fail(err)) != "no_sign_in" {
				return nil, s.fail(err)
			}
			x, left, err := s.peers.Remove(context.WithoutCancel(ctx), in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditQuiet(ctx, audit.Entry{Action: "peer.removed", TargetKind: "peer", TargetID: x.ID, TargetName: x.Name, Before: map[string]any{"url": x.URL}, Meta: map[string]any{"left": len(left)}})
			out := &peerRemoveOut{}
			out.Body.Left = left
			return out, nil
		})

	type peerLinkOut struct{ Body peers.Linking }
	huma.Register(s.api, huma.Operation{OperationID: "link-peer", Method: http.MethodPost, Path: "/v1/peers/{id}/link", Tags: tags,
		Summary: "Sign in on another instance", Description: "Answers with a code and the address where you allow it on the other instance, signed in as yourself there. Then ask GET until its state is done. " +
			"What you allow is yours alone, and the other instance lets the browser ask it from the address you use this one at."},
		func(ctx context.Context, in *peerPath) (*peerLinkOut, error) {
			p, err := s.instanceAdmin(ctx, authz.Manage)
			if err == nil {
				err = tokens.CanMint(p, time.Time{}) // it gives access to another instance, so not with a limited token
			}
			if err != nil {
				return nil, s.fail(err)
			}
			l, err := s.peers.StartLink(ctx, in.ID, p.User.ID, cmp.Or(requestFrom(ctx).Header.Get("Origin"), s.publicURL()))
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditQuiet(ctx, audit.Entry{Action: "peer.sign_in", TargetKind: "peer", TargetID: in.ID})
			return &peerLinkOut{*l}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "get-peer-link", Method: http.MethodGet, Path: "/v1/peers/{id}/link", Tags: tags, Summary: "How your sign-in is going"},
		func(ctx context.Context, in *peerPath) (*peerLinkOut, error) {
			p, err := s.instanceAdmin(ctx, authz.Read)
			if err != nil {
				return nil, s.fail(err)
			}
			return &peerLinkOut{s.peers.Link(in.ID, p.User.ID)}, nil
		})

	type peerAskedIn struct {
		Code   string `query:"code" maxLength:"40" doc:"The code, as the approval page shows it."`
		Origin string `header:"Origin" doc:"Set by the browser: the address of the page that asks."`
	}
	type peerAskedOut struct {
		AllowOrigin  string `header:"Access-Control-Allow-Origin"`
		CacheControl string `header:"Cache-Control"`
		Body         struct {
			Asked bool `json:"asked" doc:"Whether somebody here started a sign-in to the Kild at the address that asks, and it waits with this code."`
		}
	}
	// The one answer any page may read: it says nothing to whoever does not know the code already.
	huma.Register(s.api, huma.Operation{OperationID: "peer-sign-in-asked", Method: http.MethodGet, Path: "/v1/peers/asked", Tags: tags, Security: public,
		Summary: "Did this Kild start that sign-in?", Description: "Public. The page where somebody allows another Kild's sign-in asks this from the browser, at the address the sign-in claims to come from, and lets nobody allow what that Kild did not start. No cookie or token is looked at."},
		func(_ context.Context, in *peerAskedIn) (*peerAskedOut, error) {
			out := &peerAskedOut{AllowOrigin: "*", CacheControl: "no-store"}
			out.Body.Asked = s.peers.Asked(in.Code, in.Origin)
			return out, nil
		})

	type peerTokenOut struct {
		CacheControl string `header:"Cache-Control"`
		Body         *peers.Token
	}
	// Tagged Tokens, which keeps it from the assistant and from MCP (mcpNeverTags).
	huma.Register(s.api, huma.Operation{OperationID: "get-peer-token", Method: http.MethodGet, Path: "/v1/peers/{id}/token", Tags: []string{"Tokens"},
		Summary: "Your own token for another instance", Description: "For the browser's memory or the CLI, never to store. It reaches only what the Instances page needs over there. Before you send it, compare instanceId with the instance in that Kild's GET /v1/health."},
		func(ctx context.Context, in *peerPath) (*peerTokenOut, error) {
			p, err := s.instanceAdmin(ctx, authz.Manage)
			if err == nil {
				err = tokens.CanMint(p, time.Time{})
			}
			if err != nil {
				return nil, s.fail(err)
			}
			t, err := s.peers.Token(ctx, in.ID, p.User.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &peerTokenOut{CacheControl: "no-store", Body: t}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "check-peer", Method: http.MethodPost, Path: "/v1/peers/{id}/check", Tags: tags,
		Summary: "Ask an instance now", Description: "From this server, which may see it when your browser does not. A silent instance is no error here: peer.state says why."},
		func(ctx context.Context, in *peerPath) (*peerOut, error) {
			p, err := s.instanceAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			x, err := s.peers.Check(ctx, in.ID)
			return show(ctx, p.User.ID, x, err)
		})

	type peerWatchIn struct {
		ID   string `path:"id"`
		Body struct {
			Watch bool `json:"watch"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "watch-peer", Method: http.MethodPut, Path: "/v1/peers/{id}/watch", Tags: tags,
		Summary: "Watch an instance from here", Description: "This server asks it every peers.watch.interval and tells people when it is silent for peers.down_after, when it is back, and when a newer Kild is out for it (peer.down, peer.up and peer.update_available in the notification settings)."},
		func(ctx context.Context, in *peerWatchIn) (*peerOut, error) {
			p, err := s.instanceAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			x, err := s.peers.SetWatch(ctx, in.ID, in.Body.Watch)
			if err == nil {
				s.auditQuiet(ctx, audit.Entry{Action: "peer.watch", TargetKind: "peer", TargetID: x.ID, TargetName: x.Name, After: map[string]any{"watch": x.Watch}})
			}
			return show(ctx, p.User.ID, x, err)
		})

	type peerProbeIn struct {
		ID   string `path:"id"`
		Body struct {
			Token string `json:"token" minLength:"1" maxLength:"400" doc:"kpr_…, shown once when the probe is created over there."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "add-peer-probe", Method: http.MethodPost, Path: "/v1/peers/{id}/probes", Tags: tags,
		Summary: "Run a project's uptime checks from here", Description: "Create a probe in the project over there (Monitors, Probes) and paste its token. This server then runs those checks on public addresses and reports the results to that instance, which alerts. Also turns watching on."},
		func(ctx context.Context, in *peerProbeIn) (*peerOut, error) {
			p, err := s.instanceAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			x, err := s.peers.AddProbe(ctx, in.ID, in.Body.Token)
			if err == nil {
				s.auditQuiet(ctx, audit.Entry{Action: "peer.probe.added", TargetKind: "peer", TargetID: x.ID, TargetName: x.Name})
			}
			return show(ctx, p.User.ID, x, err)
		})
	type peerProbePath struct {
		ID      string `path:"id"`
		ProbeID string `path:"probeId"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "remove-peer-probe", Method: http.MethodDelete, Path: "/v1/peers/{id}/probes/{probeId}", Tags: tags,
		Summary: "Stop running a project's checks from here", Description: "The probe over there says it is silent until somebody deletes it there."},
		func(ctx context.Context, in *peerProbePath) (*peerOut, error) {
			p, err := s.instanceAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			x, err := s.peers.RemoveProbe(ctx, in.ID, in.ProbeID)
			if err == nil {
				s.auditQuiet(ctx, audit.Entry{Action: "peer.probe.removed", TargetKind: "peer", TargetID: x.ID, TargetName: x.Name})
			}
			return show(ctx, p.User.ID, x, err)
		})
}

// registerInstance: what this instance says about itself.
func (s *Server) registerInstance() {
	tags := []string{"Instances"}
	type instanceOut struct{ Body InstanceInfo }
	huma.Register(s.api, huma.Operation{OperationID: "get-instance", Method: http.MethodGet, Path: "/v1/instance", Tags: tags,
		Summary: "Which Kild this is", Description: "Its name, address and version; for admins also whether a newer one is out."},
		func(ctx context.Context, _ *empty) (*instanceOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if !authz.CredentialMay(p, authz.Read, authz.KindInstance) {
				return nil, s.fail(tokenMay(p, authz.Read))
			}
			return &instanceOut{s.instanceInfo(ctx, p)}, nil
		})

	type instanceNameIn struct {
		Body struct {
			Name string `json:"name" minLength:"1" maxLength:"60" doc:"Shown in the top bar and on other instances' pages, like Frankfurt."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "name-instance", Method: http.MethodPatch, Path: "/v1/instance", Tags: tags, Summary: "Name this instance (admins)"},
		func(ctx context.Context, in *instanceNameIn) (*instanceOut, error) {
			p, err := s.instanceAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			name, before := strings.Join(strings.Fields(in.Body.Name), " "), ""
			if name == "" {
				return nil, problem(http.StatusUnprocessableEntity, "invalid", "It needs a name", "The name is only spaces. Type at least one letter, like the city the server is in.")
			}
			err = s.st.Tx(store.WithActor(ctx, p.User.ID), func(tx store.Tx) error {
				x, err := tx.GetInstance(ctx)
				if err != nil {
					return err
				}
				before, x.Name = x.Name, name
				return tx.UpdateInstance(ctx, x)
			})
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditQuiet(ctx, audit.Entry{Action: "instance.renamed", TargetKind: "instance", TargetID: s.instanceID(ctx), TargetName: name, Before: map[string]any{"name": before}, After: map[string]any{"name": name}})
			return &instanceOut{s.instanceInfo(ctx, p)}, nil
		})

	type instanceAlertsOut struct{ Body *InstanceAlerts }
	huma.Register(s.api, huma.Operation{OperationID: "list-instance-alerts", Method: http.MethodGet, Path: "/v1/instance/alerts", Tags: tags,
		Summary: "What is wrong on this instance", Description: "Open alerts (firing, or about to resolve) of every project you may see, newest first, and how much there is to see."},
		func(ctx context.Context, _ *empty) (*instanceAlertsOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out, err := s.instanceAlerts(ctx, p)
			if err != nil {
				return nil, s.fail(err)
			}
			return &instanceAlertsOut{out}, nil
		})

	type instanceSearchIn struct {
		Q     string `query:"q" maxLength:"200"`
		Limit int    `query:"limit" minimum:"1" maximum:"100" default:"20"`
	}
	type instanceSearchOut struct {
		Body struct {
			Items []InstanceHit `json:"items" nullable:"false"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "search-instance", Method: http.MethodGet, Path: "/v1/instance/search", Tags: tags,
		Summary: "Find projects and services by name", Description: "Among the projects you may see; the best match first."},
		func(ctx context.Context, in *instanceSearchIn) (*instanceSearchOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &instanceSearchOut{}
			if out.Body.Items, err = s.instanceSearch(ctx, p, in.Q, in.Limit); err != nil {
				return nil, s.fail(err)
			}
			return out, nil
		})

	type originsOut struct {
		Body struct {
			Items []AllowedOrigin `json:"items" nullable:"false"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-allowed-origins", Method: http.MethodGet, Path: "/v1/instance/allowed-origins", Tags: tags,
		Summary: "Which other Kilds may see this one (admins)", Description: "Everybody here who signed in from the Instances page of another Kild, by its address. An address is allowed as long as one of these accesses works."},
		func(ctx context.Context, _ *empty) (*originsOut, error) {
			if _, err := s.instanceAdmin(ctx, authz.Read); err != nil {
				return nil, s.fail(err)
			}
			out := &originsOut{}
			var err error
			if out.Body.Items, err = s.allowedOrigins(ctx); err != nil {
				return nil, s.fail(err)
			}
			return out, nil
		})

	type originCutIn struct {
		Origin  string `query:"origin" required:"true" maxLength:"300"`
		Confirm bool   `query:"confirm" doc:"true, to confirm."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "remove-allowed-origin", Method: http.MethodDelete, Path: "/v1/instance/allowed-origins", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Cut another Kild off (admins)", Description: "Revokes everybody's access that was given to that address, at once. For an instance that was taken over, or one you no longer use. Needs confirm=true."},
		func(ctx context.Context, in *originCutIn) (*empty, error) {
			if _, err := s.instanceAdmin(ctx, authz.Manage); err != nil {
				return nil, s.fail(err)
			}
			if !in.Confirm {
				return nil, problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required",
					"Everybody who sees this instance on the page of "+in.Origin+" is signed out there and has to sign in again to see it. Repeat the request with ?confirm=true.")
			}
			in.Origin = cmp.Or(tokens.PeerOrigin(in.Origin), in.Origin)         // as somebody types it in a hurry
			n, err := s.p2.tokens.CutOff(context.WithoutCancel(ctx), in.Origin) // a closed tab does not leave half of them
			s.peerPages.forget()
			if err != nil {
				return nil, s.fail(err)
			}
			if n == 0 {
				return nil, problem(http.StatusNotFound, "not_found", "It has no access here", "Nobody's access from this address works any more, so there was nothing to cut off.")
			}
			s.auditQuiet(ctx, audit.Entry{Action: "peer.cut_off", TargetKind: "origin", TargetID: in.Origin, TargetName: in.Origin, Meta: map[string]any{"ended": n}})
			return nil, nil
		})
}
