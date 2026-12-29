// Package sso is single sign-on: any OpenID Connect provider with discovery,
// plus GitHub; optional group-to-role mapping; and an "SSO only" mode with a
// break-glass path for the instance owner.
//
// The flow follows the OAuth 2.0 Security BCP (RFC 9700) and OpenID Connect
// Core 1.0:
//   - authorization code flow only, with PKCE (S256) on every request, even
//     though Kild is a confidential client (RFC 9700 §2.1.1);
//   - a one-time state bound to the browser by an HttpOnly cookie (CSRF,
//     RFC 9700 §4.7) and an OIDC nonce checked in the ID token (replay);
//   - the authorization response's iss parameter, when sent, must match the
//     provider (mix-up defence, RFC 9207 / RFC 9700 §4.4);
//   - exact redirect URIs built from server.public_url; the post-login
//     redirect is a same-origin path only (no open redirect);
//   - ID tokens verified with the provider's JWKS (signature, issuer,
//     audience, expiry) by go-oidc;
//   - accounts are linked by email only when the provider says the email is
//     verified, so an attacker cannot claim someone's account by typing their
//     address at a lax provider. Never the owner's: every admin can add a
//     provider, and it says what they like.
//
// SSO-only mode refuses password sign-in except the owner's (break-glass,
// as GitHub keeps for organisation owners when the IdP is down); every
// break-glass sign-in is audited. Enabling it needs a working provider and
// the caller signed in through SSO in the current session (Vercel requires
// the same), so the admin cannot lock everyone out with a broken provider.
// `kild sso unlock` turns it off from the server's host as a last resort.
package sso

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/peers"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

var (
	setFlowTTL = config.NewDuration("sso.flow.ttl", 10*time.Minute,
		config.Desc("Sign-in attempt lifetime", "How long a started single sign-on may take before the provider sends the browser back."),
		config.UnitOf("ms"), config.Range(30_000, float64(time.Hour/time.Millisecond)))
	setFlowMax = config.NewInt("sso.flow.max_pending", 10_000,
		config.Desc("Pending sign-ins", "The most single sign-ons waiting for their provider at once (bounds memory)."),
		config.Range(10, 1_000_000), config.IsAdvanced())
	setHTTPTimeout = config.NewDuration("sso.http.timeout", 10*time.Second,
		config.Desc("Identity provider timeout", "How long a call to a provider (discovery, token, user info) may take."),
		config.UnitOf("ms"), config.Range(1000, 120_000))
	setLinkByEmail = config.NewBool("sso.link_by_email", true,
		config.Desc("Link accounts by verified email", "A first SSO sign-in whose verified email matches an existing account signs into that account, but never into the owner's: they connect a provider themselves. Off: only identities linked before, or new accounts."))
	setBreakGlassAdmins = config.NewBool("sso.break_glass.admins", false,
		config.Desc("Admins may use break-glass", "In SSO-only mode the owner can always sign in with a password. On: instance admins can too."), config.IsDangerous())
	setRedirectBase = config.NewString("sso.redirect_base_url", "",
		config.Desc("Callback base address", "The address the provider sends people back to, e.g. https://kild.example.com. Empty: server.public_url, else the request's own address."))
)

// Store is what an engine implements to hold SSO state.
type Store interface {
	CreateSSOProvider(ctx context.Context, p *domain.SSOProvider) error
	GetSSOProvider(ctx context.Context, id string) (*domain.SSOProvider, error)
	ListSSOProviders(ctx context.Context) ([]*domain.SSOProvider, error)
	UpdateSSOProvider(ctx context.Context, p *domain.SSOProvider) error
	DeleteSSOProvider(ctx context.Context, id string) error
	GetSSOIdentity(ctx context.Context, providerID, subject string) (*domain.SSOIdentity, error)
	ListSSOIdentities(ctx context.Context, userID string) ([]*domain.SSOIdentity, error)
	PutSSOIdentity(ctx context.Context, i *domain.SSOIdentity) error // upsert; empty tokens keep the stored ones
	DeleteSSOIdentity(ctx context.Context, providerID, subject string) error
	ListSSOProviderIdentities(ctx context.Context, providerID string) ([]*domain.SSOIdentity, error)
	MarkSSOSession(ctx context.Context, sessionID, providerID string) error
	ListSSOSessions(ctx context.Context, providerID string) ([]*domain.Session, error)
	DeleteSSOSessions(ctx context.Context, providerID, userID, exceptID string) (int, error) // userID "": of everybody
	SSOSessionProvider(ctx context.Context, sessionID string) (string, error)                // ErrNotFound: not an SSO session
	GetSSOPolicy(ctx context.Context) (*domain.SSOPolicy, error)
	PutSSOPolicy(ctx context.Context, p *domain.SSOPolicy) error
}

// Problem is an error the API answers as is.
type Problem struct {
	Status              int
	Code, Title, Detail string
}

func (p *Problem) Error() string                          { return p.Detail }
func (p *Problem) Problem() (int, string, string, string) { return p.Status, p.Code, p.Title, p.Detail }

func problem(status int, code, title, detail string) *Problem {
	return &Problem{Status: status, Code: code, Title: title, Detail: detail}
}

// StateCookie holds the pending sign-in's state, binding it to the browser.
const StateCookie = "kild_sso_state"

// Options wire a Service.
type Options struct {
	Store  store.Store
	Config *config.Resolver
	Auth   *auth.Service
	Authz  *authz.Authorizer
	// HTTPClient reaches providers; nil: a client with sso.http.timeout.
	HTTPClient *http.Client
	// GitHubApp returns the App credentials of a g/github instance (core/api
	// opens its sealed config); nil: GitHub sign-in is unavailable.
	GitHubApp func(ctx context.Context, instanceID string) (*GitHubApp, error)
	Now       func() time.Time
	// Peers talks to the main instance (main.go); nil: there can be none.
	Peers *peers.Service
	// Issues says whether this instance signs people in on others: it follows none then.
	Issues func() bool
	// OnConnected runs after somebody connected their account to the one they have on the main instance,
	// maybe instead of another there. nil: nothing.
	OnConnected func(ctx context.Context, u *domain.User, there string, replaced bool)
	// OnEnded runs after sessions that came through the main instance ended: what they still have open
	// ends now and not at its next look. nil: nothing.
	OnEnded func()
	// OnMain runs when it changed whether people sign in here through a main instance: "used", "off",
	// "cut_off", or "ended", which was the main instance itself. by is who did it here. nil: nothing.
	OnMain func(ctx context.Context, what, name, by string)
}

