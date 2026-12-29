// Package auth is Kild's authentication: local accounts with Argon2id
// passwords, server-side sessions behind an opaque cookie (revocable at once),
// the first-run setup token, and API tokens (personal and project) in the
// kild_<type>_<random>_<checksum> format. Permission decisions are not here:
// they live in core/authz.
package auth

import (
	"cmp"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/store"
)

var (
	setSessionIdle = config.NewDuration("auth.session.idle_timeout", 14*24*time.Hour,
		config.Desc("Session idle timeout", "A browser session ends after this long without a request. Each request slides the expiry forward."),
		config.UnitOf("ms"), config.Range(float64(5*time.Minute/time.Millisecond), float64(365*24*time.Hour/time.Millisecond)))
	setSessionMax = config.NewDuration("auth.session.max_lifetime", 90*24*time.Hour,
		config.Desc("Session maximum lifetime", "A session ends this long after sign-in, however active it is."),
		config.UnitOf("ms"), config.Range(float64(5*time.Minute/time.Millisecond), float64(3650*24*time.Hour/time.Millisecond)))
	setTouchEvery = config.NewDuration("auth.session.touch_interval", time.Minute,
		config.Desc("Last-seen write interval", "How often a session's or token's last-seen time and expiry are written. Higher means fewer database writes."),
		config.UnitOf("ms"), config.Range(1000, float64(24*time.Hour/time.Millisecond)), config.IsAdvanced())
	setCookieSecure = config.NewEnum("auth.session.cookie_secure", "auto", []string{"auto", "always", "never"},
		config.Desc("Secure session cookie", "auto: Secure (and the __Host- prefix) when the request came over HTTPS. always: also behind a TLS-terminating proxy that does not say so."))
	setTokenMax = config.NewDuration("auth.token.max_lifetime", 365*24*time.Hour,
		config.Desc("Token maximum lifetime", "The longest expiry an API token may be given. Every token must expire."),
		config.UnitOf("ms"), config.Range(float64(time.Hour/time.Millisecond), float64(3650*24*time.Hour/time.Millisecond)))
	setLoginFailures = config.NewInt("auth.login.max_failures", 10,
		config.Desc("Sign-in attempts before lockout", "Failed sign-ins allowed per email and address within the lockout window. As many wrong password links, and requests for one, are allowed per address. An IPv6 address counts as its whole /64 network."),
		config.Range(1, 10_000))
	setLoginWindow = config.NewDuration("auth.login.lockout", 15*time.Minute,
		config.Desc("Sign-in lockout window", "How long failed sign-ins are remembered, and how long a locked-out sign-in waits."),
		config.UnitOf("ms"), config.Range(1000, float64(24*time.Hour/time.Millisecond)))
	setSetupCheckFailures = config.NewInt("auth.setup.check_max_failures", 30,
		config.Desc("Setup token checks before lockout", "Wrong setup tokens one address may check within the window (the setup screen checks the token as it is typed)."),
		config.Range(1, 100_000))
	setSetupCheckWindow = config.NewDuration("auth.setup.check_window", 10*time.Minute,
		config.Desc("Setup token check window", "How long wrong setup token checks are remembered, and how long a locked-out address waits."),
		config.UnitOf("ms"), config.Range(1000, float64(24*time.Hour/time.Millisecond)))
)

// Cookie names. The __Host- prefix (RFC 6265bis) pins the cookie to this host
// and path / and requires Secure, so it is used whenever the cookie is Secure.
const (
	CookieName       = "kild_session"
	CookieNameSecure = "__Host-kild_session"
)

var (
	ErrUnauthenticated    = errors.New("not signed in")
	ErrInvalidCredentials = errors.New("wrong email or password")
	ErrSetupDone          = errors.New("setup is already complete")
	ErrBadSetupToken      = errors.New("this setup link is not valid; use the newest link printed by the server")
	ErrWeakPassword       = errors.New("password not accepted")
	ErrDisabled           = errors.New("this account is disabled")
	ErrBadExpiry          = errors.New("invalid token expiry")
	ErrWrongPassword      = errors.New("that password is not right")
)

// RateLimitError says when an attempt may be made again.
type RateLimitError struct {
	RetryAfter time.Duration
	What       string // "failed sign-ins" when empty
}

