package tokens

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

var (
	setJWKSTTL = config.NewDuration("tokens.federation.discovery_cache", time.Hour,
		config.Desc("OIDC discovery cache", "How long an issuer's discovery document and signing keys are reused before they are fetched again. Keys with an unknown id are always refetched."),
		config.UnitOf("ms"), config.Range(ms(time.Minute), ms(7*day)), config.IsAdvanced())
	setSkew = config.NewDuration("tokens.federation.clock_skew", time.Minute,
		config.Desc("OIDC clock skew", "How far the issuer's clock may differ from this server's when checking exp, nbf and iat."),
		config.UnitOf("ms"), config.Range(0, ms(10*time.Minute)), config.IsAdvanced())
	setAlgs = config.NewString("tokens.federation.algorithms", "RS256,RS384,RS512,ES256,ES384,PS256,EdDSA",
		config.Desc("Allowed OIDC signing algorithms", "Comma-separated JWS algorithms accepted on exchanged tokens. none and HMAC are never accepted."), config.IsAdvanced())
	setRateMax = config.NewInt("tokens.federation.rate_limit", 60,
		config.Desc("Token exchanges per address", "Exchange requests one address may make per rate window, successful or not."), config.Range(1, 1_000_000))
	setRateWindow = config.NewDuration("tokens.federation.rate_window", time.Minute,
		config.Desc("Token exchange rate window", "The window tokens.federation.rate_limit counts over."),
		config.UnitOf("ms"), config.Range(1000, ms(day)), config.IsAdvanced())
)

// RFC 8693 identifiers.
const (
	GrantTokenExchange = "urn:ietf:params:oauth:grant-type:token-exchange"
	TokenTypeJWT       = "urn:ietf:params:oauth:token-type:jwt"
	TokenTypeIDToken   = "urn:ietf:params:oauth:token-type:id_token"
	TokenTypeAccess    = "urn:ietf:params:oauth:token-type:access_token"
)

// ExchangeRequest is an RFC 8693 token exchange request.
type ExchangeRequest struct {
	GrantType          string `json:"grant_type" form:"grant_type"`
	SubjectToken       string `json:"subject_token" form:"subject_token"`
	SubjectTokenType   string `json:"subject_token_type" form:"subject_token_type"`
	RequestedTokenType string `json:"requested_token_type,omitempty" form:"requested_token_type"`
	Audience           string `json:"audience,omitempty" form:"audience"`
	Scope              string `json:"scope,omitempty" form:"scope"`
	TrustID            string `json:"trust_id,omitempty" form:"trust_id"`
	DeviceCode         string `json:"device_code,omitempty" form:"device_code" doc:"grant_type device_code (RFC 8628 3.4): the device_code from POST /v1/auth/device."`
	ClientID           string `json:"client_id,omitempty" form:"client_id" doc:"Optional; ignored (Kild has no client registration)."`
	IP                 string `json:"-"`
}

// ExchangeResult is a successful exchange.
type ExchangeResult struct {
	Token  *domain.Token
	Secret string
	Trust  *Trust       // token exchange
	User   *domain.User // device_code grant: who approved it
}

// TrustRef names a rule in a 409 (several rules match).
type TrustRef struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	ProjectID string `json:"projectId"`
}

// ExchangeError is an RFC 6749 §5.2 error with Kild's what/why/fix.
type ExchangeError struct {
	Status     int
	Code       string // invalid_request, invalid_grant, invalid_scope, invalid_target, unsupported_grant_type, temporarily_unavailable, slow_down
	What, Why  string
	Fix        string
	RetryAfter time.Duration
	Matches    []TrustRef
	Checks     []TrustCheck // with an explicit trust id: which conditions failed (names only)
}

func (e *ExchangeError) Error() string { return e.Description() }

// Description is error_description: what, why and the fix in one line.
func (e *ExchangeError) Description() string {
	s := e.What + "."
	if e.Why != "" {
		s += " " + e.Why
	}
	if e.Fix != "" {
		s += " Fix: " + e.Fix
	}
	return s
}

func xerr(status int, code, what, why, fix string) *ExchangeError {
	return &ExchangeError{Status: status, Code: code, What: what, Why: why, Fix: fix}
}