// Service runs sign-ins and holds pending flows.
type Service struct {
	st     store.Store
	cfg    *config.Resolver
	auth   *auth.Service
	authz  *authz.Authorizer
	client *http.Client
	ghApp  func(ctx context.Context, instanceID string) (*GitHubApp, error)
	now    func() time.Time

	peers       *peers.Service
	issues      func() bool
	onConnected func(ctx context.Context, u *domain.User, there string, replaced bool)
	onEnded     func()
	onMain      func(ctx context.Context, what, name, by string)
	asking      sync.Mutex // one question to the main instance at a time

	mu       sync.Mutex
	flows    map[string]*flow    // state → flow
	arrivals map[string]*arrival // cookie → who came through the main instance and is not signed in yet
	last     lastHello
	logout   logoutKeys
}

type flow struct {
	provider, verifier, nonce, redirect, redirectURI string
	linkUser                                         string // set: link the identity to this signed-in user instead of signing in
	epoch                                            string // of the main instance, when it is that (main.go)
	expires                                          time.Time
}

// GitHubApp is what GitHub sign-in needs from the g/github instance.
type GitHubApp struct {
	ClientID, ClientSecret string
	WebURL                 string // https://github.com or a GitHub Enterprise server
	APIURL                 string // https://api.github.com or <server>/api/v3
}

func New(o Options) *Service {
	s := &Service{st: o.Store, cfg: o.Config, auth: o.Auth, authz: o.Authz, client: o.HTTPClient, ghApp: o.GitHubApp, now: o.Now,
		peers: o.Peers, issues: o.Issues, onConnected: o.OnConnected, onEnded: o.OnEnded, onMain: o.OnMain, flows: map[string]*flow{}, arrivals: map[string]*arrival{}}
	if s.cfg == nil {
		s.cfg = config.NewResolver(nil, nil)
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.onMain == nil {
		s.onMain = func(context.Context, string, string, string) {}
	}
	return s
}

func (s *Service) httpClient() *http.Client {
	if s.client != nil {
		return s.client
	}
	return &http.Client{Timeout: setHTTPTimeout.Get(s.cfg, config.Instance)}
}

func ssoStore(ops store.Ops) (Store, error) {
	st, ok := ops.(Store)
	if !ok {
		return nil, errors.New("this database engine does not implement single sign-on (core/sso.Store)")
	}
	return st, nil
}

func randString(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand never fails on supported platforms
	return base64.RawURLEncoding.EncodeToString(b)
}

// ---- policy ----

// Policy returns the sign-in policy.
func (s *Service) Policy(ctx context.Context) (*domain.SSOPolicy, error) {
	st, err := ssoStore(s.st)
	if err != nil {
		return &domain.SSOPolicy{}, nil
	}
	return st.GetSSOPolicy(ctx)
}

// SSOOnly reports the mode (false when it cannot be read: a database
// hiccup must not lock everyone out; password sign-in still works).
func (s *Service) SSOOnly(ctx context.Context) bool {
	p, err := s.Policy(ctx)
	return err == nil && p.SSOOnly
}

// PasswordPolicy is auth.Service.PasswordPolicy: in SSO-only mode only the
// owner (and admins with sso.break_glass.admins) may sign in with a password,
// and each such sign-in is audited as auth.break_glass.
func (s *Service) PasswordPolicy(ctx context.Context, u *domain.User) error {
	if !s.SSOOnly(ctx) {
		return nil
	}
	if s.breaksGlass(u) {
		return audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: "auth.break_glass", ActorID: u.ID, TargetKind: "user", TargetID: u.ID, TargetName: u.Email,
			Meta: map[string]any{"reason": "password sign-in while SSO-only is on"}})
	}
	return problem(403, "sso_only", "Sign in with single sign-on",
		"This instance only allows single sign-on. Use a provider button on the sign-in page. If your provider is down, ask the instance owner (they keep a password sign-in for emergencies).")
}

// breaksGlass says whether u's password opens this instance in SSO-only mode too.
func (s *Service) breaksGlass(u *domain.User) bool {
	return u.Role == domain.InstanceOwner || u.Role == domain.InstanceAdmin && setBreakGlassAdmins.Get(s.cfg, config.Instance)
}

// PasswordOff says for whom a password opens nothing here. One query, for any number of people.
func (s *Service) PasswordOff(ctx context.Context) func(*domain.User) bool {
	only := s.SSOOnly(ctx)
	return func(u *domain.User) bool { return only && !s.breaksGlass(u) }
}

// PasswordCounts is auth.Service.PasswordCounts: nobody gets a new password that would open nothing.
func (s *Service) PasswordCounts(ctx context.Context, u *domain.User) error {
	if !s.PasswordOff(ctx)(u) {
		return nil
	}
	return problem(403, "sso_only", "Passwords are off on this instance",
		"It only allows single sign-on, so a new password would open nothing. Only the owner signs in with one, and admins where sso.break_glass.admins is on. An admin switches SSO-only off under Team → Single sign-on.")
}