func (e *RateLimitError) Error() string {
	n, unit := math.Ceil(e.RetryAfter.Seconds()), "second" // rounded up: nobody is told to come back too early
	if n > 90 {
		n, unit = math.Ceil(e.RetryAfter.Minutes()), "minute"
	}
	if n != 1 {
		unit += "s"
	}
	return fmt.Sprintf("There were too many %s. Try again in %.0f %s.", cmp.Or(e.What, "failed sign-ins"), n, unit)
}

// network is what attempts from ip are counted under: an IPv6 machine takes any address of its /64.
func network(ip string) string {
	_, n := router.Bucket(router.Action{}, ip, nil, 64)
	return n
}

// limit is one failure limiter's settings.
type limit struct {
	max    config.IntSetting
	window config.DurationSetting
}

var (
	loginLimit = limit{setLoginFailures, setLoginWindow}
	setupLimit = limit{setSetupCheckFailures, setSetupCheckWindow}
)

// Principal is who made a request: a user through a session or a token.
type Principal struct {
	User    *domain.User
	Session *domain.Session // set for browser sessions
	Token   *domain.Token   // set for API tokens
	// ConfirmedAt is when this browser last entered this instance's own password. Only read for a session
	// that came through the main instance (main.go).
	ConfirmedAt time.Time

	from *Principal // who acts through a Token made for one request (As), nil: nobody else
}

func (p *Principal) UserID() string { return p.User.ID }

// ExpiresAt is when the credential stops working (live connections end then).
func (p *Principal) ExpiresAt() time.Time {
	switch {
	case p.Session != nil:
		return p.Session.ExpiresAt
	case p.Token != nil:
		return p.Token.ExpiresAt
	}
	return time.Time{}
}

// IsAdmin reports an instance owner or admin. It says nothing about what their
// token may do: whoever lets an admin in asks authz.Admin.
func (p *Principal) IsAdmin() bool {
	return p.User.Role == domain.InstanceOwner || p.User.Role == domain.InstanceAdmin
}

// Options configure a Service.
type Options struct {
	Store  store.Store
	Config *config.Resolver
	// ClientIP extracts the caller's address (honouring trusted proxies). nil: RemoteAddr.
	ClientIP func(*http.Request) string
	Now      func() time.Time // tests
}

// Service implements every authentication flow.
type Service struct {
	st       store.Store
	cfg      *config.Resolver
	clientIP func(*http.Request) string
	now      func() time.Time

	mu       sync.Mutex
	failures map[string]*failure

	// PasswordPolicy, when set, runs after a correct password and before the
	// session opens; an error refuses the sign-in (core/sso: SSO-only mode).
	PasswordPolicy func(ctx context.Context, u *domain.User) error
	// PasswordCounts, when set, is the same question before there is a sign-in: an error says that a
	// password of u would open nothing here, so none is changed or set.
	PasswordCounts func(ctx context.Context, u *domain.User) error
	// SignedOut, when set, runs in the transaction that ends every session of somebody: instances where they
	// signed in with their account here end theirs too (core/peerauth).
	SignedOut func(ctx context.Context, tx store.Tx, userID string) error
}

type failure struct {
	n     int
	first time.Time
}

func New(o Options) *Service {
	s := &Service{st: o.Store, cfg: o.Config, clientIP: o.ClientIP, now: o.Now, failures: map[string]*failure{}}
	if s.cfg == nil {
		s.cfg = config.NewResolver(nil, nil)
	}
	if s.clientIP == nil {
		s.clientIP = RemoteIP
	}
	if s.now == nil {
		s.now = time.Now
	}
	return s
}

// RemoteIP is the host part of r.RemoteAddr.
func RemoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// Meta is request context recorded on sessions and tokens.
type Meta struct {
	IP        string
	UserAgent string
}

// MetaOf reads Meta from a request.
func (s *Service) MetaOf(r *http.Request) Meta {
	ua := r.UserAgent()
	if len(ua) > 512 {
		ua = ua[:512]
	}
	return Meta{IP: s.clientIP(r), UserAgent: ua}
}

// ---- first run ----

// SetupPending reports whether the instance still waits for its owner.
func (s *Service) SetupPending(ctx context.Context) (bool, error) {
	in, err := s.st.GetInstance(ctx)
	if err != nil {
		return false, err
	}
	return in.SetupCompletedAt == nil, nil
}

