package tokens

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

var (
	setAudience = config.NewString("tokens.federation.default_audience", "kild",
		config.Desc("Default OIDC audience", "The audience (aud claim) trust rules expect when they set none. CI requests its OIDC token for this audience."))
	setMaxRules = config.NewInt("tokens.federation.max_rules", 50,
		config.Desc("Trust rules per project", "How many federation trust rules one project may have."), config.Range(1, 10_000))
	setAllowHTTPIssuers = config.NewBool("tokens.federation.allow_http_issuers", false,
		config.Desc("Allow http:// OIDC issuers", "Accept trust rules whose issuer is plain http. Only for local testing: anyone on the network path could forge keys."),
		config.IsDangerous())
)

// GitHubIssuer is GitHub Actions' OIDC issuer.
const GitHubIssuer = "https://token.actions.githubusercontent.com"

// Trust is a federation trust rule: OIDC tokens from Issuer for Audience
// whose subject and claims match get a short-lived federated token that acts
// as Owner, narrowed to the binding and scopes.
type Trust struct {
	ID            string            `json:"id"`
	ProjectID     string            `json:"projectId"`
	Name          string            `json:"name"`
	Provider      string            `json:"provider,omitempty" enum:"github,gitlab,custom" doc:"Where the rule was made from (dashboard wizards); informational."`
	Issuer        string            `json:"issuer" doc:"Exact iss claim, e.g. https://token.actions.githubusercontent.com."`
	Audience      string            `json:"audience" doc:"Required aud claim (tokens.federation.default_audience when created empty)."`
	Subject       string            `json:"subject" doc:"Glob for the sub claim: * matches anything (including : and /), ? one character."`
	Claims        map[string]string `json:"claims,omitempty" doc:"More conditions: claim name → glob, e.g. repository → acme/app, ref → refs/heads/main. Array claims match when any element does."`
	EnvironmentID string            `json:"environmentId,omitempty" doc:"Bind issued tokens to this environment; empty: the whole project."`
	Scopes        []string          `json:"scopes,omitempty" doc:"Scopes of issued tokens; empty: everything the owner may do in the binding (never manage)."`
	TTLSeconds    int               `json:"ttlSeconds" doc:"Lifetime of issued tokens (at most tokens.federated.max_ttl)."`
	OwnerID       string            `json:"ownerId" doc:"Issued tokens act as this person: whoever last created or saved the rule."`
	Disabled      bool              `json:"disabled,omitempty"`
	CreatedAt     time.Time         `json:"createdAt"`
	UpdatedAt     time.Time         `json:"updatedAt"`
	LastUsedAt    *time.Time        `json:"lastUsedAt,omitempty"`
	LastSubject   string            `json:"lastSubject,omitempty" doc:"The sub of the last exchanged token."`
	LastIP        string            `json:"lastIp,omitempty"`
	Uses          int               `json:"uses" doc:"Tokens issued so far."`
}

// TrustInput is what a person sets on a rule.
type TrustInput struct {
	Name          string            `json:"name" minLength:"1" maxLength:"100"`
	Provider      string            `json:"provider,omitempty" maxLength:"20" doc:"github, gitlab or custom (informational)."`
	Issuer        string            `json:"issuer" minLength:"1" maxLength:"500"`
	Audience      string            `json:"audience,omitempty" maxLength:"500" doc:"Empty: tokens.federation.default_audience."`
	Subject       string            `json:"subject" minLength:"1" maxLength:"500"`
	Claims        map[string]string `json:"claims,omitempty"`
	EnvironmentID string            `json:"environmentId,omitempty"`
	Scopes        []string          `json:"scopes,omitempty"`
	TTLSeconds    int               `json:"ttlSeconds,omitempty" minimum:"0" doc:"0: tokens.federated.default_ttl."`
	Disabled      bool              `json:"disabled,omitempty"`
}

// ListTrusts returns a project's rules (the caller may read the project).
func (s *Service) ListTrusts(ctx context.Context, p *auth.Principal, projectID string) ([]*Trust, error) {
	if _, err := s.authz.Project(ctx, p, authz.Read, projectID); err != nil {
		return nil, err
	}
	return s.projectTrusts(ctx, projectID)
}

func (s *Service) projectTrusts(ctx context.Context, projectID string) ([]*Trust, error) {
	return s.trusts(ctx, store.RecordFilter{Kind: KindTrust, Scope: "project", ScopeIDs: []string{projectID}})
}

