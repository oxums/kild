// Package access is the core side of access policies and share links' sign-in
// (D199): the policy format (a service's config.access, staged), what each
// route's access check gets (core/router/gate AccessConfig, compiled here),
// the sign-in pages under the reserved path (/.kild/access/*), emailed
// codes, the Kild-account handoff, machine tokens and "sign everyone out".
// The router checks sessions on its own (core/router/gate/access.go); the
// core only signs people in.
package access

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/flags"
)

// Methods a visitor may sign in with.
const (
	MethodPassword  = "password"
	MethodEmail     = "email"
	MethodKild      = "kild"
	MethodSSO       = "sso"
	MethodTailscale = "tailscale"
)

// Policy is a service's access policy: config.access, staged like any
// config. Absent: the nearest default (project, workspace, instance), else public.
type Policy struct {
	Protected bool     `json:"protected" doc:"false: anyone can open the service (the other fields are kept but unused)."`
	Methods   Methods  `json:"methods"`
	Hosts     []string `json:"hosts,omitempty" maxItems:"50" doc:"Protect only these of the service's domains; empty: all of them."`
	Paths     []string `json:"paths,omitempty" maxItems:"50" doc:"Protect only these paths (/admin, /admin/* or /admin/); empty: every path."`
	Bypass    []string `json:"bypass,omitempty" maxItems:"50" doc:"Paths that never ask, e.g. /healthz or /webhooks/* (matched on the path as the router normalises it)."`
	Session   int      `json:"sessionSeconds,omitempty" minimum:"0" doc:"How long a sign-in lasts, in seconds; 0: access.session.max_age."`
}

// Methods are the ways in; any one of them lets a visitor in.
type Methods struct {
	Password  bool         `json:"password,omitempty" doc:"A shared password (set it with PUT /v1/resources/{id}/access/password; stored sealed)."`
	Email     *AllowMethod `json:"email,omitempty" doc:"A code emailed to an allowed address (needs SMTP)."`
	Kild      *AllowMethod `json:"kild,omitempty" doc:"A Kild account that is a member of the project; allow narrows it to some emails or @domains."`
	SSO       *SSOMethod   `json:"sso,omitempty" doc:"Signed in to Kild through single sign-on (any account of the identity provider, member or not); allow narrows it."`
	Tailscale *AllowMethod `json:"tailscale,omitempty" doc:"A tailnet user (routes published through an n/ts exposure only); allow: logins or @domains, empty: everyone on the tailnet."`
	Addresses []string     `json:"addresses,omitempty" maxItems:"200" doc:"Addresses or CIDRs that get in without signing in (an office network)."`
	Tokens    bool         `json:"tokens,omitempty" doc:"Machine tokens (made in Access settings) let programs in with Authorization: Bearer."`
}

// AllowMethod is a method with an optional allow-list of emails, @domains or "*".
type AllowMethod struct {
	Allow []string `json:"allow,omitempty" maxItems:"500" doc:"Emails, @example.com domains, or * (anyone)."`
}

// SSOMethod is single sign-on through the instance's providers.
type SSOMethod struct {
	Provider string   `json:"provider,omitempty" doc:"An SSO provider id; empty: any enabled provider."`
	Allow    []string `json:"allow,omitempty" maxItems:"500" doc:"Emails or @domains; empty: anyone the provider signs in."`
}

// List names the enabled sign-in methods, in the order the page shows them.
func (m Methods) List() []string {
	var out []string
	if m.Kild != nil {
		out = append(out, MethodKild)
	}
	if m.SSO != nil {
		out = append(out, MethodSSO)
	}
	if m.Email != nil {
		out = append(out, MethodEmail)
	}
	if m.Password {
		out = append(out, MethodPassword)
	}
	if m.Tailscale != nil {
		out = append(out, MethodTailscale)
	}
	return out
}