// SetSSOOnly turns the mode on or off (instance admins). On needs an enabled
// provider and the caller's current session opened through SSO.
func (s *Service) SetSSOOnly(ctx context.Context, p *auth.Principal, on bool) (*domain.SSOPolicy, error) {
	if err := s.authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance}); err != nil {
		return nil, err
	}
	st, err := ssoStore(s.st)
	if err != nil {
		return nil, err
	}
	if on {
		if p.Session == nil {
			return nil, problem(403, "sso_session_required", "Turn this on from the dashboard",
				"SSO-only must be enabled from a browser session that signed in through single sign-on, which proves the provider works.")
		}
		prov, err := st.SSOSessionProvider(ctx, p.Session.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil, problem(409, "sso_session_required", "Sign in with SSO first",
				"You signed in with a password. Connect your provider under Team → Linked accounts, sign out, sign in with it, then turn SSO-only on. This proves that the provider works, so nobody gets locked out.")
		} else if err != nil {
			return nil, err
		}
		if prov == domain.SSOMain {
			return nil, problem(409, "sso_session_required", "Sign in with a provider of your own first",
				"You came in through the main instance. That is another machine which may be off, so it cannot be the only way in. Add an identity provider (Team → Single sign-on), sign in with it, then turn SSO-only on.")
		}
		if pv, err := st.GetSSOProvider(ctx, prov); err != nil || !pv.Enabled {
			return nil, problem(409, "provider_disabled", "That provider is off",
				"The provider you signed in with is disabled or deleted. Enable it (Team → Single sign-on) and sign in with it again.")
		}
	}
	var out *domain.SSOPolicy
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		ts, _ := ssoStore(tx)
		before, err := ts.GetSSOPolicy(ctx)
		if err != nil {
			return err
		}
		out = &domain.SSOPolicy{SSOOnly: on, UpdatedBy: p.User.ID}
		if before.SSOOnly == on {
			out = before
			return nil
		}
		if err := ts.PutSSOPolicy(ctx, out); err != nil {
			return err
		}
		action := "sso.only_disabled"
		if on {
			action = "sso.only_enabled"
		}
		if err := tx.Emit(store.NewEvent(ctx, domain.TopicInstance, "sso.policy", "sso", out)); err != nil {
			return err
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: action, TargetKind: "instance", TargetName: "sign-in policy",
			Before: before, After: out})
	})
	return out, err
}

// SessionSSO reports whether a session signed in through an enabled provider
// (the condition SetSSOOnly checks before turning the mode on).
func (s *Service) SessionSSO(ctx context.Context, sessionID string) bool {
	st, err := ssoStore(s.st)
	if err != nil || sessionID == "" {
		return false
	}
	prov, err := st.SSOSessionProvider(ctx, sessionID)
	if err != nil || prov == domain.SSOMain {
		return false
	}
	pv, err := st.GetSSOProvider(ctx, prov)
	return err == nil && pv.Enabled
}

// Unlock turns SSO-only off without a session: `kild sso unlock` on the
// server's host (database access is the root of trust), audited as such.
func Unlock(ctx context.Context, st store.Store, cfg *config.Resolver) (bool, error) {
	changed := false
	err := st.Tx(ctx, func(tx store.Tx) error {
		ts, err := ssoStore(tx)
		if err != nil {
			return err
		}
		p, err := ts.GetSSOPolicy(ctx)
		if err != nil || !p.SSOOnly {
			return err
		}
		changed = true
		if err := ts.PutSSOPolicy(ctx, &domain.SSOPolicy{SSOOnly: false, UpdatedBy: "system"}); err != nil {
			return err
		}
		return audit.RecordWith(ctx, cfg, tx, audit.Entry{Action: "sso.only_disabled", ActorID: "system", TargetKind: "instance", TargetName: "sign-in policy",
			Meta: map[string]any{"via": "kild sso unlock on the server host"}})
	})
	return changed, err
}

// ---- providers ----

// ProviderInput creates or changes a provider. ClientSecret "" keeps the stored one.
type ProviderInput struct {
	Kind             domain.SSOKind
	Name             string
	Issuer           string
	ClientID         string
	ClientSecret     string
	SourceInstanceID string
	Scopes           []string
	GroupsClaim      string
	Mappings         []domain.GroupMapping
	SyncRemove       bool
	AllowedDomains   []string
	AutoCreate       bool
	Enabled          bool
}

func secretAD(id string) string {
	if id == domain.SSOMain {
		// Not the name of the others: a Kild from before the main instance existed would take that row for an
		// ordinary provider and believe the addresses it names. It cannot open this.
		return "peer.main/client_secret"
	}
	return "sso/" + id + "/client_secret"
}

func (s *Service) admin(ctx context.Context, p *auth.Principal) error {
	return s.authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance})
}

// Providers lists providers (admins).
func (s *Service) Providers(ctx context.Context, p *auth.Principal) ([]*domain.SSOProvider, error) {
	if err := s.admin(ctx, p); err != nil {
		return nil, err
	}
	st, err := ssoStore(s.st)
	if err != nil {
		return nil, err
	}
	list, err := st.ListSSOProviders(ctx)
	return withoutMain(list), err
}

// withoutMain drops the main instance from a list of providers: it has its own page, its own button on
// the sign-in page, and it never counts as a way in that this instance can rely on.
func withoutMain(list []*domain.SSOProvider) []*domain.SSOProvider {
	out := []*domain.SSOProvider{}
	for _, p := range list {
		if p.ID != domain.SSOMain {
			out = append(out, p)
		}
	}
	return out
}

// notMain refuses the ordinary way to set up the one provider that has its own.
func notMain(id string) error {
	if id != domain.SSOMain {
		return nil
	}
	return problem(409, "main_provider", "That is the main instance",
		"Sign-in through another Kild is set up on the Instances page, with a setup code from that Kild. It has no group mappings and gives nobody rights here. Open Instances, or run: kild peers main status")
}

// PublicProvider is what the sign-in page shows.
type PublicProvider struct {
	ID   string         `json:"id"`
	Name string         `json:"name"`
	Kind domain.SSOKind `json:"kind"`
}

// Public lists enabled providers for the sign-in page.
func (s *Service) Public(ctx context.Context) ([]PublicProvider, error) {
	out := []PublicProvider{}
	st, err := ssoStore(s.st)
	if err != nil {
		return out, nil
	}
	list, err := st.ListSSOProviders(ctx)
	for _, p := range withoutMain(list) {
		if p.Enabled {
			out = append(out, PublicProvider{ID: p.ID, Name: p.Name, Kind: p.Kind})
		}
	}
	return out, err
}