func (s *Service) trusts(ctx context.Context, f store.RecordFilter) ([]*Trust, error) {
	out := []*Trust{}
	page := store.Page{}
	for {
		list, err := s.st.ListRecords(ctx, f, page)
		if err != nil {
			return nil, err
		}
		for _, r := range list.Items {
			if t, err := decodeTrust(r); err == nil {
				out = append(out, t)
			}
		}
		if list.Next == "" {
			return out, nil
		}
		page.After = list.Next
	}
}

// GetTrust returns one rule of a project.
func (s *Service) GetTrust(ctx context.Context, p *auth.Principal, projectID, id string) (*Trust, error) {
	if _, err := s.authz.Project(ctx, p, authz.Read, projectID); err != nil {
		return nil, err
	}
	return s.trust(ctx, projectID, id)
}

func (s *Service) trust(ctx context.Context, projectID, id string) (*Trust, error) {
	r, err := s.st.GetRecord(ctx, KindTrust, id)
	if err != nil {
		return nil, err
	}
	if r.ScopeID != projectID {
		return nil, fmt.Errorf("trust rule %s: %w", id, store.ErrNotFound)
	}
	return decodeTrust(r)
}

func decodeTrust(r *store.Record) (*Trust, error) {
	var t Trust
	if err := json.Unmarshal(r.Data, &t); err != nil {
		return nil, err
	}
	t.ID, t.ProjectID, t.CreatedAt, t.UpdatedAt = r.ID, r.ScopeID, r.CreatedAt, r.UpdatedAt
	return &t, nil
}

func (s *Service) putTrust(ctx context.Context, t *Trust) error {
	data, err := json.Marshal(t)
	if err != nil {
		return err
	}
	r := &store.Record{Kind: KindTrust, ID: t.ID, Scope: "project", ScopeID: t.ProjectID, Data: data, CreatedAt: t.CreatedAt}
	if err := s.st.PutRecord(ctx, r); err != nil {
		return err
	}
	t.ID, t.CreatedAt, t.UpdatedAt = r.ID, r.CreatedAt, r.UpdatedAt
	return nil
}