// Hash is the policy's digest: a session signed for another digest is not
// valid, so every policy change ends sessions (the router compares it).
func (p Policy) Hash(passwordSetAt int64) string {
	b, _ := json.Marshal(struct {
		P  Policy
		PW int64
	}{p, passwordSetAt})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

// Need says what a policy requires of the instance (checked when staged).
type Need struct {
	SMTP      bool // emailed codes
	PublicURL bool // Kild account and SSO hand the session over from the instance's own host
}

// Validate checks a policy's shape, and returns what it needs.
func (p Policy) Validate() ([]string, Need) {
	var errs []string
	var need Need
	if !p.Protected {
		return nil, need
	}
	m := p.Methods
	if len(m.List()) == 0 && len(m.Addresses) == 0 && !m.Tokens {
		errs = append(errs, "config.access.methods: a protected service needs at least one way in (a password, emailed codes, Kild accounts, single sign-on, Tailscale, addresses or machine tokens); pick one, or set protected to false")
	}
	if m.Email != nil {
		need.SMTP = true
		if len(m.Email.Allow) == 0 {
			errs = append(errs, "config.access.methods.email.allow: list the emails or @domains that may get a code (or * for anyone with an inbox)")
		}
	}
	if m.Kild != nil || m.SSO != nil {
		need.PublicURL = true
	}
	for name, list := range map[string][]string{"email": allowOf(m.Email), "kild": allowOf(m.Kild), "tailscale": allowOf(m.Tailscale)} {
		for _, a := range list {
			if !validAllow(a) {
				errs = append(errs, fmt.Sprintf("config.access.methods.%s.allow: %q is not an email, an @domain or *", name, a))
			}
		}
	}
	if m.SSO != nil {
		for _, a := range m.SSO.Allow {
			if !validAllow(a) {
				errs = append(errs, fmt.Sprintf("config.access.methods.sso.allow: %q is not an email, an @domain or *", a))
			}
		}
	}
	for _, a := range m.Addresses {
		if _, err := netip.ParsePrefix(a); err != nil {
			if _, err := netip.ParseAddr(a); err != nil {
				errs = append(errs, fmt.Sprintf("config.access.methods.addresses: %q is not an address or CIDR (e.g. 203.0.113.0/24)", a))
			}
		}
	}
	for field, list := range map[string][]string{"paths": p.Paths, "bypass": p.Bypass} {
		for _, pat := range list {
			if !strings.HasPrefix(pat, "/") || strings.ContainsAny(pat, "?#\\ ") || strings.Contains(strings.TrimSuffix(pat, "/*"), "*") {
				errs = append(errs, fmt.Sprintf("config.access.%s: %q is not a path pattern; write /exact, /prefix/ or /prefix/* (no query, no other *)", field, pat))
			}
		}
	}
	for _, h := range p.Hosts {
		if h == "" || strings.ContainsAny(h, "/:* ") {
			errs = append(errs, fmt.Sprintf("config.access.hosts: %q is not one of the service's domains (no scheme, port or path)", h))
		}
	}
	if p.Session < 0 || p.Session > 365*86400 {
		errs = append(errs, "config.access.sessionSeconds: between 0 (the setting) and 31536000 (a year)")
	}
	slices.Sort(errs)
	return errs, need
}

func allowOf(m *AllowMethod) []string {
	if m == nil {
		return nil
	}
	return m.Allow
}

func validAllow(a string) bool {
	a = strings.TrimSpace(a)
	if a == "*" {
		return true
	}
	if strings.HasPrefix(a, "@") {
		return len(a) > 2 && strings.Contains(a, ".") && !strings.ContainsAny(a[1:], "@ ")
	}
	at := strings.LastIndex(a, "@")
	return at > 0 && at < len(a)-1 && !strings.ContainsAny(a, " ")
}

// Allowed reports whether an email is on an allow-list (empty: nobody,
// except where the caller treats empty as everyone).
func Allowed(list []string, email string) bool {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return false
	}
	for _, a := range list {
		a = strings.ToLower(strings.TrimSpace(a))
		if a == "*" || a == email || strings.HasPrefix(a, "@") && strings.HasSuffix(email, a) {
			return true
		}
	}
	return false
}

// Of reads a resource's policy: set (the key exists), and the policy.
func Of(r *domain.Resource) (Policy, bool) {
	var s struct {
		Config struct {
			Access *Policy `json:"access"`
		} `json:"config"`
	}
	if r == nil || len(r.Spec) == 0 || json.Unmarshal(r.Spec, &s) != nil || s.Config.Access == nil {
		return Policy{}, false
	}
	return *s.Config.Access, true
}