func (s *Service) validate(ctx context.Context, in *ProviderInput) error {
	in.Name, in.ClientID, in.Issuer = strings.TrimSpace(in.Name), strings.TrimSpace(in.ClientID), strings.TrimRight(strings.TrimSpace(in.Issuer), "/")
	if in.Name == "" {
		return fmt.Errorf("%w: a provider needs a name", store.ErrInvalid)
	}
	switch in.Kind {
	case domain.SSOOIDC:
		if in.ClientID == "" {
			return fmt.Errorf("%w: an OpenID Connect provider needs the client id of its app registration", store.ErrInvalid)
		}
		u, err := url.Parse(in.Issuer)
		if err != nil || u.Host == "" || (u.Scheme != "https" && !isLoopback(u.Hostname())) {
			return fmt.Errorf("%w: the issuer must be an https:// URL (http:// only for localhost), e.g. https://accounts.google.com", store.ErrInvalid)
		}
		if strings.HasSuffix(strings.ToLower(strings.TrimRight(u.Path, "/")), IssuerPath) {
			return notMain(domain.SSOMain) // here it would match people by address and could map groups to roles
		}
	case domain.SSOGitHub:
		ci, err := s.st.GetComponentInstance(ctx, in.SourceInstanceID)
		if err != nil || ci.Component != "g/github" {
			return fmt.Errorf("%w: GitHub sign-in uses the GitHub App of a g/github instance: set sourceInstanceId to one (Settings → Components; create the App with the one-click setup first)", store.ErrInvalid)
		}
		in.ClientID, in.ClientSecret, in.Issuer = "", "", ""
	default:
		return fmt.Errorf("%w: kind must be oidc or github", store.ErrInvalid)
	}
	for i, m := range in.Mappings {
		m.Group = strings.TrimSpace(m.Group)
		switch {
		case m.Group == "":
			return fmt.Errorf("%w: mapping %d has no group", store.ErrInvalid, i+1)
		case m.Scope == "instance" && m.Role != "admin" && m.Role != "user":
			return fmt.Errorf("%w: mapping %q: an instance role is admin or user (the owner is never mapped)", store.ErrInvalid, m.Group)
		case m.Scope == "workspace" && !domain.WorkspaceRole(m.Role).Valid():
			return fmt.Errorf("%w: mapping %q: a workspace role is admin, member, deployer or viewer", store.ErrInvalid, m.Group)
		case m.Scope == "workspace":
			if _, err := s.st.GetWorkspace(ctx, m.WorkspaceID); err != nil {
				return fmt.Errorf("%w: mapping %q: workspace %q does not exist", store.ErrInvalid, m.Group, m.WorkspaceID)
			}
		case m.Scope != "instance":
			return fmt.Errorf("%w: mapping %q: scope is instance or workspace", store.ErrInvalid, m.Group)
		}
		in.Mappings[i] = m
	}
	for i, d := range in.AllowedDomains {
		in.AllowedDomains[i] = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(d), "@"))
	}
	return nil
}

func isLoopback(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1" || strings.HasSuffix(host, ".localhost")
}

func viewOf(p *domain.SSOProvider) map[string]any {
	return map[string]any{"name": p.Name, "kind": p.Kind, "issuer": p.Issuer, "clientId": p.ClientID, "sourceInstanceId": p.SourceInstanceID, "scopes": p.Scopes,
		"groupsClaim": p.GroupsClaim, "mappings": p.Mappings, "syncRemove": p.SyncRemove, "allowedDomains": p.AllowedDomains,
		"autoCreate": p.AutoCreate, "enabled": p.Enabled}
}

// CreateProvider adds a provider after checking it answers (OIDC discovery).
func (s *Service) CreateProvider(ctx context.Context, p *auth.Principal, in ProviderInput) (*domain.SSOProvider, error) {
	if err := s.admin(ctx, p); err != nil {
		return nil, err
	}
	if err := s.validate(ctx, &in); err != nil {
		return nil, err
	}
	if in.ClientSecret == "" && in.Kind == domain.SSOOIDC {
		return nil, fmt.Errorf("%w: a client secret is required (from the provider's app registration)", store.ErrInvalid)
	}
	pv := &domain.SSOProvider{ID: domain.NewID(domain.PrefixSSOProvider), Kind: in.Kind, Name: in.Name, Issuer: in.Issuer, ClientID: in.ClientID,
		SourceInstanceID: in.SourceInstanceID,
		Scopes:           in.Scopes, GroupsClaim: in.GroupsClaim, Mappings: in.Mappings, SyncRemove: in.SyncRemove, AllowedDomains: in.AllowedDomains,
		AutoCreate: in.AutoCreate, Enabled: in.Enabled}
	if pv.Mappings == nil {
		pv.Mappings = []domain.GroupMapping{}
	}
	if pv.Kind == domain.SSOOIDC {
		if _, err := s.discover(ctx, pv); err != nil {
			return nil, err
		}
	}
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		ts, err := ssoStore(tx)
		if err != nil {
			return err
		}
		if in.ClientSecret != "" {
			if pv.ClientSecret, err = s.st.Sealer().Seal(ctx, tx, secrets.Instance, secretAD(pv.ID), []byte(in.ClientSecret)); err != nil {
				return err
			}
		}
		if err := ts.CreateSSOProvider(ctx, pv); err != nil {
			return err
		}
		if err := tx.Emit(store.NewEvent(ctx, domain.TopicInstance, "sso.provider.created", pv.ID, PublicProvider{pv.ID, pv.Name, pv.Kind})); err != nil {
			return err
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "sso.provider_created", TargetKind: "sso_provider", TargetID: pv.ID, TargetName: pv.Name, After: viewOf(pv)})
	})
	return pv, err
}