// Exchange verifies an OIDC token against the trust rules and issues a
// federated Kild token (RFC 8693). Errors are *ExchangeError.
func (s *Service) Exchange(ctx context.Context, req ExchangeRequest) (*ExchangeResult, error) {
	ctx = store.WithActor(ctx, "system")
	if wait := s.rateLimited(req.IP); wait > 0 {
		e := xerr(http.StatusTooManyRequests, "slow_down", "Too many token exchanges", fmt.Sprintf("This address made more than %d exchange requests in %s (tokens.federation.rate_limit).",
			setRateMax.Get(s.cfg, config.Instance), setRateWindow.Get(s.cfg, config.Instance)), fmt.Sprintf("wait %s and retry; exchange once per job and reuse the token.", wait.Round(time.Second)))
		e.RetryAfter = wait
		return nil, e
	}
	switch req.GrantType {
	case GrantTokenExchange:
	case GrantDeviceCode:
		return s.pollDevice(ctx, req)
	case "":
		return nil, xerr(400, "invalid_request", "grant_type is missing", "Token exchange (RFC 8693) needs grant_type.", "send grant_type="+GrantTokenExchange+" (OIDC token exchange) or "+GrantDeviceCode+" (CLI browser sign-in).")
	default:
		return nil, xerr(400, "unsupported_grant_type", "Unsupported grant_type "+req.GrantType, "This endpoint exchanges OIDC tokens and collects CLI browser sign-ins.", "send grant_type="+GrantTokenExchange+" or "+GrantDeviceCode+".")
	}
	switch req.SubjectTokenType {
	case TokenTypeJWT, TokenTypeIDToken, "":
	default:
		return nil, xerr(400, "invalid_request", "Unsupported subject_token_type "+req.SubjectTokenType, "Kild exchanges OIDC ID tokens (JWTs) only.", "send subject_token_type="+TokenTypeJWT+".")
	}
	if req.RequestedTokenType != "" && req.RequestedTokenType != TokenTypeAccess {
		return nil, xerr(400, "invalid_request", "Unsupported requested_token_type "+req.RequestedTokenType, "Kild issues access tokens only.", "omit requested_token_type or send "+TokenTypeAccess+".")
	}
	raw := strings.TrimSpace(req.SubjectToken)
	if raw == "" {
		return nil, xerr(400, "invalid_request", "subject_token is missing", "The OIDC token to exchange was not sent.",
			"in GitHub Actions run `kild auth exchange` (job permission id-token: write), or send subject_token=<the JWT>.")
	}
	claims, err := PeekClaims(raw)
	if err != nil {
		return nil, xerr(400, "invalid_request", "subject_token is not a JWT", err.Error(), "send the OIDC ID token itself (three base64url parts separated by dots), not a Kild token or an access token.")
	}
	iss, _ := claims["iss"].(string)
	sub, _ := claims["sub"].(string)

	candidates, err := s.candidates(ctx, iss, req.TrustID)
	if err != nil {
		return nil, err
	}
	verified, err := s.verify(ctx, iss, raw)
	if err != nil {
		return nil, err
	}
	claims = verified

	var matched []*Trust
	var named *Trust
	var namedChecks []TrustCheck
	for _, t := range candidates {
		checks, ok := t.Evaluate(claims)
		if req.TrustID != "" {
			named, namedChecks = t, checks
		}
		if ok && (req.Audience == "" || req.Audience == t.Audience) {
			matched = append(matched, t)
		}
	}
	switch {
	case len(matched) == 0 && named != nil:
		e := xerr(400, "invalid_grant", "Trust rule "+named.ID+" does not accept this token", "Failing conditions: "+failing(namedChecks)+". Token subject: "+sub+".",
			"compare the rule with the token's claims: kild tokens trust test "+named.ID+" --jwt <jwt> (or Project › API tokens › Federation › Test).")
		for _, c := range namedChecks {
			if !c.Pass {
				e.Checks = append(e.Checks, TrustCheck{Condition: c.Condition, Actual: c.Actual, Pass: false, Detail: c.Detail}) // expected values stay private
			}
		}
		return nil, e
	case len(matched) == 0 && req.Audience != "":
		return nil, xerr(400, "invalid_target", "No trust rule for audience "+req.Audience, "Rules for issuer "+iss+" match this token, but none with that audience.",
			"omit audience, or request the OIDC token for the audience the rule expects.")
	case len(matched) == 0:
		return nil, xerr(400, "invalid_grant", "No trust rule accepts this token", fmt.Sprintf("Issuer %s, subject %q, audience %q matched none of the rules for this issuer.", iss, sub, strings.Join(claimStrings(claims["aud"]), ",")),
			"check the rule's subject pattern and claim conditions against this subject (kild tokens trust test <trust-id> --jwt <jwt>), and that CI requests the audience the rule expects.")
	case len(matched) > 1:
		e := xerr(http.StatusConflict, "invalid_target", fmt.Sprintf("%d trust rules accept this token", len(matched)), "Kild won't guess which binding and scopes you want.",
			"pass trust_id (kild auth exchange --trust <id>, or KILD_TRUST_ID) naming one of: "+refs(matched)+".")
		for _, t := range matched {
			e.Matches = append(e.Matches, TrustRef{ID: t.ID, Name: t.Name, ProjectID: t.ProjectID})
		}
		return nil, e
	}
	t := matched[0]
	scopes, xe := narrow(t.Scopes, req.Scope)
	if xe != nil {
		return nil, xe
	}
	owner, err := s.st.GetUser(ctx, t.OwnerID)
	if err != nil || owner.DisabledAt != nil {
		return nil, xerr(400, "invalid_grant", "Trust rule "+t.Name+" has no active owner", "Federated tokens act as the person who last saved the rule, and that account is gone or disabled.",
			"a project manager re-saves the rule (Project › API tokens › Federation › Edit › Save) to become its owner.")
	}
	if ok := s.ownerReaches(ctx, owner, t); !ok {
		return nil, xerr(400, "invalid_grant", "Trust rule "+t.Name+"'s owner lost access", owner.Email+" can no longer deploy to the rule's binding, and federated tokens act as them.",
			"give them back access, or have someone with access re-save the rule.")
	}
	ttl := min(time.Duration(t.TTLSeconds)*time.Second, setFedMaxTTL.Get(s.cfg, config.Instance))
	if ttl <= 0 {
		ttl = setFedDefaultTTL.Get(s.cfg, config.Instance)
	}
	projectID, envID := t.ProjectID, t.EnvironmentID
	name := t.Name + " · " + sub
	if len(name) > 200 {
		name = name[:200]
	}
	tok, secret, err := s.auth.CreateToken(ctx, owner.ID, auth.TokenInput{Type: domain.TokenFederated, Name: name, ProjectID: projectID,
		EnvironmentID: envID, Scopes: scopes, ExpiresAt: s.now().Add(ttl), TrustID: t.ID, Subject: sub})
	if err != nil {
		return nil, err
	}
	now := s.now().UTC()
	t.LastUsedAt, t.LastSubject, t.LastIP, t.Uses = &now, sub, req.IP, t.Uses+1
	if err := s.putTrust(ctx, t); err != nil {
		s.log.Warn("record trust use", "trust", t.ID, "err", err)
	}
	return &ExchangeResult{Token: tok, Secret: secret, Trust: t}, nil
}