// EnsureSetupToken makes a fresh one-time setup token when setup is not done
// and returns it (to print as a link), replacing the previous one. Returns ""
// once setup is complete.
func (s *Service) EnsureSetupToken(ctx context.Context) (string, error) {
	return s.KeepSetupToken(ctx, "")
}

// KeepSetupToken is EnsureSetupToken that returns prev unchanged while it is
// still the current token, so a restart doesn't break the link already printed.
func (s *Service) KeepSetupToken(ctx context.Context, prev string) (string, error) {
	var token string
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		in, err := tx.GetInstance(ctx)
		if err != nil || in.SetupCompletedAt != nil {
			return err
		}
		if prev != "" && in.SetupTokenHash != "" && subtle.ConstantTimeCompare([]byte(domain.HashSecret(prev)), []byte(in.SetupTokenHash)) == 1 {
			token = prev
			return nil
		}
		var hash string
		token, hash = domain.NewSecret(domain.TokenSetup)
		in.SetupTokenHash = hash
		return tx.UpdateInstance(ctx, in)
	})
	return token, err
}

// CheckSetupToken reports whether token is the current setup token, without
// redeeming it (the setup screen checks it as the user types). False once setup is done.
//
// Wrong tokens are limited per address (auth.setup.check_*): ip is the caller's.
func (s *Service) CheckSetupToken(ctx context.Context, token, ip string) (bool, error) {
	key := "setup-check|" + ip
	if wait := s.lockedFor(key, setupLimit); wait > 0 {
		return false, &RateLimitError{RetryAfter: wait, What: "wrong setup tokens"}
	}
	ok, err := s.checkSetupToken(ctx, token)
	if err == nil && !ok {
		s.fail(key, setupLimit)
	}
	return ok, err
}

func (s *Service) checkSetupToken(ctx context.Context, token string) (bool, error) {
	token = strings.TrimSpace(token)
	if typ, err := domain.ParseSecret(token); err != nil || typ != domain.TokenSetup {
		return false, nil // checksum first: a typo never reaches the database
	}
	in, err := s.st.GetInstance(ctx)
	if err != nil || in.SetupCompletedAt != nil || in.SetupTokenHash == "" {
		return false, err
	}
	return subtle.ConstantTimeCompare([]byte(domain.HashSecret(token)), []byte(in.SetupTokenHash)) == 1, nil
}

// SetupInput is the first owner's account.
type SetupInput struct {
	Token, Name, Email, Password string
}

// Setup redeems the setup token: whoever calls it first with the valid token
// becomes the owner, and registration closes. It returns a signed-in session.
func (s *Service) Setup(ctx context.Context, in SetupInput, meta Meta) (*Principal, string, error) {
	if typ, err := domain.ParseSecret(strings.TrimSpace(in.Token)); err != nil || typ != domain.TokenSetup {
		return nil, "", ErrBadSetupToken
	}
	if err := s.CheckPassword(in.Password, in.Name, in.Email); err != nil {
		return nil, "", err
	}
	hash, err := s.HashPassword(in.Password) // before the transaction: hashing is slow
	if err != nil {
		return nil, "", err
	}
	var p *Principal
	var token string
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		inst, err := tx.GetInstance(ctx)
		if err != nil {
			return err
		}
		if inst.SetupCompletedAt != nil {
			return ErrSetupDone
		}
		want := domain.HashSecret(strings.TrimSpace(in.Token))
		if inst.SetupTokenHash == "" || subtle.ConstantTimeCompare([]byte(want), []byte(inst.SetupTokenHash)) != 1 {
			return ErrBadSetupToken
		}
		u := &domain.User{Email: in.Email, Name: strings.TrimSpace(in.Name), PasswordHash: hash, Role: domain.InstanceOwner}
		if err := createUser(ctx, tx, u); err != nil {
			return err
		}
		now := s.now().UTC()
		inst.SetupCompletedAt, inst.SetupTokenHash, inst.RegistrationOpen = &now, "", false
		if err := tx.UpdateInstance(ctx, inst); err != nil {
			return err
		}
		sess, tok, err := s.newSession(ctx, tx, u.ID, "", meta)
		if err != nil {
			return err
		}
		p, token = &Principal{User: u, Session: sess}, tok
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return p, token, nil
}