// UpdateProvider changes a provider. Disabling the last enabled provider while
// SSO-only is on is refused.
func (s *Service) UpdateProvider(ctx context.Context, p *auth.Principal, id string, in ProviderInput) (*domain.SSOProvider, error) {
	if err := s.admin(ctx, p); err != nil {
		return nil, err
	}
	if err := notMain(id); err != nil {
		return nil, err
	}
	if err := s.validate(ctx, &in); err != nil {
		return nil, err
	}
	var out *domain.SSOProvider
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		ts, err := ssoStore(tx)
		if err != nil {
			return err
		}
		pv, err := ts.GetSSOProvider(ctx, id)
		if err != nil {
			return err
		}
		before := viewOf(pv)
		if pv.Enabled && !in.Enabled {
			if err := s.keepsOne(ctx, ts, id); err != nil {
				return err
			}
		}
		if pv.Kind != in.Kind || pv.Issuer != in.Issuer || pv.SourceInstanceID != in.SourceInstanceID {
			if err := forgetOwner(ctx, tx, ts, id); err != nil {
				return err
			}
		}
		pv.Kind, pv.Name, pv.Issuer, pv.ClientID, pv.Scopes, pv.GroupsClaim = in.Kind, in.Name, in.Issuer, in.ClientID, in.Scopes, in.GroupsClaim
		pv.SourceInstanceID = in.SourceInstanceID
		if pv.Kind == domain.SSOGitHub {
			pv.ClientSecret = ""
		}
		pv.Mappings, pv.SyncRemove, pv.AllowedDomains, pv.AutoCreate, pv.Enabled = in.Mappings, in.SyncRemove, in.AllowedDomains, in.AutoCreate, in.Enabled
		if pv.Mappings == nil {
			pv.Mappings = []domain.GroupMapping{}
		}
		meta := map[string]any{"secretChanged": in.ClientSecret != ""}
		if in.ClientSecret != "" {
			if pv.ClientSecret, err = s.st.Sealer().Seal(ctx, tx, secrets.Instance, secretAD(pv.ID), []byte(in.ClientSecret)); err != nil {
				return err
			}
		}
		if err := ts.UpdateSSOProvider(ctx, pv); err != nil {
			return err
		}
		out = pv
		if err := tx.Emit(store.NewEvent(ctx, domain.TopicInstance, "sso.provider.updated", pv.ID, PublicProvider{pv.ID, pv.Name, pv.Kind})); err != nil {
			return err
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "sso.provider_updated", TargetKind: "sso_provider", TargetID: pv.ID, TargetName: pv.Name,
			Before: before, After: viewOf(pv), Meta: meta})
	})
	if err == nil && out.Kind == domain.SSOOIDC && out.Enabled {
		if _, derr := s.discover(ctx, out); derr != nil {
			return out, derr // saved, but say it does not answer
		}
	}
	return out, err
}

// forgetOwner disconnects the owner from a provider that is another one now: its user ids are given out by
// somebody else, who may be the admin that changed it.
func forgetOwner(ctx context.Context, tx store.Tx, ts Store, providerID string) error {
	ids, err := ts.ListSSOProviderIdentities(ctx, providerID)
	if err != nil {
		return err
	}
	people := make([]string, len(ids))
	for i, id := range ids {
		people[i] = id.UserID
	}
	users, err := tx.GetUsers(ctx, people)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if u := users[id.UserID]; u != nil && u.Role == domain.InstanceOwner {
			if err := ts.DeleteSSOIdentity(ctx, providerID, id.Subject); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) keepsOne(ctx context.Context, ts Store, removing string) error {
	pol, err := ts.GetSSOPolicy(ctx)
	if err != nil || !pol.SSOOnly {
		return err
	}
	list, err := ts.ListSSOProviders(ctx)
	if err != nil {
		return err
	}
	for _, x := range withoutMain(list) {
		if x.Enabled && x.ID != removing {
			return nil
		}
	}
	return problem(409, "last_provider", "SSO-only needs a provider",
		"This is the last enabled provider and SSO-only is on, so nobody but the owner could sign in. Turn SSO-only off first (Team → Single sign-on).")
}

// DeleteProvider removes a provider and its linked identities.
func (s *Service) DeleteProvider(ctx context.Context, p *auth.Principal, id string) error {
	if err := s.admin(ctx, p); err != nil {
		return err
	}
	if err := notMain(id); err != nil {
		return err
	}
	return s.st.Tx(ctx, func(tx store.Tx) error {
		ts, err := ssoStore(tx)
		if err != nil {
			return err
		}
		pv, err := ts.GetSSOProvider(ctx, id)
		if err != nil {
			return err
		}
		if err := s.keepsOne(ctx, ts, id); err != nil {
			return err
		}
		if err := ts.DeleteSSOProvider(ctx, id); err != nil {
			return err
		}
		if err := tx.Emit(store.NewEvent(ctx, domain.TopicInstance, "sso.provider.deleted", id, nil)); err != nil {
			return err
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "sso.provider_deleted", TargetKind: "sso_provider", TargetID: id, TargetName: pv.Name, Before: viewOf(pv)})
	})
}

// clientSecret opens a provider's secret.
func (s *Service) clientSecret(ctx context.Context, pv *domain.SSOProvider) (string, error) {
	b, err := s.st.Sealer().Open(ctx, s.st, secretAD(pv.ID), pv.ClientSecret)
	if err != nil {
		return "", fmt.Errorf("the client secret of provider %s cannot be decrypted (was the master key replaced?): enter it again in Team → Single sign-on: %w", pv.Name, err)
	}
	return string(b), nil
}

// ---- flow ----

// CallbackPath is where providers send the browser back: one address per
// provider (a mix-up defence, RFC 9700 §4.4.2), except GitHub, whose App
// registers the fixed /v1/sso/github/callback.
func CallbackPath(key string) string { return "/v1/sso/" + key + "/callback" }

// GitHubKey is the callback key of GitHub providers.
const GitHubKey = "github"

// RedirectURI is the exact callback address to register at the provider.
func (s *Service) RedirectURI(r *http.Request, key string) string {
	return s.BaseURL(r) + CallbackPath(key)
}

// BaseURL is the address links are built from: sso.redirect_base_url, else
// server.public_url, else the request's own address (development).
func (s *Service) BaseURL(r *http.Request) string {
	base := strings.TrimRight(setRedirectBase.Get(s.cfg, config.Instance), "/")
	if base == "" {
		if _, ok := config.Lookup("server.public_url"); ok {
			base, _ = s.cfg.Resolve("server.public_url", config.Instance).Value.(string)
			base = strings.TrimRight(base, "/")
		}
	}
	if base == "" && r != nil {
		scheme := "http"
		if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			scheme = "https"
		}
		base = scheme + "://" + r.Host
	}
	return base
}

// SafeRedirect keeps a post-login target to a same-origin path.
func SafeRedirect(to string) string {
	if !strings.HasPrefix(to, "/") || strings.HasPrefix(to, "//") || strings.HasPrefix(to, "/\\") ||
		strings.ContainsFunc(to, unicode.IsControl) { // browsers drop tabs and newlines: "/\t/evil.test" is another site
		return "/"
	}
	return to
}