// ---- settings ----

var scopes = config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject)

var (
	Flag = flags.Define("access", true, flags.Beta, "Access policies and share links",
		"Sign-in in front of services (password, emailed codes, Kild accounts, single sign-on, Tailscale, addresses, machine tokens) and temporary share links. Off: policies are refused when staged and left out of the routes, so protected services become public; share links stop working.")

	SetSessionMaxAge = config.NewDuration("access.session.max_age", 24*time.Hour,
		config.Desc("Sign-in lasts", "How long a visitor stays signed in to a protected service, unless its policy sets its own."),
		config.UnitOf("ms"), config.Range(60_000, 365*86_400_000), scopes, config.GroupOf("Access"))
	SetClockLeeway = config.NewDuration("access.clock_leeway", 60*time.Second,
		config.Desc("Clock leeway", "How far the clocks of the routers and Kild's server may differ before sessions are refused. Sync both with NTP rather than raising it."),
		config.UnitOf("ms"), config.Range(0, 600_000), config.In(config.ScopeInstance), config.IsAdvanced(), config.GroupOf("Access"))
	SetCodeLifetime = config.NewDuration("access.code.lifetime", 10*time.Minute,
		config.Desc("Emailed code lifetime", "How long an emailed sign-in code works (NIST SP 800-63B allows at most 10 minutes)."),
		config.UnitOf("ms"), config.Range(60_000, 3_600_000), scopes, config.GroupOf("Access"))
	SetCodeAttempts = config.NewInt("access.code.attempts", 5,
		config.Desc("Code attempts", "Wrong codes allowed before the code stops working; a new code keeps the count until the old one would have expired."),
		config.Range(1, 100), scopes, config.GroupOf("Access"))
	SetCodeResend = config.NewDuration("access.code.resend_interval", 60*time.Second,
		config.Desc("Code resend interval", "How soon another code can be sent to the same address for the same service."),
		config.UnitOf("ms"), config.Range(0, 3_600_000), scopes, config.GroupOf("Access"))
	SetPasswordAttempts = config.NewInt("access.password.attempts", 10,
		config.Desc("Password attempts", "Wrong passwords one address may try on one service per access.password.window before it has to wait."),
		config.Range(1, 10_000), scopes, config.GroupOf("Access"))
	SetPasswordWindow = config.NewDuration("access.password.window", 10*time.Minute,
		config.Desc("Password attempts window", "The window access.password.attempts counts over."),
		config.UnitOf("ms"), config.Range(1000, 86_400_000), scopes, config.IsAdvanced(), config.GroupOf("Access"))
	SetHandoffLifetime = config.NewDuration("access.handoff.lifetime", 30*time.Second,
		config.Desc("Sign-in handoff lifetime", "How long the one-time code that carries a Kild or single sign-on sign-in from Kild's own host to the service's host is valid."),
		config.UnitOf("ms"), config.Range(5000, 600_000), config.In(config.ScopeInstance), config.IsAdvanced(), config.GroupOf("Access"))
	SetIdentityLifetime = config.NewDuration("access.identity.lifetime", 5*time.Minute,
		config.Desc("Identity token lifetime", "How long the X-Kild-Identity token the service receives is valid (it is minted per request)."),
		config.UnitOf("ms"), config.Range(10_000, 3_600_000), scopes, config.IsAdvanced(), config.GroupOf("Access"))
	SetReadRetry = config.NewDuration("access.read_retry_interval", 2*time.Second,
		config.Desc("Retry after a failed policy read", "When Kild's database can't be read while routes are built, protected services keep their last policy (or refuse visitors if there is none yet), and the routes are built again after this long."),
		config.UnitOf("ms"), config.Range(1000, 600_000), config.In(config.ScopeInstance), config.IsAdvanced(), config.GroupOf("Access"))
	SetMaxTokens = config.NewInt("access.tokens.max_per_service", 20,
		config.Desc("Machine tokens per service", "How many machine tokens one service may have."),
		config.Range(1, 1000), scopes, config.IsAdvanced(), config.GroupOf("Access"))
)