// CreateUser makes a local account with its personal workspace (admins add
// people this way until invites land).
func (s *Service) CreateUser(ctx context.Context, u *domain.User, password string) error {
	if password != "" {
		if err := s.CheckPassword(password, u.Name, u.Email); err != nil {
			return err
		}
		h, err := s.HashPassword(password)
		if err != nil {
			return err
		}
		u.PasswordHash = h
	}
	return s.st.Tx(ctx, func(tx store.Tx) error { return createUser(ctx, tx, u) })
}

// createUser inserts u and its personal workspace inside tx.
func createUser(ctx context.Context, tx store.Tx, u *domain.User) error {
	if strings.TrimSpace(u.Email) == "" || !strings.Contains(u.Email, "@") {
		return fmt.Errorf("%w: a valid email is required", store.ErrInvalid)
	}
	if u.Name == "" {
		u.Name, _, _ = strings.Cut(u.Email, "@")
	}
	if err := tx.CreateUser(ctx, u); err != nil {
		return err
	}
	ws := &domain.Workspace{
		Name:     u.Name + "'s workspace",
		Slug:     domain.Slugify(u.Name) + "-" + u.ID[len(u.ID)-6:],
		Personal: true,
	}
	if err := tx.CreateWorkspace(ctx, ws, u.ID); err != nil {
		return err
	}
	u.PersonalWorkspaceID = ws.ID
	return tx.UpdateUser(ctx, u)
}

// ---- sign-in ----

// Login checks a password and opens a session. Failed attempts are limited
// per email and address.
func (s *Service) Login(ctx context.Context, email, password string, meta Meta) (p *Principal, token string, err error) {
	for {
		u, err := s.CheckLogin(ctx, email, password, meta.IP)
		if err != nil {
			return nil, "", err
		}
		same := false
		if err := s.st.Tx(ctx, func(tx store.Tx) error {
			now, err := tx.GetUser(ctx, u.ID)
			if err != nil {
				return err
			}
			if same = now.PasswordHash == u.PasswordHash; !same {
				return nil
			}
			p, token, err = s.OpenSession(ctx, tx, now, meta)
			return err
		}); err != nil || same {
			return p, token, err
		}
		// Somebody set a new password while this one was checked, and that ended every session. Or another
		// sign-in only hashed it anew. Checking it once more tells which.
	}
}

// CheckLogin is the whole check of a password sign-in, its limits and its policy, without the session.
func (s *Service) CheckLogin(ctx context.Context, email, password, ip string) (*domain.User, error) {
	u, err := s.st.GetUserByEmail(ctx, email)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	key := strings.ToLower(strings.TrimSpace(email)) + "|" + network(ip)
	if err == nil {
		key += "|" + passwordMark(u) // a new password starts anew, also one that was set on the server's host
	}
	if wait := s.lockedFor(key, loginLimit); wait > 0 {
		return nil, &RateLimitError{RetryAfter: wait}
	}
	if len(password) > setPasswordMax.Get(s.cfg, config.Instance) {
		return nil, ErrInvalidCredentials
	}
	if err != nil || u.PasswordHash == "" {
		_, _ = s.HashPassword(password) // the work of a real check, so that the time says nothing
		s.fail(key, loginLimit)
		return nil, ErrInvalidCredentials
	}
	ok, stale, err := verifyPassword(password, u.PasswordHash, s.params())
	if err != nil || !ok {
		if stale {
			_, _ = s.HashPassword(password) // checked with the lesser settings of its day: that alone would be faster than for nobody
		}
		s.fail(key, loginLimit)
		return nil, ErrInvalidCredentials
	}
	if u.DisabledAt != nil {
		return nil, ErrDisabled
	}
	s.clearFailures(key)
	if s.PasswordPolicy != nil {
		if err := s.PasswordPolicy(ctx, u); err != nil {
			return nil, err
		}
	}
	if stale {
		if h, err := s.HashPassword(password); err == nil && s.st.SetPasswordHash(ctx, u.ID, u.PasswordHash, h) == nil { // best effort: the old hash still works
			u.PasswordHash = h
		}
	}
	return u, nil
}

func (s *Service) lockedFor(key string, l limit) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.failures[key]
	if f == nil {
		return 0
	}
	window := l.window.Get(s.cfg, config.Instance)
	if s.now().Sub(f.first) > window {
		delete(s.failures, key)
		return 0
	}
	if f.n >= l.max.Get(s.cfg, config.Instance) {
		return window - s.now().Sub(f.first)
	}
	return 0
}