// Start begins a sign-in: it returns the provider's authorization URL and
// the state to set as the StateCookie.
//
// linkUserID, when set (a signed-in user connecting an account), links the
// identity to that user at the callback instead of signing in.
func (s *Service) Start(ctx context.Context, r *http.Request, providerID, redirect, linkUserID string) (authURL, state string, err error) {
	st, err := ssoStore(s.st)
	if err != nil {
		return "", "", err
	}
	if providerID == domain.SSOMain {
		// Connecting needs this instance's password in a POST from our own page (main.go): this request
		// needs only a cookie, and another site can send somebody's browser here.
		return "", "", problem(409, "main_provider", "That is the main instance",
			"Sign in through it with the button on the sign-in page. To connect your account to it, sign in that way once: Kild asks for your password for this instance and connects the two.")
	}
	pv, err := st.GetSSOProvider(ctx, providerID)
	if err != nil || !usable(pv, linkUserID != "") {
		return "", "", problem(404, "provider_not_found", "Sign-in option not available", "This sign-in option was removed or turned off. Reload the sign-in page.")
	}
	key := pv.ID
	if pv.Kind == domain.SSOGitHub {
		key = GitHubKey // one fixed callback, registered in the GitHub App
	}
	f := &flow{provider: pv.ID, verifier: randString(48), nonce: randString(24), redirect: SafeRedirect(redirect), linkUser: linkUserID,
		redirectURI: s.RedirectURI(r, key), expires: s.now().Add(setFlowTTL.Get(s.cfg, config.Instance))}
	state = randString(24)
	authURL, err = s.authorizeURL(ctx, pv, f, state)
	if err != nil {
		return "", "", err
	}
	if err := s.begin(state, f); err != nil {
		return "", "", err
	}
	return authURL, state, nil
}

// FlowTTL is how long a sign-in may take: its cookies live that long.
func (s *Service) FlowTTL() time.Duration { return setFlowTTL.Get(s.cfg, config.Instance) }

// begin remembers a sign-in under way.
func (s *Service) begin(state string, f *flow) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if len(s.flows) >= setFlowMax.Get(s.cfg, config.Instance) {
		for k, x := range s.flows {
			if now.After(x.expires) {
				delete(s.flows, k)
			}
		}
		if len(s.flows) >= setFlowMax.Get(s.cfg, config.Instance) {
			return problem(503, "too_many_sign_ins", "Too many sign-ins in progress", "Try again in a minute (sso.flow.max_pending).")
		}
	}
	s.flows[state] = f
	return nil
}

func (s *Service) take(state, cookie string) (*flow, error) {
	bad := problem(400, "sso_state_mismatch", "Sign-in could not be completed",
		"This sign-in was started in another browser or tab, took longer than sso.flow.ttl, or was already used. Start again from the sign-in page.")
	if state == "" || cookie == "" || subtle.ConstantTimeCompare([]byte(state), []byte(cookie)) != 1 {
		return nil, bad
	}
	s.mu.Lock()
	f := s.flows[state]
	delete(s.flows, state) // one use
	s.mu.Unlock()
	if f == nil || s.now().After(f.expires) {
		return nil, bad
	}
	return f, nil
}

// Claims is what a provider says about the person.
type Claims struct {
	Subject       string
	Email         string
	EmailVerified bool
	Name          string
	Login         string
	AvatarURL     string
	Groups        []string
	// GitHub user-to-server token, already sealed for the identity row.
	AccessToken, RefreshToken string
	TokenExpiresAt            *time.Time
}

func (c *Claims) identity(providerID, userID, email string) *domain.SSOIdentity {
	return &domain.SSOIdentity{ProviderID: providerID, Subject: c.Subject, UserID: userID, Email: email, Login: c.Login,
		AccessToken: c.AccessToken, RefreshToken: c.RefreshToken, TokenExpiresAt: c.TokenExpiresAt}
}

// Result is a finished sign-in.
type Result struct {
	Principal *auth.Principal
	Cookie    string
	Redirect  string
	Created   bool
	Arrival   string // instead of a session: the person says who they are here first (main_signin.go)
}

// Callback finishes a sign-in from the provider's redirect. key is the
// callback path's provider id, or GitHubKey.
func (s *Service) Callback(ctx context.Context, key string, q url.Values, cookie string, meta auth.Meta) (*Result, error) {
	if e := q.Get("error"); e != "" {
		return nil, problem(401, "sso_denied", "The provider refused the sign-in",
			fmt.Sprintf("The provider answered %q (%s). Try again, or ask an admin to check the app registration.", e, truncate(q.Get("error_description"), 200)))
	}
	f, err := s.take(q.Get("state"), cookie)
	if err != nil {
		return nil, err
	}
	st, err := ssoStore(s.st)
	if err != nil {
		return nil, err
	}
	pv, err := st.GetSSOProvider(ctx, f.provider)
	if err != nil || pv.ID == domain.SSOMain || !usable(pv, f.linkUser != "") {
		return nil, errGone()
	}
	if want := map[bool]string{true: GitHubKey, false: pv.ID}[pv.Kind == domain.SSOGitHub]; key != want {
		return nil, problem(400, "sso_mixup", "Sign-in could not be completed", "The answer came back to a different provider than the one the sign-in started with. Start again.")
	}
	claims, err := s.exchange(ctx, pv, f, q)
	if err != nil {
		return nil, err
	}
	var res *Result
	if f.linkUser != "" {
		res, err = s.link(ctx, pv, claims, f.linkUser)
	} else {
		res, err = s.signIn(ctx, pv, claims, meta)
	}
	if err != nil {
		return nil, err
	}
	res.Redirect = f.redirect
	return res, nil
}

func errGone() *Problem {
	return problem(404, "provider_not_found", "Sign-in option not available", "This sign-in option was removed or turned off while you signed in.")
}