func failing(checks []TrustCheck) string {
	var names []string
	for _, c := range checks {
		if !c.Pass {
			names = append(names, c.Condition)
		}
	}
	return strings.Join(names, ", ")
}

func refs(ts []*Trust) string {
	var out []string
	for _, t := range ts {
		out = append(out, t.ID+" ("+t.Name+")")
	}
	return strings.Join(out, ", ")
}

// candidates are the enabled rules for iss (or the one named rule).
func (s *Service) candidates(ctx context.Context, iss, trustID string) ([]*Trust, error) {
	noRule := xerr(400, "invalid_grant", "No trust rule accepts tokens from "+iss, "Kild only exchanges OIDC tokens a project has a trust rule for.",
		"add one: kild tokens trust create --project <id> --issuer "+iss+" … (or Project › API tokens › Federation).")
	if trustID != "" {
		r, err := s.st.GetRecord(ctx, KindTrust, trustID)
		if errors.Is(err, store.ErrNotFound) {
			return nil, xerr(400, "invalid_target", "No trust rule "+trustID, "trust_id names no rule: it was deleted or mistyped.", "copy the id from kild tokens trust list --project <id>.")
		}
		if err != nil {
			return nil, err
		}
		t, err := decodeTrust(r)
		if err != nil {
			return nil, err
		}
		if t.Issuer != iss {
			return nil, xerr(400, "invalid_grant", "Trust rule "+trustID+" is for another issuer", "The token was issued by "+iss+".", "use a rule for this issuer, or a token from the rule's issuer.")
		}
		return []*Trust{t}, nil
	}
	all, err := s.trusts(ctx, store.RecordFilter{Kind: KindTrust, Scope: "project"})
	if err != nil {
		return nil, err
	}
	var out []*Trust
	for _, t := range all {
		if t.Issuer == iss && !t.Disabled {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return nil, noRule
	}
	return out, nil
}

// narrow intersects requested scopes (space-separated) with the rule's.
func narrow(ruleScopes []string, requested string) ([]string, *ExchangeError) {
	if strings.TrimSpace(requested) == "" {
		return ruleScopes, nil
	}
	req, err := NormalizeScopes(strings.Fields(requested))
	if err != nil {
		return nil, xerr(400, "invalid_scope", "scope is not valid", err.Error(), "send space-separated scopes such as \"read deploy\", or omit scope.")
	}
	if len(ruleScopes) == 0 || slices.Contains(ruleScopes, "*") {
		return req, nil
	}
	for _, sc := range req {
		if !slices.Contains(ruleScopes, sc) {
			return nil, xerr(400, "invalid_scope", "Scope "+sc+" is wider than the rule allows", "The rule issues tokens with: "+strings.Join(ruleScopes, " ")+".", "request a subset of those, or omit scope.")
		}
	}
	return req, nil
}

// ownerReaches: the owner may still deploy to the binding (so the token would work).
func (s *Service) ownerReaches(ctx context.Context, owner *domain.User, t *Trust) bool {
	p := &auth.Principal{User: owner}
	if t.EnvironmentID != "" {
		_, _, err := s.authz.Env(ctx, p, authz.Deploy, t.EnvironmentID)
		return err == nil
	}
	_, err := s.authz.Project(ctx, p, authz.Deploy, t.ProjectID)
	return err == nil
}

// ---- verification ----

type providerEntry struct {
	p  *oidc.Provider
	at time.Time
}

func (s *Service) outboundClient() *http.Client { return outbound.Client(s.cfg) }

// provider returns the issuer's discovery and key set, cached for tokens.federation.discovery_cache.
func (s *Service) provider(ctx context.Context, issuer string) (*oidc.Provider, error) {
	s.provMu.Lock()
	e, ok := s.providers[issuer]
	s.provMu.Unlock()
	if ok && s.now().Sub(e.at) < setJWKSTTL.Get(s.cfg, config.Instance) {
		return e.p, nil
	}
	// The provider keeps the client for later key fetches; ctx only bounds discovery.
	p, err := oidc.NewProvider(oidc.ClientContext(ctx, s.client()), issuer)
	if err != nil {
		return nil, err
	}
	s.provMu.Lock()
	s.providers[issuer] = providerEntry{p: p, at: s.now()}
	s.provMu.Unlock()
	return p, nil
}

// verify checks the signature (keys from the issuer's discovery document),
// issuer, algorithm, exp, nbf and iat; it returns the verified claims.
func (s *Service) verify(ctx context.Context, issuer, raw string) (map[string]any, error) {
	p, err := s.provider(ctx, issuer)
	if err != nil {
		var be *outbound.BlockedError
		if errors.As(err, &be) {
			return nil, xerr(400, "invalid_grant", "Kild may not reach issuer "+issuer, be.Error()+".", "an admin allows it with outbound.allowed_hosts, or use a public issuer.")
		}
		return nil, xerr(http.StatusServiceUnavailable, "temporarily_unavailable", "Can't load "+issuer+"'s OIDC discovery document",
			err.Error()+".", "retry in a moment; if it keeps failing, check the issuer URL in the trust rule and that this server can reach "+issuer+"/.well-known/openid-configuration.")
	}
	algs := strings.Split(setAlgs.Get(s.cfg, config.Instance), ",")
	for i := range algs {
		algs[i] = strings.TrimSpace(algs[i])
	}
	algs = slices.DeleteFunc(algs, func(a string) bool { return a == "" || a == "none" || strings.HasPrefix(a, "HS") })
	v := p.Verifier(&oidc.Config{SkipClientIDCheck: true, SkipExpiryCheck: true, SupportedSigningAlgs: algs})
	idt, err := v.Verify(ctx, raw)
	if err != nil {
		return nil, xerr(400, "invalid_grant", "The OIDC token's signature or issuer is not valid", err.Error()+".",
			"send the token exactly as the CI provider issued it; allowed algorithms are tokens.federation.algorithms ("+strings.Join(algs, ",")+").")
	}
	claims := map[string]any{}
	dec := json.NewDecoder(bytes.NewReader(rawClaims(idt)))
	dec.UseNumber()
	if err := dec.Decode(&claims); err != nil {
		return nil, xerr(400, "invalid_request", "The OIDC token's claims are not JSON", err.Error(), "send a standard OIDC ID token.")
	}
	skew := setSkew.Get(s.cfg, config.Instance)
	now := s.now()
	if idt.Expiry.IsZero() {
		return nil, xerr(400, "invalid_grant", "The OIDC token has no expiry", "Kild only accepts tokens with an exp claim.", "use the CI provider's standard ID token.")
	}
	if now.After(idt.Expiry.Add(skew)) {
		return nil, xerr(400, "invalid_grant", "The OIDC token expired", fmt.Sprintf("It expired at %s (now %s, allowed clock skew %s).", idt.Expiry.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339), skew),
			"request a fresh token right before exchanging (GitHub's live about 5 minutes), and check this server's clock (timedatectl).")
	}
	if nbf, ok := numericDate(claims["nbf"]); ok && now.Add(skew).Before(nbf) {
		return nil, xerr(400, "invalid_grant", "The OIDC token is not valid yet", "Its nbf is "+nbf.UTC().Format(time.RFC3339)+".", "check this server's clock (timedatectl) or raise tokens.federation.clock_skew.")
	}
	if !idt.IssuedAt.IsZero() && now.Add(skew).Before(idt.IssuedAt) {
		return nil, xerr(400, "invalid_grant", "The OIDC token was issued in the future", "Its iat is "+idt.IssuedAt.UTC().Format(time.RFC3339)+".", "check this server's clock (timedatectl) or raise tokens.federation.clock_skew.")
	}
	return claims, nil
}

