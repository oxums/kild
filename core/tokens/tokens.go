// Package tokens is Kild's API token lifecycle beyond core/auth's basics:
// token types (personal, project, deploy, federated), rotation with a grace
// period, and short-lived federated tokens exchanged for OIDC tokens from
// CI providers under trust rules (docs/11-platform-core.md "Tokens").
package tokens

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
)

const day = 24 * time.Hour

func ms(d time.Duration) float64 { return float64(d / time.Millisecond) }

var (
	setProjectMax = config.NewDuration("tokens.project.max_lifetime", 365*day,
		config.Desc("Project token maximum lifetime", "The longest expiry a project token may be given (auth.token.max_lifetime still caps every token)."),
		config.UnitOf("ms"), config.Range(ms(time.Hour), ms(3650*day)))
	setDeployMax = config.NewDuration("tokens.deploy.max_lifetime", 365*day,
		config.Desc("Deploy token maximum lifetime", "The longest expiry a deploy token may be given (auth.token.max_lifetime still caps every token)."),
		config.UnitOf("ms"), config.Range(ms(time.Hour), ms(3650*day)))
	setMaxPerUser = config.NewInt("tokens.max_per_user", 200,
		config.Desc("Active tokens per person", "How many unrevoked, unexpired personal, project and deploy tokens one person may hold. Federated tokens don't count."),
		config.Range(1, 100_000))
	setFedDefaultTTL = config.NewDuration("tokens.federated.default_ttl", 15*time.Minute,
		config.Desc("Federated token lifetime", "How long a token exchanged for an OIDC token lives when its trust rule sets no lifetime."),
		config.UnitOf("ms"), config.Range(ms(time.Minute), ms(day)))
	setFedMaxTTL = config.NewDuration("tokens.federated.max_ttl", time.Hour,
		config.Desc("Federated token maximum lifetime", "The longest lifetime a trust rule may give the tokens it issues."),
		config.UnitOf("ms"), config.Range(ms(time.Minute), ms(day)))
	setGrace = config.NewDuration("tokens.rotate.grace", time.Hour,
		config.Desc("Rotation grace period", "How long the old secret keeps working after a token is rotated, when the request names no grace period. 0 stops it at once."),
		config.UnitOf("ms"), config.Range(0, ms(30*day)))
	setMaxGrace = config.NewDuration("tokens.rotate.max_grace", 7*day,
		config.Desc("Longest rotation grace period", "The longest grace period a rotation may ask for."),
		config.UnitOf("ms"), config.Range(0, ms(30*day)))
	setInterval = config.NewDuration("tokens.maintenance.interval", time.Hour,
		config.Desc("Token maintenance interval", "How often expired tokens are pruned and expiry warnings are sent."),
		config.UnitOf("ms"), config.Range(ms(10*time.Second), ms(day)), config.IsAdvanced())
	setFedRetention = config.NewDuration("tokens.prune.federated_after", day,
		config.Desc("Keep expired federated tokens", "Federated tokens are deleted this long after they expire or are revoked."),
		config.UnitOf("ms"), config.Range(0, ms(90*day)), config.IsAdvanced())
	setRetention = config.NewDuration("tokens.prune.after", 30*day,
		config.Desc("Keep expired tokens", "Expired or revoked personal, project and deploy tokens stay listed (greyed out) this long, then are deleted."),
		config.UnitOf("ms"), config.Range(0, ms(3650*day)))
	setWarnDays = config.NewInt("tokens.expiry.warn_days", 7,
		config.Desc("Expiry warning", "Days before a token expires that its owner gets a token.expiring notification (once per token). 0 turns warnings off."),
		config.UnitOf("days"), config.Range(0, 365))
)

// Record kinds this package owns.
const (
	KindTrust  = "token.trust"
	kindWarned = "token.warned" // dedup of expiry warnings: ID = token id
)

// Options wire a Service.
type Options struct {
	Store  store.Store
	Config *config.Resolver
	Auth   *auth.Service
	Authz  *authz.Authorizer // binding checks; nil: authz.New(Store)
	Notify notify.Sender     // token.expiring warnings; nil: none sent
	Logger *slog.Logger
	Now    func() time.Time // tests
}