// unchanged reads the provider again where the sign-in takes effect: it was read before waiting for the
// provider's answer, and somebody may have turned it off or given it another issuer since.
func unchanged(ctx context.Context, ts Store, pv *domain.SSOProvider, linking bool) error {
	now, err := ts.GetSSOProvider(ctx, pv.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err != nil || !usable(now, linking) || now.Kind != pv.Kind || now.Issuer != pv.Issuer || now.ClientID != pv.ClientID {
		return errGone()
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func (s *Service) exchange(ctx context.Context, pv *domain.SSOProvider, f *flow, q url.Values) (*Claims, error) {
	code := q.Get("code")
	if code == "" {
		return nil, problem(400, "sso_no_code", "Sign-in could not be completed", "The provider sent no authorization code. Start again from the sign-in page.")
	}
	switch pv.Kind {
	case domain.SSOOIDC:
		return s.oidcExchange(ctx, pv, f, q, code)
	case domain.SSOGitHub:
		return s.githubExchange(ctx, pv, f, code)
	}
	return nil, fmt.Errorf("sso: unknown provider kind %q", pv.Kind)
}

// signIn links or creates the account, applies group mappings and opens a session.
func (s *Service) signIn(ctx context.Context, pv *domain.SSOProvider, c *Claims, meta auth.Meta) (*Result, error) {
	if c.Subject == "" {
		return nil, problem(502, "sso_no_subject", "The provider sent no user id", "The provider's answer had no subject. Check the app registration's scopes (openid is required).")
	}
	email := strings.ToLower(strings.TrimSpace(c.Email))
	if email != "" && len(pv.AllowedDomains) > 0 {
		_, dom, _ := strings.Cut(email, "@")
		if !slices.Contains(pv.AllowedDomains, dom) || !c.EmailVerified {
			return nil, problem(403, "sso_domain", "This email domain is not allowed",
				fmt.Sprintf("Only verified addresses at %s may sign in with %s. Sign in with your work account, or ask an admin.", strings.Join(pv.AllowedDomains, ", "), pv.Name))
		}
	}
	res := &Result{}
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		ts, _ := ssoStore(tx)
		if err := unchanged(ctx, ts, pv, false); err != nil {
			return err
		}
		var u *domain.User
		id, err := ts.GetSSOIdentity(ctx, pv.ID, c.Subject)
		switch {
		case err == nil:
			if u, err = tx.GetUser(ctx, id.UserID); err != nil {
				return err
			}
		case errors.Is(err, store.ErrNotFound):
			if email == "" {
				return problem(403, "sso_no_email", "The provider sent no email", "Kild needs an email to create or find your account. Allow the email scope at the provider, or make your email public (GitHub).")
			}
			if existing, err := tx.GetUserByEmail(ctx, email); err == nil {
				if existing.Role == domain.InstanceOwner { // or every admin gets in with a provider of their own
					return problem(409, "sso_unverified_link", "Sign in with your password once",
						"The account with "+email+" is the owner's. An address alone never opens it, because every admin can add a provider that says whatever they like. Sign in with your password, open Team → Linked accounts and connect "+pv.Name+". Then it lets you in.")
				}
				if !c.EmailVerified || !setLinkByEmail.Get(s.cfg, config.Instance) {
					return problem(409, "sso_unverified_link", "Sign in with your password once",
						"An account with "+email+" exists, but the provider did not confirm the address is verified (or linking by email is off), so it cannot be linked automatically. Sign in with your password and link the provider under your account settings, or ask an admin.")
				}
				if unproven, err := addressUnproven(ctx, tx, existing.ID); err != nil {
					return err
				} else if unproven {
					return problem(409, "address_not_checked", "Somebody made an account with your address",
						"The account with "+email+" was made by somebody who came through the main instance, and nobody checked that the address is theirs. If that was you, sign in with the password you chose and connect "+pv.Name+" on your account page. If it was not, ask an admin here to delete that account (Team, Users), and sign in again.")
				}
				u = existing
			} else if !errors.Is(err, store.ErrNotFound) {
				return err
			} else if !pv.AutoCreate {
				return problem(403, "sso_no_account", "No account for this person",
					"There is no Kild account for "+email+" and "+pv.Name+" does not create accounts automatically. Ask an admin for an invite, or to turn on automatic accounts for this provider.")
			} else {
				u = &domain.User{Email: email, Name: c.Name, AvatarURL: c.AvatarURL, Role: domain.InstanceUser}
				if err := s.auth.NewUserTx(ctx, tx, u, ""); err != nil {
					return err
				}
				res.Created = true
			}
		default:
			return err
		}
		if u.DisabledAt != nil {
			return auth.ErrDisabled
		}
		if err := ts.PutSSOIdentity(ctx, c.identity(pv.ID, u.ID, email)); err != nil {
			return err
		}
		ctx := store.WithActor(ctx, u.ID)
		changes, err := applyMappings(ctx, tx, pv, u, c.Groups)
		if err != nil {
			return err
		}
		p, cookie, err := s.auth.OpenSession(ctx, tx, u, meta)
		if err != nil {
			return err
		}
		if err := ts.MarkSSOSession(ctx, p.Session.ID, pv.ID); err != nil {
			return err
		}
		res.Principal, res.Cookie = p, cookie
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "auth.sso_signed_in", ActorID: u.ID, TargetKind: "sso_provider", TargetID: pv.ID, TargetName: pv.Name,
			Meta: map[string]any{"subject": c.Subject, "email": email, "newAccount": res.Created, "groups": c.Groups, "roleChanges": changes}})
	})
	return res, err
}

// link connects the identity to a signed-in user (no new session).
func (s *Service) link(ctx context.Context, pv *domain.SSOProvider, c *Claims, userID string) (*Result, error) {
	if c.Subject == "" {
		return nil, problem(502, "sso_no_subject", "The provider sent no user id", "The provider's answer had no subject.")
	}
	res := &Result{}
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		ts, _ := ssoStore(tx)
		if err := unchanged(ctx, ts, pv, true); err != nil {
			return err
		}
		u, err := tx.GetUser(ctx, userID)
		if err != nil {
			return err
		}
		if id, err := ts.GetSSOIdentity(ctx, pv.ID, c.Subject); err == nil && id.UserID != userID {
			return problem(409, "identity_taken", "That account is linked to someone else",
				"This "+pv.Name+" account already signs in to another Kild user. Unlink it there first, or connect a different account.")
		}
		if err := ts.PutSSOIdentity(ctx, c.identity(pv.ID, u.ID, strings.ToLower(c.Email))); err != nil {
			return err
		}
		if c.EmailVerified && strings.EqualFold(c.Email, u.Email) { // now somebody checked it
			if err := tx.DeleteRecord(ctx, KindUnproven, u.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
		res.Principal = &auth.Principal{User: u}
		ctx := store.WithActor(ctx, u.ID)
		if err := tx.Emit(store.NewEvent(ctx, domain.TopicUser(u.ID), "sso.identity.linked", pv.ID, map[string]any{"providerId": pv.ID, "login": c.Login})); err != nil {
			return err
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "auth.identity_linked", ActorID: u.ID, TargetKind: "sso_provider", TargetID: pv.ID, TargetName: pv.Name,
			Meta: map[string]any{"subject": c.Subject, "login": c.Login}})
	})
	return res, err
}