func rawClaims(t *oidc.IDToken) []byte {
	var m json.RawMessage
	if err := t.Claims(&m); err != nil {
		return []byte("{}")
	}
	return m
}

func numericDate(v any) (time.Time, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		return time.Unix(int64(f), 0), err == nil
	case float64:
		return time.Unix(int64(x), 0), true
	}
	return time.Time{}, false
}

// PeekClaims decodes a JWT's claims without verifying it (to find the issuer).
func PeekClaims(raw string) (map[string]any, error) {
	parts := strings.Split(strings.TrimSpace(raw), ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("a JWT has three dot-separated parts; this has %d", len(parts))
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil, fmt.Errorf("the payload is not base64url: %v", err)
	}
	claims := map[string]any{}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	if err := dec.Decode(&claims); err != nil {
		return nil, fmt.Errorf("the payload is not a JSON object: %v", err)
	}
	if _, ok := claims["iss"].(string); !ok {
		return nil, errors.New("it has no iss (issuer) claim")
	}
	return claims, nil
}

// ---- rate limit ----

type window struct {
	n     int
	start time.Time
}

// rateLimited counts an attempt from ip and returns how long to wait when over the limit.
func (s *Service) rateLimited(ip string) time.Duration {
	max, win := setRateMax.Get(s.cfg, config.Instance), setRateWindow.Get(s.cfg, config.Instance)
	now := s.now()
	s.rateMu.Lock()
	defer s.rateMu.Unlock()
	if len(s.rates) > 10_000 { // drop finished windows so the map stays small
		for k, w := range s.rates {
			if now.Sub(w.start) >= win {
				delete(s.rates, k)
			}
		}
	}
	w := s.rates[ip]
	if w == nil || now.Sub(w.start) >= win {
		w = &window{start: now}
		s.rates[ip] = w
	}
	w.n++
	if w.n > max {
		return w.start.Add(win).Sub(now)
	}
	return 0
}