// Service manages tokens and trust rules.
type Service struct {
	st     store.Store
	cfg    *config.Resolver
	auth   *auth.Service
	authz  *authz.Authorizer
	notify notify.Sender
	log    *slog.Logger
	now    func() time.Time

	provMu     sync.Mutex
	providers  map[string]providerEntry // OIDC issuer → discovery + key set
	rateMu     sync.Mutex
	rates      map[string]*window    // exchange attempts per address
	codeMisses map[string]*window    // unknown CLI sign-in codes per person (device.go)
	polls      map[string]*pollState // device_code polls per user code (device.go)
	client     func() *http.Client
}

func New(o Options) *Service {
	if o.Config == nil {
		o.Config = config.NewResolver(nil, nil)
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Authz == nil && o.Store != nil {
		o.Authz = authz.New(o.Store)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	s := &Service{st: o.Store, cfg: o.Config, auth: o.Auth, authz: o.Authz, notify: o.Notify, log: o.Logger.With("area", "tokens"),
		now: o.Now, providers: map[string]providerEntry{}, rates: map[string]*window{}}
	s.client = s.outboundClient
	return s
}

// SetNotifier sets where expiry warnings go (the notify service is built after this one).
func (s *Service) SetNotifier(n notify.Sender) { s.notify = n }

// ---- creation ----

// CreateInput describes a new personal, project or deploy token.
type CreateInput struct {
	Type          domain.TokenType
	Name          string
	ProjectID     string // project tokens: bind to the whole project
	EnvironmentID string // project and deploy tokens: bind to one environment
	Scopes        []string
	ExpiresAt     time.Time
}

// Create makes a token for the caller after checking the type's rules and
// the caller's rights on the binding. The secret is returned once.
func (s *Service) Create(ctx context.Context, p *auth.Principal, in CreateInput) (*domain.Token, string, error) {
	if p == nil || p.User == nil {
		return nil, "", auth.ErrUnauthenticated
	}
	if err := CanMint(p, in.ExpiresAt); err != nil {
		return nil, "", err
	}
	in.Name = strings.TrimSpace(in.Name)
	scopes, err := NormalizeScopes(in.Scopes)
	if err != nil {
		return nil, "", err
	}
	in.Scopes = scopes
	if in.Type == domain.TokenFederated {
		return nil, "", fmt.Errorf("%w: federated tokens are not created directly; add a trust rule (kild tokens trust create) and exchange an OIDC token at POST /v1/tokens/exchange", store.ErrInvalid)
	}
	projectID, err := s.checkBinding(ctx, p, in.Type, in.ProjectID, in.EnvironmentID, in.Scopes)
	if err != nil {
		return nil, "", err
	}
	if max := s.typeMax(in.Type); !in.ExpiresAt.IsZero() && in.ExpiresAt.Sub(s.now()) > max+time.Minute {
		return nil, "", fmt.Errorf("%w: the longest lifetime for a %s token is %s (tokens.%s.max_lifetime); pick an earlier expiry", auth.ErrBadExpiry, typeName(in.Type), human(max), typeKey(in.Type))
	}
	if err := s.checkCount(ctx, p.User.ID); err != nil {
		return nil, "", err
	}
	var t *domain.Token
	var secret string
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		if t, secret, err = s.auth.CreateTokenIn(ctx, tx, p.User.ID, auth.TokenInput{Type: in.Type, Name: in.Name, ProjectID: projectID,
			EnvironmentID: in.EnvironmentID, Scopes: in.Scopes, ExpiresAt: in.ExpiresAt, Device: p.Marked(nil)}); err != nil {
			return err
		}
		return s.noteToken(ctx, tx, t, "")
	})
	return t, secret, err
}

// noteToken records a new token in the audit log; from is the one it replaces.
func (s *Service) noteToken(ctx context.Context, tx store.Tx, t *domain.Token, from string) error {
	return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "token.created", TargetKind: "token", TargetID: t.ID, TargetName: t.Name, ProjectID: t.ProjectID,
		Meta: map[string]any{"type": t.Type, "scopes": t.Scopes, "expiresAt": t.ExpiresAt, "replaces": from}})
}