func (s *Service) fail(key string, l limit) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if len(s.failures) > 100_000 { // bound memory under a spray attack
		window := max(l.window.Get(s.cfg, config.Instance), setLoginWindow.Get(s.cfg, config.Instance))
		for k, f := range s.failures {
			if now.Sub(f.first) > window {
				delete(s.failures, k)
			}
		}
	}
	f := s.failures[key]
	if f == nil {
		f = &failure{first: now}
		s.failures[key] = f
	}
	f.n++
}

func (s *Service) clearFailures(key string) {
	s.mu.Lock()
	delete(s.failures, key)
	s.mu.Unlock()
}

// Reauthenticate checks a signed-in user's password again before a sensitive
// operation (showing the recovery key, rotating it). Wrong passwords count
// against the sign-in limit, keyed by user.
func (s *Service) Reauthenticate(ctx context.Context, u *domain.User, password string) error {
	return s.reauthenticate(ctx, "reauth|"+u.ID, u, password)
}

func (s *Service) reauthenticate(ctx context.Context, key string, u *domain.User, password string) error {
	if wait := s.lockedFor(key, loginLimit); wait > 0 {
		return &RateLimitError{RetryAfter: wait, What: "wrong passwords"}
	}
	fresh, err := s.st.GetUser(ctx, u.ID)
	if err != nil {
		return err
	}
	if fresh.PasswordHash == "" || len(password) > setPasswordMax.Get(s.cfg, config.Instance) {
		s.fail(key, loginLimit)
		return ErrWrongPassword
	}
	if ok, _, err := verifyPassword(password, fresh.PasswordHash, s.params()); err != nil || !ok {
		s.fail(key, loginLimit)
		return ErrWrongPassword
	}
	s.clearFailures(key)
	return nil
}

// newSession stores a session and returns it with the cookie value. provider is domain.SSOMain for one
// that came through the main instance, else "" (core/sso marks its other providers itself).
func (s *Service) newSession(ctx context.Context, ops store.Ops, userID, provider string, meta Meta) (*domain.Session, string, error) {
	token, hash := domain.NewSecret(domain.TokenSession)
	now := s.now().UTC()
	sess := &domain.Session{UserID: userID, TokenHash: hash, IP: meta.IP, UserAgent: meta.UserAgent, Provider: provider,
		ExpiresAt: s.sessionExpiry(provider, now, now)}
	if err := ops.CreateSession(ctx, sess); err != nil {
		return nil, "", err
	}
	return sess, token, nil
}

// sessionExpiry is worked out again at every touch, so it knows the shorter life of a session that came
// through the main instance: being used does not extend that.
func (s *Service) sessionExpiry(provider string, created, now time.Time) time.Time {
	idle := now.Add(setSessionIdle.Get(s.cfg, config.Instance))
	abs := created.Add(setSessionMax.Get(s.cfg, config.Instance))
	if main := created.Add(s.MainSessionMax()); provider == domain.SSOMain && main.Before(abs) {
		abs = main
	}
	if abs.Before(idle) {
		return abs
	}
	return idle
}