// ---- dry run ----

// TestInput is a dry run of a rule against a token or claims.
type TestInput struct {
	TrustID string         `json:"trustId,omitempty" doc:"A saved rule of this project to test."`
	Rule    *TrustInput    `json:"rule,omitempty" doc:"Or an unsaved rule (the create form)."`
	Token   string         `json:"token,omitempty" doc:"A JWT to test; its signature is checked when verify is true."`
	Claims  map[string]any `json:"claims,omitempty" doc:"Or the claims as JSON (nothing to verify)."`
	Verify  bool           `json:"verify,omitempty" doc:"Also check the token's signature and expiry against the issuer (fetches its keys)."`
}

// TestResult says which conditions pass.
type TestResult struct {
	Match   bool           `json:"match"`
	Checks  []TrustCheck   `json:"checks"`
	Claims  map[string]any `json:"claims" doc:"The claims tested (decoded from the token)."`
	Subject string         `json:"subject"`
}

// TestTrust evaluates a saved or unsaved rule against a token or claims.
func (s *Service) TestTrust(ctx context.Context, p *auth.Principal, projectID string, in TestInput) (*TestResult, error) {
	if _, err := s.authz.Project(ctx, p, authz.Read, projectID); err != nil {
		return nil, err
	}
	var t *Trust
	switch {
	case in.TrustID != "":
		var err error
		if t, err = s.trust(ctx, projectID, in.TrustID); err != nil {
			return nil, err
		}
	case in.Rule != nil:
		r := *in.Rule
		if strings.TrimSpace(r.Audience) == "" {
			r.Audience = setAudience.Get(s.cfg, config.Instance)
		}
		t = &Trust{Name: r.Name, Issuer: strings.TrimSpace(r.Issuer), Audience: strings.TrimSpace(r.Audience), Subject: strings.TrimSpace(r.Subject), Claims: r.Claims, Disabled: r.Disabled}
	default:
		return nil, fmt.Errorf("%w: pass trustId (a saved rule) or rule (an unsaved one)", store.ErrInvalid)
	}
	claims := in.Claims
	var extra []TrustCheck
	if strings.TrimSpace(in.Token) != "" {
		c, err := PeekClaims(in.Token)
		if err != nil {
			return nil, fmt.Errorf("%w: token is not a JWT: %v", store.ErrInvalid, err)
		}
		claims = c
		if in.Verify {
			iss, _ := c["iss"].(string)
			chk := TrustCheck{Condition: "signature", Expected: "valid, signed by " + t.Issuer, Pass: true, Actual: "valid"}
			if iss != t.Issuer {
				chk.Pass, chk.Actual, chk.Detail = false, "not checked", "the token's issuer is not the rule's"
			} else if verified, err := s.verify(ctx, iss, in.Token); err != nil {
				chk.Pass, chk.Actual = false, "invalid"
				var xe *ExchangeError
				if errors.As(err, &xe) {
					chk.Detail = xe.Description()
				} else {
					chk.Detail = err.Error()
				}
			} else {
				claims = verified
			}
			extra = append(extra, chk)
		}
	}
	if claims == nil {
		return nil, fmt.Errorf("%w: pass token (a JWT) or claims (a JSON object) to test against", store.ErrInvalid)
	}
	checks, ok := t.Evaluate(claims)
	for _, c := range extra {
		ok = ok && c.Pass
	}
	sub, _ := claims["sub"].(string)
	return &TestResult{Match: ok, Checks: append(extra, checks...), Claims: claims, Subject: sub}, nil
}