// CreateTrust adds a rule. Creating (and saving) a rule needs Manage on the
// project: it lets an outside system act as the caller there.
func (s *Service) CreateTrust(ctx context.Context, p *auth.Principal, projectID string, in TrustInput) (*Trust, error) {
	if _, err := s.authz.Project(ctx, p, authz.Manage, projectID); err != nil {
		return nil, err
	}
	if err := CanMint(p, time.Time{}); err != nil {
		return nil, err
	}
	existing, err := s.projectTrusts(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if max := setMaxRules.Get(s.cfg, config.Instance); len(existing) >= max {
		return nil, fmt.Errorf("%w: project has %d trust rules, the most allowed (tokens.federation.max_rules); delete unused ones first", store.ErrInvalid, len(existing))
	}
	t := &Trust{ProjectID: projectID}
	if err := s.apply(ctx, p, t, in, existing); err != nil {
		return nil, err
	}
	return t, s.putTrust(ctx, t)
}

// UpdateTrust replaces a rule's settings. The saver becomes its owner.
func (s *Service) UpdateTrust(ctx context.Context, p *auth.Principal, projectID, id string, in TrustInput) (*Trust, error) {
	if _, err := s.authz.Project(ctx, p, authz.Manage, projectID); err != nil {
		return nil, err
	}
	if err := CanMint(p, time.Time{}); err != nil {
		return nil, err
	}
	t, err := s.trust(ctx, projectID, id)
	if err != nil {
		return nil, err
	}
	existing, err := s.projectTrusts(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if err := s.apply(ctx, p, t, in, existing); err != nil {
		return nil, err
	}
	return t, s.putTrust(ctx, t)
}

// DeleteTrust removes a rule. Tokens it already issued expire on their own.
func (s *Service) DeleteTrust(ctx context.Context, p *auth.Principal, projectID, id string) (*Trust, error) {
	if _, err := s.authz.Project(ctx, p, authz.Manage, projectID); err != nil {
		return nil, err
	}
	t, err := s.trust(ctx, projectID, id)
	if err != nil {
		return nil, err
	}
	return t, s.st.DeleteRecord(ctx, KindTrust, id)
}

// apply validates in and copies it onto t.
func (s *Service) apply(ctx context.Context, p *auth.Principal, t *Trust, in TrustInput, existing []*Trust) error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{store.ErrInvalid}, a...)...)
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return bad("a trust rule needs a name, e.g. “GitHub deploys from main”")
	}
	for _, o := range existing {
		if o.ID != t.ID && strings.EqualFold(o.Name, in.Name) {
			return fmt.Errorf("%w: this project already has a trust rule named %q; pick another name", store.ErrConflict, in.Name)
		}
	}
	u, err := outbound.CheckURL(in.Issuer, setAllowHTTPIssuers.Get(s.cfg, config.Instance))
	if err != nil {
		return bad("issuer: %v (for GitHub Actions use %s)", err, GitHubIssuer)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return bad("issuer: an OIDC issuer URL has no query or fragment (got %s)", in.Issuer)
	}
	in.Issuer = strings.TrimSpace(in.Issuer)
	in.Audience = strings.TrimSpace(in.Audience)
	if in.Audience == "" {
		in.Audience = setAudience.Get(s.cfg, config.Instance)
	}
	in.Subject = strings.TrimSpace(in.Subject)
	if _, err := compileGlob(in.Subject); err != nil {
		return bad("subject: %v", err)
	}
	if len(in.Claims) > 20 {
		return bad("at most 20 claim conditions (got %d)", len(in.Claims))
	}
	claims := map[string]string{}
	for k, v := range in.Claims {
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch k {
		case "":
			return bad("a claim condition has no claim name")
		case "iss", "aud", "sub":
			return bad("claim %q has its own field (issuer, audience, subject); set it there", k)
		case "exp", "nbf", "iat", "jti":
			return bad("claim %q describes the token, not the CI run (Kild checks exp, nbf and iat itself); remove the condition", k)
		}
		if _, err := compileGlob(v); err != nil {
			return bad("claim %s: %v", k, err)
		}
		claims[k] = v
	}
	if err := pins(in.Issuer, in.Subject, claims); err != nil {
		return err
	}
	scopes, err := NormalizeScopes(in.Scopes)
	if err != nil {
		return err
	}
	ttl := in.TTLSeconds
	maxTTL := setFedMaxTTL.Get(s.cfg, config.Instance)
	if ttl == 0 {
		ttl = int(setFedDefaultTTL.Get(s.cfg, config.Instance) / time.Second)
	}
	if ttl < 60 || time.Duration(ttl)*time.Second > maxTTL {
		return bad("token lifetime must be between 60 seconds and %s (tokens.federated.max_ttl); got %ds", human(maxTTL), ttl)
	}
	if in.EnvironmentID != "" {
		_, pr, err := s.authz.Env(ctx, p, authz.Read, in.EnvironmentID)
		if err != nil {
			return err
		}
		if pr.ID != t.ProjectID {
			return bad("environment %s belongs to another project; pick one of this project's environments", in.EnvironmentID)
		}
	}
	if len(claims) == 0 {
		claims = nil
	}
	t.Name, t.Provider, t.Issuer, t.Audience, t.Subject, t.Claims = in.Name, in.Provider, in.Issuer, in.Audience, in.Subject, claims
	t.EnvironmentID, t.Scopes, t.TTLSeconds, t.Disabled, t.OwnerID = in.EnvironmentID, scopes, ttl, in.Disabled, p.User.ID
	return nil
}

// pins refuses rules that would trust every token the issuer signs: for a
// public issuer like GitHub that is every repository in the world.
func pins(issuer, subject string, claims map[string]string) error {
	github := strings.TrimRight(issuer, "/") == GitHubIssuer
	if github {
		// The subject pins once its fixed text covers "repo:<owner>/" (so acme
		// can't be matched by acme-evil); repository claims pin the same way.
		if p := literalPrefix(subject); strings.HasPrefix(p, "repo:") && strings.Contains(p[len("repo:"):], "/") {
			return nil
		}
		for _, k := range []string{"repository", "job_workflow_ref", "workflow_ref"} {
			if v, ok := claims[k]; ok && strings.Contains(literalPrefix(v), "/") {
				return nil
			}
		}
		for _, k := range []string{"repository_id", "repository_owner", "repository_owner_id"} {
			if v, ok := claims[k]; ok && v != "" && literalPrefix(v) == v {
				return nil
			}
		}
		return fmt.Errorf("%w: this rule would accept tokens from every GitHub repository; pin a repository: a subject like repo:acme/app:* or a claim condition repository = acme/app (better: repository_owner_id, which survives renames)", store.ErrInvalid)
	}
	if literalPrefix(subject) != "" {
		return nil
	}
	for _, v := range claims {
		if literalPrefix(v) != "" {
			return nil
		}
	}
	return fmt.Errorf("%w: this rule would accept every token %s signs; make the subject or a claim condition start with fixed text (not * or ?)", store.ErrInvalid, issuer)
}