// Logout ends the principal's session (tokens are revoked through RevokeToken).
func (s *Service) Logout(ctx context.Context, p *Principal) error {
	if p == nil || p.Session == nil {
		return nil
	}
	err := s.st.DeleteSession(ctx, p.Session.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

// ---- tokens ----

// TokenInput describes a new API token.
type TokenInput struct {
	Type          domain.TokenType // TokenPersonal or TokenProject
	Name          string
	EnvironmentID string // required for project tokens
	Scopes        []string
	ExpiresAt     time.Time // required; at most auth.token.max_lifetime ahead
	// P2 (core/tokens): deploy and federated tokens and their bindings.
	ProjectID string              // project-wide binding (or the environment's project, for display)
	TrustID   string              // federated: the trust rule that issued it
	Subject   string              // federated: the OIDC subject it was exchanged for
	Source    string              // "cli": minted by the CLI browser sign-in (core/tokens device grant)
	Device    *domain.TokenDevice // with Source "cli": where it was linked from
}

// TokenMaxLifetime is auth.token.max_lifetime (core/tokens caps rotations by it).
func (s *Service) TokenMaxLifetime() time.Duration { return setTokenMax.Get(s.cfg, config.Instance) }

// CreateToken makes a token for userID and returns it with the secret, which
// is shown once and never stored. The caller checks permissions first.
func (s *Service) CreateToken(ctx context.Context, userID string, in TokenInput) (*domain.Token, string, error) {
	return s.CreateTokenIn(ctx, s.st, userID, in)
}

// CreateTokenIn is CreateToken with ops, which may be a Tx.
func (s *Service) CreateTokenIn(ctx context.Context, ops store.Ops, userID string, in TokenInput) (*domain.Token, string, error) {
	switch in.Type {
	case domain.TokenPersonal, domain.TokenProject, domain.TokenDeploy, domain.TokenFederated:
	default:
		return nil, "", fmt.Errorf("%w: token type must be %q, %q, %q or %q", store.ErrInvalid, domain.TokenPersonal, domain.TokenProject, domain.TokenDeploy, domain.TokenFederated)
	}
	if strings.TrimSpace(in.Name) == "" {
		return nil, "", fmt.Errorf("%w: a token needs a name", store.ErrInvalid)
	}
	now := s.now()
	max := setTokenMax.Get(s.cfg, config.Instance)
	switch {
	case in.ExpiresAt.IsZero():
		return nil, "", fmt.Errorf("%w: every token must expire; set expiresAt", ErrBadExpiry)
	case !in.ExpiresAt.After(now):
		return nil, "", fmt.Errorf("%w: expiresAt is in the past", ErrBadExpiry)
	case in.ExpiresAt.Sub(now) > max+time.Minute:
		return nil, "", fmt.Errorf("%w: the longest allowed lifetime is %s (auth.token.max_lifetime)", ErrBadExpiry, max)
	}
	secret, hash := domain.NewSecret(in.Type)
	t := &domain.Token{Type: in.Type, Name: strings.TrimSpace(in.Name), UserID: userID, EnvironmentID: in.EnvironmentID,
		Scopes: in.Scopes, Hash: hash, Hint: domain.SecretHint(secret), ExpiresAt: in.ExpiresAt,
		ProjectID: in.ProjectID, TrustID: in.TrustID, Subject: in.Subject, Source: in.Source, Device: in.Device}
	if err := ops.CreateToken(ctx, t); err != nil {
		return nil, "", err
	}
	return t, secret, nil
}

// ---- per request ----

// Authenticate resolves the caller of r from a Bearer token or the session
// cookie. Two indexed reads (credential, user); last-seen writes are throttled.
func (s *Service) Authenticate(r *http.Request) (*Principal, error) {
	secret := ""
	if h := r.Header.Get("Authorization"); h != "" {
		scheme, rest, _ := strings.Cut(h, " ")
		if !strings.EqualFold(scheme, "Bearer") {
			return nil, ErrUnauthenticated
		}
		secret = strings.TrimSpace(rest)
	} else if c, err := r.Cookie(CookieNameSecure); err == nil {
		secret = c.Value
	} else if c, err := r.Cookie(CookieName); err == nil {
		secret = c.Value
	}
	if secret == "" {
		return nil, ErrUnauthenticated
	}
	p, err := s.authenticate(r.Context(), secret, s.clientIP(r), func(u *domain.User) time.Time { return s.ConfirmedAt(r, u) })
	if err == nil && p.Token != nil && p.Token.Source == domain.SourcePeer && !peerMay(r, p.Token.ID) {
		return nil, ErrPeerToken
	}
	return p, err
}

// AuthenticateSecret resolves a session or token secret.
func (s *Service) AuthenticateSecret(ctx context.Context, secret, ip string) (*Principal, error) {
	return s.authenticate(ctx, secret, ip, func(*domain.User) time.Time { return time.Time{} })
}

// authenticate resolves a secret. confirmed is asked for a session that came through the main instance.
func (s *Service) authenticate(ctx context.Context, secret, ip string, confirmed func(*domain.User) time.Time) (*Principal, error) {
	typ, err := domain.ParseSecret(secret)
	if err != nil {
		return nil, ErrUnauthenticated // checksum rejects typos without a lookup
	}
	hash := domain.HashSecret(secret)
	now := s.now().UTC()
	touch := setTouchEvery.Get(s.cfg, config.Instance)
	switch typ {
	case domain.TokenSession:
		sess, err := s.st.GetSessionByHash(ctx, hash)
		if err != nil {
			return nil, notFoundAsUnauth(err)
		}
		u, err := s.user(ctx, sess.UserID)
		if err != nil {
			return nil, err
		}
		p := &Principal{User: u, Session: sess}
		if sess.Provider == domain.SSOMain {
			p.ConfirmedAt = confirmed(u)
			if err := s.MainMay(u, p.ConfirmedAt); err != nil {
				return nil, fmt.Errorf("%w: %w", ErrUnauthenticated, err)
			}
			if !now.Before(s.sessionExpiry(sess.Provider, sess.CreatedAt, now)) { // the setting was shortened since
				return nil, ErrUnauthenticated
			}
		}
		if now.Sub(sess.LastSeenAt) >= touch {
			sess.LastSeenAt, sess.ExpiresAt = now, s.sessionExpiry(sess.Provider, sess.CreatedAt, now)
			_ = s.st.TouchSession(ctx, sess.ID, sess.LastSeenAt, sess.ExpiresAt)
		}
		return p, nil
	case domain.TokenPersonal, domain.TokenProject, domain.TokenDeploy, domain.TokenFederated:
		t, err := s.st.GetTokenByHash(ctx, hash)
		if err != nil {
			return nil, notFoundAsUnauth(err)
		}
		u, err := s.user(ctx, t.UserID)
		if err != nil {
			return nil, err
		}
		if t.LastUsedAt == nil || now.Sub(*t.LastUsedAt) >= touch || t.LastUsedIP != ip {
			_ = s.st.TouchToken(ctx, t.ID, now, ip)
			t.LastUsedAt, t.LastUsedIP = &now, ip
		}
		return &Principal{User: u, Token: t}, nil
	}
	return nil, ErrUnauthenticated
}

// Revalidate re-reads a principal's credential and user: for long-lived live
// connections, so a revoked session or disabled user is cut off.
func (s *Service) Revalidate(ctx context.Context, p *Principal) error {
	var userID string
	main := false
	switch {
	case p.Session != nil:
		sess, err := s.st.GetSessionByHash(ctx, p.Session.TokenHash)
		if err != nil {
			return notFoundAsUnauth(err)
		}
		userID, main = sess.UserID, sess.Provider == domain.SSOMain
	case p.Token != nil:
		t, err := s.st.GetTokenByHash(ctx, p.Token.Hash)
		if err != nil {
			return notFoundAsUnauth(err)
		}
		userID = t.UserID
	default:
		return ErrUnauthenticated
	}
	u, err := s.user(ctx, userID)
	if err != nil || !main {
		return err
	}
	confirmed := p.ConfirmedAt
	if passwordMark(u) != passwordMark(p.User) {
		confirmed = time.Time{} // a new password asks again, as the cookie does
	}
	if err := s.MainMay(u, confirmed); err != nil {
		return fmt.Errorf("%w: %w", ErrUnauthenticated, err)
	}
	return nil
}

func (s *Service) user(ctx context.Context, id string) (*domain.User, error) {
	u, err := s.st.GetUser(ctx, id)
	if err != nil {
		return nil, notFoundAsUnauth(err)
	}
	if u.DisabledAt != nil {
		return nil, ErrDisabled
	}
	return u, nil
}

func notFoundAsUnauth(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return ErrUnauthenticated
	}
	return err
}

// ---- cookies ----

// Secure says whether r came over https, as the cookies' names and flags have to.
func (s *Service) Secure(r *http.Request) bool {
	switch setCookieSecure.Get(s.cfg, config.Instance) {
	case "always":
		return true
	case "never":
		return false
	}
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// SessionCookie is the session cookie: HttpOnly, SameSite=Lax, Path=/, and
// Secure with the __Host- prefix over HTTPS (OWASP Session Management Cheat Sheet).
func (s *Service) SessionCookie(r *http.Request, token string, expires time.Time) http.Cookie {
	name, sec := CookieName, s.Secure(r)
	if sec {
		name = CookieNameSecure
	}
	return http.Cookie{Name: name, Value: token, Path: "/", Expires: expires, MaxAge: max(1, int(time.Until(expires).Seconds())),
		HttpOnly: true, Secure: sec, SameSite: http.SameSiteLaxMode}
}

// ClearCookies expire both cookie variants.
func (s *Service) ClearCookies(r *http.Request) []http.Cookie {
	out := []http.Cookie{{Name: CookieName, Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.Secure(r), SameSite: http.SameSiteLaxMode}}
	if s.Secure(r) {
		out = append(out, http.Cookie{Name: CookieNameSecure, Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	}
	return out
}