// CanMint: sessions may create tokens and trust rules; among tokens only a
// personal token with every scope may, and what it creates must not outlive
// it, so a leaked token can't extend its own life (expires zero: not checked here).
func CanMint(p *auth.Principal, expires time.Time) error {
	t := p.Token
	if t == nil {
		return nil
	}
	if t.Type != domain.TokenPersonal || (len(t.Scopes) > 0 && !slices.Contains(t.Scopes, "*")) {
		return fmt.Errorf("%w: only a signed-in session or a personal token with every scope can create tokens and trust rules (this is a %s token%s); sign in (kild login) or use the dashboard", authz.ErrForbidden, typeName(t.Type), ifStr(len(t.Scopes) > 0, " with scopes "+strings.Join(t.Scopes, ","), ""))
	}
	if !expires.IsZero() && expires.After(t.ExpiresAt.Add(time.Minute)) {
		return fmt.Errorf("%w: a token created with an API token can't outlive it; the token you are using expires %s, so pick that or earlier (or sign in to create a longer one)", auth.ErrBadExpiry, t.ExpiresAt.UTC().Format(time.RFC3339))
	}
	return nil
}

func ifStr(ok bool, a, b string) string {
	if ok {
		return a
	}
	return b
}

// checkBinding enforces each type's binding and the caller's rights on it,
// and returns the project id to store (the environment's, for env-bound tokens).
func (s *Service) checkBinding(ctx context.Context, p *auth.Principal, typ domain.TokenType, projectID, envID string, scopes []string) (string, error) {
	switch typ {
	case domain.TokenPersonal:
		if projectID != "" || envID != "" {
			return "", fmt.Errorf("%w: personal tokens act everywhere you may act and take no project or environment; use type prj (project) or dep (deploy) to bind a token", store.ErrInvalid)
		}
		return "", nil
	case domain.TokenProject:
		switch {
		case envID != "":
			_, pr, err := s.authz.Env(ctx, p, authz.Deploy, envID)
			if err != nil {
				return "", err
			}
			if projectID != "" && projectID != pr.ID {
				return "", fmt.Errorf("%w: environment %s belongs to project %s, not %s; pass only one of them", store.ErrInvalid, envID, pr.ID, projectID)
			}
			return pr.ID, nil
		case projectID != "":
			if _, err := s.authz.Project(ctx, p, authz.Deploy, projectID); err != nil {
				return "", err
			}
			return projectID, nil
		}
		return "", fmt.Errorf("%w: a project token is bound to a project (projectId) or one environment (environmentId); set one", store.ErrInvalid)
	case domain.TokenDeploy:
		if envID == "" {
			return "", fmt.Errorf("%w: a deploy token is bound to one environment; set environmentId", store.ErrInvalid)
		}
		for _, sc := range scopes {
			if !deployScope(sc) {
				return "", fmt.Errorf("%w: deploy tokens may only read and deploy, so scope %q would never apply; use a project token instead", store.ErrInvalid, sc)
			}
		}
		_, pr, err := s.authz.Env(ctx, p, authz.Deploy, envID)
		if err != nil {
			return "", err
		}
		if projectID != "" && projectID != pr.ID {
			return "", fmt.Errorf("%w: environment %s belongs to project %s, not %s", store.ErrInvalid, envID, pr.ID, projectID)
		}
		return pr.ID, nil
	}
	return "", fmt.Errorf("%w: token type must be pat (personal), prj (project) or dep (deploy)", store.ErrInvalid)
}

func deployScope(sc string) bool {
	_, act, ok := strings.Cut(sc, ":")
	if !ok {
		act = sc
	}
	return act == "*" || act == string(authz.Read) || act == string(authz.Deploy)
}

func (s *Service) typeMax(t domain.TokenType) time.Duration {
	authMax := s.auth.TokenMaxLifetime()
	switch t {
	case domain.TokenProject:
		return min(authMax, setProjectMax.Get(s.cfg, config.Instance))
	case domain.TokenDeploy:
		return min(authMax, setDeployMax.Get(s.cfg, config.Instance))
	case domain.TokenFederated:
		return setFedMaxTTL.Get(s.cfg, config.Instance)
	}
	return authMax
}