// Unlink removes one of the caller's linked identities.
func (s *Service) Unlink(ctx context.Context, p *auth.Principal, providerID string) error {
	if p == nil || p.User == nil {
		return auth.ErrUnauthenticated
	}
	return s.st.Tx(ctx, func(tx store.Tx) error {
		ts, err := ssoStore(tx)
		if err != nil {
			return err
		}
		u, err := tx.GetUser(ctx, p.User.ID) // the principal's copy may not carry the password hash
		if err != nil {
			return err
		}
		ids, err := ts.ListSSOIdentities(ctx, u.ID)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if id.ProviderID != providerID {
				continue
			}
			// The main instance is no way in to rely on, so it is never the one that is left.
			if u.PasswordHash == "" && !slices.ContainsFunc(ids, func(o *domain.SSOIdentity) bool { return o.ProviderID != providerID && o.ProviderID != domain.SSOMain }) {
				return problem(409, "last_sign_in", "This is your only way to sign in",
					"Your account has no password and no other linked provider. Connect another provider first, then disconnect this one.")
			}
			if err := ts.DeleteSSOIdentity(ctx, id.ProviderID, id.Subject); err != nil {
				return err
			}
			if providerID == domain.SSOMain { // what came through it ends with it
				if err := auth.EndMainSessions(ctx, tx, u.ID); err != nil {
					return err
				}
			}
			return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "auth.identity_unlinked", TargetKind: "sso_provider", TargetID: providerID,
				Meta: map[string]any{"subject": id.Subject, "login": id.Login}})
		}
		return fmt.Errorf("no linked identity for provider %s: %w", providerID, store.ErrNotFound)
	})
}

// applyMappings gives the roles the person's groups map to (and, with
// SyncRemove, takes mapped roles away when the group is gone). The owner's
// instance role is never touched. Returns a description of the changes.
func applyMappings(ctx context.Context, tx store.Tx, pv *domain.SSOProvider, u *domain.User, groups []string) ([]string, error) {
	if len(pv.Mappings) == 0 {
		return nil, nil
	}
	in := map[string]bool{}
	for _, g := range groups {
		in[g] = true
	}
	var changes []string
	// Instance: admin when any admin mapping matches.
	instanceMapped, wantAdmin := false, false
	wsWant := map[string]string{} // workspace → best role
	wsMapped := map[string]bool{}
	rank := map[string]int{"viewer": 1, "deployer": 2, "member": 3, "admin": 4}
	for _, m := range pv.Mappings {
		switch m.Scope {
		case "instance":
			instanceMapped = true
			wantAdmin = wantAdmin || in[m.Group] && m.Role == "admin"
		case "workspace":
			wsMapped[m.WorkspaceID] = true
			if in[m.Group] && rank[m.Role] > rank[wsWant[m.WorkspaceID]] {
				wsWant[m.WorkspaceID] = m.Role
			}
		}
	}
	if instanceMapped && u.Role != domain.InstanceOwner {
		switch {
		case wantAdmin && u.Role != domain.InstanceAdmin:
			u.Role = domain.InstanceAdmin
			changes = append(changes, "instance: admin")
		case !wantAdmin && u.Role == domain.InstanceAdmin && pv.SyncRemove:
			u.Role = domain.InstanceUser
			changes = append(changes, "instance: user")
		}
		if len(changes) > 0 {
			if err := tx.UpdateUser(ctx, u); err != nil {
				return nil, err
			}
			if err := auth.EndMainSessions(ctx, tx, u.ID); err != nil {
				return nil, err
			}
		}
	}
	if len(wsMapped) == 0 {
		return changes, nil
	}
	own, err := tx.ListMemberships(ctx, store.MembershipFilter{UserID: u.ID})
	if err != nil {
		return nil, err
	}
	have := map[string]string{}
	for _, m := range own {
		if m.Scope == domain.MemberOfWorkspace {
			have[m.ScopeID] = m.Role
		}
	}
	ids := make([]string, 0, len(wsMapped))
	for id := range wsMapped {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, ws := range ids {
		want, cur := wsWant[ws], have[ws]
		switch {
		case want != "" && want != cur && (cur == "" || pv.SyncRemove || rank[want] > rank[cur]):
			if err := tx.PutMembership(ctx, &domain.Membership{Scope: domain.MemberOfWorkspace, ScopeID: ws, UserID: u.ID, Role: want}); err != nil {
				return nil, err
			}
			changes = append(changes, "workspace "+ws+": "+want)
		case want == "" && cur != "" && pv.SyncRemove:
			all, err := tx.ListMemberships(ctx, store.MembershipFilter{Scope: domain.MemberOfWorkspace, ScopeID: ws})
			if err != nil {
				return nil, err
			}
			admins := 0
			for _, m := range all {
				if m.Role == "admin" {
					admins++
				}
			}
			if cur == "admin" && admins <= 1 {
				changes = append(changes, "workspace "+ws+": kept (only admin)")
				continue
			}
			if err := tx.DeleteMembership(ctx, domain.MemberOfWorkspace, ws, u.ID); err != nil {
				return nil, err
			}
			changes = append(changes, "workspace "+ws+": removed")
		}
	}
	return changes, nil
}

// Identities lists a user's linked providers.
func (s *Service) Identities(ctx context.Context, userID string) ([]*domain.SSOIdentity, error) {
	st, err := ssoStore(s.st)
	if err != nil {
		return []*domain.SSOIdentity{}, nil
	}
	list, err := st.ListSSOIdentities(ctx, userID)
	if list == nil {
		list = []*domain.SSOIdentity{}
	}
	return list, err
}