// ---- matching ----

// TrustCheck is one condition of a rule against one token.
type TrustCheck struct {
	Condition string `json:"condition" doc:"issuer, audience, subject, claim:<name>, signature, expiry, disabled"`
	Expected  string `json:"expected"`
	Actual    string `json:"actual"`
	Pass      bool   `json:"pass"`
	Detail    string `json:"detail,omitempty"`
}

// Evaluate checks claims against the rule's issuer, audience, subject and
// claim conditions (not signature or expiry, which the caller checks).
func (t *Trust) Evaluate(claims map[string]any) ([]TrustCheck, bool) {
	var checks []TrustCheck
	add := func(c TrustCheck) { checks = append(checks, c) }
	iss := strings.Join(claimStrings(claims["iss"]), ",")
	add(TrustCheck{Condition: "issuer", Expected: t.Issuer, Actual: iss, Pass: iss == t.Issuer})
	aud := claimStrings(claims["aud"])
	add(TrustCheck{Condition: "audience", Expected: t.Audience, Actual: strings.Join(aud, ","), Pass: slices.Contains(aud, t.Audience),
		Detail: ifFalse(slices.Contains(aud, t.Audience), "request the OIDC token for audience "+t.Audience)})
	sub := strings.Join(claimStrings(claims["sub"]), ",")
	add(TrustCheck{Condition: "subject", Expected: t.Subject, Actual: sub, Pass: globMatch(t.Subject, sub)})
	keys := make([]string, 0, len(t.Claims))
	for k := range t.Claims {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		vals := claimStrings(claims[k])
		ok := slices.ContainsFunc(vals, func(v string) bool { return globMatch(t.Claims[k], v) })
		c := TrustCheck{Condition: "claim:" + k, Expected: t.Claims[k], Actual: strings.Join(vals, ","), Pass: ok}
		if _, present := claims[k]; !present {
			c.Detail = "the token has no " + k + " claim"
		}
		add(c)
	}
	if t.Disabled {
		add(TrustCheck{Condition: "disabled", Expected: "enabled", Actual: "disabled", Pass: false, Detail: "the rule is turned off"})
	}
	all := true
	for _, c := range checks {
		all = all && c.Pass
	}
	return checks, all
}

func ifFalse(ok bool, s string) string {
	if ok {
		return ""
	}
	return s
}

// claimStrings renders a claim as strings: arrays element-wise, numbers exactly.
func claimStrings(v any) []string {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		return []string{x}
	case json.Number:
		return []string{x.String()}
	case float64:
		return []string{strconv.FormatFloat(x, 'f', -1, 64)}
	case bool:
		return []string{strconv.FormatBool(x)}
	case []any:
		var out []string
		for _, e := range x {
			out = append(out, claimStrings(e)...)
		}
		return out
	case []string:
		return x
	}
	b, _ := json.Marshal(v)
	return []string{string(b)}
}

// ---- globs ----

// compileGlob turns a glob (* any run, ? one character, everything else
// literal) into an anchored regexp.
func compileGlob(pattern string) (*regexp.Regexp, error) {
	if pattern == "" {
		return nil, fmt.Errorf("the pattern is empty; use * to match anything")
	}
	if len(pattern) > 500 {
		return nil, fmt.Errorf("the pattern is longer than 500 characters")
	}
	var b strings.Builder
	b.WriteString(`^`)
	for _, r := range pattern {
		switch r {
		case '*':
			b.WriteString(`.*`)
		case '?':
			b.WriteString(`.`)
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	b.WriteString(`$`)
	return regexp.Compile(b.String())
}

// GlobMatch reports whether s matches the glob pattern.
func GlobMatch(pattern, s string) bool { return globMatch(pattern, s) }

func globMatch(pattern, s string) bool {
	re, err := compileGlob(pattern)
	return err == nil && re.MatchString(s)
}

func literalPrefix(pattern string) string {
	if i := strings.IndexAny(pattern, "*?"); i >= 0 {
		return pattern[:i]
	}
	return pattern
}