func (s *Service) checkCount(ctx context.Context, userID string) error {
	list, err := s.st.ListTokens(ctx, userID)
	if err != nil {
		return err
	}
	now, n := s.now(), 0
	for _, t := range list {
		if t.Type != domain.TokenFederated && Active(t, now) {
			n++
		}
	}
	if max := setMaxPerUser.Get(s.cfg, config.Instance); n >= max {
		return fmt.Errorf("%w: you hold %d active tokens, the most allowed (tokens.max_per_user); revoke unused ones (kild tokens list, then kild tokens revoke <id>) or ask an admin to raise the limit", store.ErrInvalid, n)
	}
	return nil
}

// Active: not revoked and not expired at now.
func Active(t *domain.Token, now time.Time) bool { return t.RevokedAt == nil && t.ExpiresAt.After(now) }

// ---- rotation ----

// ErrRevoked: a revoked token cannot be rotated.
var ErrRevoked = errors.New("token revoked")

// Rotated is a rotation's result.
type Rotated struct {
	Token    *domain.Token // the new token
	Secret   string
	Previous *domain.Token // the old token, with its new (earlier) expiry
}

// Rotate replaces token id with a new secret: same name, type, binding and
// scopes, and the same lifetime length from now. The old secret keeps working
// for grace (nil: tokens.rotate.grace; 0: revoked at once). A session may
// rotate any of its tokens; a token may rotate only itself.
func (s *Service) Rotate(ctx context.Context, p *auth.Principal, id string, grace *time.Duration) (*Rotated, error) {
	if p == nil || p.User == nil {
		return nil, auth.ErrUnauthenticated
	}
	self := p.Token != nil && p.Token.ID == id
	if !self {
		if err := CanMint(p, time.Time{}); err != nil {
			return nil, err
		}
	}
	g := setGrace.Get(s.cfg, config.Instance)
	if grace != nil {
		g = *grace
	}
	if maxG := setMaxGrace.Get(s.cfg, config.Instance); g < 0 || g > maxG {
		return nil, fmt.Errorf("%w: the grace period must be between 0 and %s (tokens.rotate.max_grace)", store.ErrInvalid, human(maxG))
	}
	old, err := s.owned(ctx, p.User.ID, id)
	if err != nil {
		return nil, err
	}
	switch {
	case old.RevokedAt != nil:
		return nil, fmt.Errorf("%w: %q was revoked, so it can't be rotated; create a new token instead (kild tokens create)", ErrRevoked, old.Name)
	case old.Type == domain.TokenFederated:
		return nil, fmt.Errorf("%w: federated tokens are short-lived; exchange a new OIDC token instead (kild auth exchange)", store.ErrInvalid)
	}
	sessionCaller := &auth.Principal{User: p.User, Session: p.Session} // binding rights are the owner's, not the token's
	projectID := old.ProjectID
	if old.EnvironmentID != "" && old.Type != domain.TokenPersonal {
		projectID = ""
	}
	if _, err := s.checkBinding(ctx, sessionCaller, old.Type, projectID, old.EnvironmentID, old.Scopes); err != nil {
		return nil, err
	}
	now := s.now()
	life := min(max(old.ExpiresAt.Sub(old.CreatedAt), time.Hour), s.typeMax(old.Type))
	if p.Token != nil && !self && now.Add(life).After(p.Token.ExpiresAt) {
		life = p.Token.ExpiresAt.Sub(now) // made by a token: never outlives it
	}
	if old.Source == domain.SourcePeer && old.Device != nil {
		end := old.Device.Since.Add(setPeerMaxAge.Get(s.cfg, config.Instance))
		if !end.After(old.ExpiresAt) {
			return nil, fmt.Errorf("%w: this access was given on %s and is renewed no longer (peers.token.max_age); sign in from the other Kild's Instances page again", store.ErrInvalid, old.Device.Since.UTC().Format("2006-01-02"))
		}
		life = min(life, end.Sub(now))
	}
	dev := old.Device
	if old.Source == SourceCLI && dev != nil && dev.Since.IsZero() { // of an older Kild: the renewal says from which sign-in it is
		now := *dev
		now.Since, _ = signIn(old)
		dev = &now
	}
	var t *domain.Token
	var secret string
	// In one transaction with a second look at the old token: whoever revokes it either stops this, or finds the new one.
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		list, err := tx.ListTokens(ctx, p.User.ID)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(list, func(o *domain.Token) bool { return o.ID == old.ID && o.RevokedAt == nil }) {
			return fmt.Errorf("%w: %q was revoked just now, so it can't be rotated; create a new token instead (kild tokens create)", ErrRevoked, old.Name)
		}
		if t, secret, err = s.auth.CreateTokenIn(ctx, tx, p.User.ID, auth.TokenInput{Type: old.Type, Name: old.Name, ProjectID: old.ProjectID,
			EnvironmentID: old.EnvironmentID, Scopes: old.Scopes, ExpiresAt: now.Add(life), Source: old.Source, Device: p.Marked(dev)}); err != nil {
			return err
		}
		if !self { // a token that renews itself is no news
			if err := s.noteToken(ctx, tx, t, old.ID); err != nil {
				return err
			}
		}
		if err := putPeerLink(ctx, tx, t); err != nil {
			return err
		}
		if old.Source == domain.SourcePeer { // not of kild link: two commands on one machine may renew at the same moment, and both keep theirs
			if _, err := endSiblings(ctx, tx, list, old, now); err != nil {
				return err
			}
		}
		switch {
		case !Active(old, now): // already expired: nothing to wind down
		case g == 0:
			if err := tx.RevokeToken(ctx, old.ID); err != nil {
				return err
			}
			old.RevokedAt = &now
		case now.Add(g).Before(old.ExpiresAt):
			if err := tx.ExpireToken(ctx, old.ID, now.Add(g)); err != nil {
				return err
			}
			old.ExpiresAt = now.Add(g)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &Rotated{Token: t, Secret: secret, Previous: old}, nil
}

// owned finds one of userID's tokens.
func (s *Service) owned(ctx context.Context, userID, id string) (*domain.Token, error) {
	list, err := s.st.ListTokens(ctx, userID)
	if err != nil {
		return nil, err
	}
	for _, t := range list {
		if t.ID == id {
			return t, nil
		}
	}
	return nil, fmt.Errorf("token %s: %w", id, store.ErrNotFound)
}

// ---- background work ----

// Start runs background work until ctx ends: pruning expired tokens and old
// warning marks, and sending token.expiring warnings.
func (s *Service) Start(ctx context.Context) {
	for {
		s.Maintain(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(setInterval.Get(s.cfg, config.Instance)):
		}
	}
}

// Maintain runs one maintenance pass (Start calls it every tokens.maintenance.interval).
func (s *Service) Maintain(ctx context.Context) {
	if s.st == nil {
		return
	}
	ctx = store.WithActor(ctx, "system")
	now := s.now()
	if n, err := s.st.PruneTokens(ctx, []domain.TokenType{domain.TokenFederated}, now.Add(-setFedRetention.Get(s.cfg, config.Instance))); err != nil {
		s.log.Warn("prune federated tokens", "err", err)
	} else if n > 0 {
		s.log.Debug("pruned federated tokens", "n", n)
	}
	if _, err := s.st.PruneTokens(ctx, []domain.TokenType{domain.TokenPersonal, domain.TokenProject, domain.TokenDeploy},
		now.Add(-setRetention.Get(s.cfg, config.Instance))); err != nil {
		s.log.Warn("prune tokens", "err", err)
	}
	s.pruneDevices(ctx, now)
	warnDays := setWarnDays.Get(s.cfg, config.Instance)
	// A warning mark outlives its token's expiry by a day; after that the token can't be warned about again.
	if _, err := s.st.PruneRecords(ctx, kindWarned, now.Add(-time.Duration(warnDays+1)*day)); err != nil {
		s.log.Warn("prune warning marks", "err", err)
	}
	if warnDays > 0 && s.notify != nil {
		if err := s.warnExpiring(ctx, now, time.Duration(warnDays)*day); err != nil && ctx.Err() == nil {
			s.log.Warn("expiry warnings", "err", err)
		}
	}
}

// warnExpiring sends one token.expiring per token entering the warning window.
// shortcut: one ListTokens per user (no store query for "expiring soon" across
// users); fine for a background pass per hour, add a store op if instances grow to many thousands of users.
func (s *Service) warnExpiring(ctx context.Context, now time.Time, within time.Duration) error {
	page := store.Page{}
	for {
		users, err := s.st.ListUsers(ctx, page)
		if err != nil {
			return err
		}
		for _, u := range users.Items {
			if u.DisabledAt != nil {
				continue
			}
			list, err := s.st.ListTokens(ctx, u.ID)
			if err != nil {
				return err
			}
			for _, t := range list {
				if t.Type == domain.TokenFederated || !Active(t, now) || t.ExpiresAt.Sub(now) > within {
					continue
				}
				s.warnOne(ctx, u, t, now)
			}
		}
		if users.Next == "" {
			return nil
		}
		page.After = users.Next
	}
}

func (s *Service) warnOne(ctx context.Context, u *domain.User, t *domain.Token, now time.Time) {
	stamp := t.ExpiresAt.UTC().Format(time.RFC3339)
	if r, err := s.st.GetRecord(ctx, kindWarned, t.ID); err == nil && strings.Contains(string(r.Data), stamp) {
		return // already warned about this expiry
	}
	left := t.ExpiresAt.Sub(now)
	n := notify.Notification{
		Event: "token.expiring", Severity: notify.Warning,
		Title: fmt.Sprintf("API token “%s” expires in %s", t.Name, human(left.Round(time.Hour))),
		Body: fmt.Sprintf("Your %s token “%s” (…%s) stops working on %s. Anything using it (CI, scripts) will get 401 Not signed in.\n"+
			"Rotate it to get a new secret with the same access: kild tokens rotate %s (or API tokens › Rotate in the dashboard).",
			typeName(t.Type), t.Name, strings.TrimPrefix(t.Hint, "…"), t.ExpiresAt.UTC().Format("2006-01-02 15:04 MST"), t.ID),
		Link: "/tokens", ProjectID: t.ProjectID, EnvironmentID: t.EnvironmentID, ResourceID: t.ID, UserIDs: []string{u.ID},
		Fields:   map[string]string{"Token": t.Name, "Type": typeName(t.Type), "Expires": t.ExpiresAt.UTC().Format(time.RFC3339)},
		DedupKey: "token.expiring:" + t.ID + ":" + stamp,
	}
	if err := s.notify.Send(ctx, n); err != nil {
		s.log.Warn("send token.expiring", "token", t.ID, "err", err)
		return
	}
	_ = s.st.PutRecord(ctx, &store.Record{Kind: kindWarned, ID: t.ID, Scope: "user", ScopeID: u.ID,
		Data: []byte(fmt.Sprintf(`{"expiresAt":%q}`, stamp))})
}

// ---- helpers ----

func typeName(t domain.TokenType) string {
	switch t {
	case domain.TokenPersonal:
		return "personal"
	case domain.TokenProject:
		return "project"
	case domain.TokenDeploy:
		return "deploy"
	case domain.TokenFederated:
		return "federated"
	}
	return string(t)
}

func typeKey(t domain.TokenType) string {
	if t == domain.TokenPersonal {
		return "auth.token"
	}
	return typeName(t)
}

// human prints a duration the way people say it: 90 days, 15 minutes.
func human(d time.Duration) string {
	switch {
	case d >= 2*day:
		return fmt.Sprintf("%d days", int(d/day))
	case d >= 2*time.Hour:
		return fmt.Sprintf("%d hours", int(d/time.Hour))
	case d >= 2*time.Minute:
		return fmt.Sprintf("%d minutes", int(d/time.Minute))
	}
	return d.String()
}

// ---- scopes ----

// Scope is one entry of the scope catalog (UI pickers, CLI help).
type Scope struct {
	Scope       string `json:"scope"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

var actions = []authz.Action{authz.Read, authz.Create, authz.Edit, authz.Deploy, authz.Manage, authz.Stage, authz.Update}
var kinds = []authz.Kind{authz.KindInstance, authz.KindWorkspace, authz.KindProject, authz.KindEnvironment, authz.KindComponent, authz.KindUser}

// Scopes lists the scopes a token may carry, broadest first.
func Scopes() []Scope {
	return []Scope{
		{"*", "Everything", "Everything the owner may do (same as no scopes)."},
		{"read", "Read", "See projects, environments, services, logs and metrics."},
		{"deploy", "Deploy", "Deploy, redeploy, restart and roll back."},
		{"edit", "Edit", "Stage and apply changes: services, variables, settings."},
		{"stage", "Stage only", "Stage changes in the owner's draft for review; never apply them (what the assistant and AI agents get)."},
		{"create", "Create", "Add projects and environments."},
		{"manage", "Manage", "Members, protection and deletion. Never applies to project, deploy or federated tokens."},
		{"environment:read", "Read environments", "Read, limited to environments."},
		{"environment:deploy", "Deploy environments", "Deploy, limited to environments."},
		{"environment:edit", "Edit environments", "Edit, limited to environments."},
		{"environment:stage", "Stage in environments", "Stage only, limited to environments."},
		{"project:read", "Read projects", "Read, limited to projects."},
		{"instance:read", "See the instance", "The server's own state: version, updates, checks. Of an admin only."},
		{"instance:update", "Install updates", "Install a newer Kild on the server, and nothing else. Of an admin only."},
	}
}

// NormalizeScopes checks entries ("*", "<action>", "<kind>:<action>",
// "<kind>:*"), trims, drops duplicates and sorts.
func NormalizeScopes(in []string) ([]string, error) {
	var out []string
	for _, raw := range in {
		sc := strings.ToLower(strings.TrimSpace(raw))
		if sc == "" {
			continue
		}
		kind, act, hasKind := strings.Cut(sc, ":")
		if !hasKind {
			kind, act = "", sc
		}
		okAct := act == "*" || slices.Contains(actions, authz.Action(act))
		okKind := !hasKind || slices.Contains(kinds, authz.Kind(kind))
		if !okAct || !okKind || (!hasKind && act == "*" && sc != "*") {
			return nil, fmt.Errorf("%w: scope %q is not valid; use *, an action (read, create, edit, stage, deploy, manage, update) or <kind>:<action> such as environment:deploy", store.ErrInvalid, raw)
		}
		if !slices.Contains(out, sc) {
			out = append(out, sc)
		}
	}
	slices.Sort(out)
	if len(out) > 1 && slices.Contains(out, "*") {
		out = []string{"*"}
	}
	return out, nil
}

// Limits are the effective limits, for the UI and CLI.
type Limits struct {
	MaxLifetimeSeconds map[string]int64 `json:"maxLifetimeSeconds" doc:"Per type (pat, prj, dep, fed)."`
	FederatedTTL       int64            `json:"federatedTtlSeconds" doc:"tokens.federated.default_ttl"`
	GraceSeconds       int64            `json:"graceSeconds" doc:"tokens.rotate.grace: the default rotation grace."`
	MaxGraceSeconds    int64            `json:"maxGraceSeconds" doc:"tokens.rotate.max_grace"`
	WarnDays           int              `json:"warnDays" doc:"tokens.expiry.warn_days"`
	DefaultAudience    string           `json:"defaultAudience" doc:"tokens.federation.default_audience: the audience CI should request."`
	MaxPerUser         int              `json:"maxPerUser"`
}

func (s *Service) Limits() Limits {
	sec := func(d time.Duration) int64 { return int64(d / time.Second) }
	return Limits{
		MaxLifetimeSeconds: map[string]int64{"pat": sec(s.typeMax(domain.TokenPersonal)), "prj": sec(s.typeMax(domain.TokenProject)),
			"dep": sec(s.typeMax(domain.TokenDeploy)), "fed": sec(s.typeMax(domain.TokenFederated))},
		FederatedTTL:    sec(setFedDefaultTTL.Get(s.cfg, config.Instance)),
		GraceSeconds:    sec(setGrace.Get(s.cfg, config.Instance)),
		MaxGraceSeconds: sec(setMaxGrace.Get(s.cfg, config.Instance)),
		WarnDays:        setWarnDays.Get(s.cfg, config.Instance),
		DefaultAudience: setAudience.Get(s.cfg, config.Instance),
		MaxPerUser:      setMaxPerUser.Get(s.cfg, config.Instance),
	}
}
