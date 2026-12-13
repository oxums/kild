package sso

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
)

var setDiscoveryCache = config.NewDuration("sso.discovery.cache", time.Hour,
	config.Desc("Provider discovery cache", "How long an OpenID provider's discovery document and keys are reused before being fetched again."),
	config.UnitOf("ms"), config.Range(0, float64(7*24*time.Hour/time.Millisecond)), config.IsAdvanced())

type discovered struct {
	p       *oidc.Provider
	issuer  string
	fetched time.Time
}

var (
	discMu    sync.Mutex
	discCache = map[string]discovered{} // provider id → discovery
)

// Discovery is what a provider's discovery document says (for the admin's test button).
type Discovery struct {
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorizationEndpoint"`
	TokenEndpoint         string   `json:"tokenEndpoint"`
	UserinfoEndpoint      string   `json:"userinfoEndpoint,omitempty"`
	JWKSURI               string   `json:"jwksUri"`
	PKCE                  []string `json:"codeChallengeMethods,omitempty"`
	ScopesSupported       []string `json:"scopesSupported,omitempty"`
	ClaimsSupported       []string `json:"claimsSupported,omitempty"`
	IssParameter          bool     `json:"authorizationResponseIssParameterSupported" doc:"RFC 9207: the provider names itself in its answer (mix-up defence)."`
	RedirectURI           string   `json:"redirectUri" doc:"Register this exact address at the provider."`
}

func (s *Service) discover(ctx context.Context, pv *domain.SSOProvider) (*oidc.Provider, error) {
	discMu.Lock()
	d, ok := discCache[pv.ID]
	discMu.Unlock()
	if ok && d.issuer == pv.Issuer && s.now().Sub(d.fetched) < setDiscoveryCache.Get(s.cfg, config.Instance) {
		return d.p, nil
	}
	p, err := oidc.NewProvider(oidc.ClientContext(ctx, s.httpClient()), pv.Issuer)
	if err != nil {
		return nil, problem(502, "sso_discovery_failed", "The provider's discovery document could not be read",
			fmt.Sprintf("Reading %s/.well-known/openid-configuration failed: %v. Check the issuer URL (it must match the document's \"issuer\" exactly, including any trailing path) and that Kild can reach it (sso.http.timeout).", pv.Issuer, err))
	}
	discMu.Lock()
	discCache[pv.ID] = discovered{p: p, issuer: pv.Issuer, fetched: s.now()}
	discMu.Unlock()
	return p, nil
}

// Test reads a provider's discovery document (OIDC) or checks its App (GitHub).
func (s *Service) Test(ctx context.Context, pv *domain.SSOProvider, redirectURI string) (*Discovery, error) {
	if pv.Kind == domain.SSOGitHub {
		app, err := s.githubApp(ctx, pv)
		if err != nil {
			return nil, err
		}
		return &Discovery{Issuer: app.WebURL, AuthorizationEndpoint: app.WebURL + "/login/oauth/authorize", TokenEndpoint: app.WebURL + "/login/oauth/access_token",
			UserinfoEndpoint: app.APIURL + "/user", PKCE: []string{"S256"}, RedirectURI: redirectURI}, nil
	}
	discMu.Lock()
	delete(discCache, pv.ID) // a test always refetches
	discMu.Unlock()
	p, err := s.discover(ctx, pv)
	if err != nil {
		return nil, err
	}
	var raw struct {
		Issuer   string   `json:"issuer"`
		Auth     string   `json:"authorization_endpoint"`
		Token    string   `json:"token_endpoint"`
		UserInfo string   `json:"userinfo_endpoint"`
		JWKS     string   `json:"jwks_uri"`
		PKCE     []string `json:"code_challenge_methods_supported"`
		Scopes   []string `json:"scopes_supported"`
		Claims   []string `json:"claims_supported"`
		Iss      bool     `json:"authorization_response_iss_parameter_supported"`
	}
	if err := p.Claims(&raw); err != nil {
		return nil, err
	}
	return &Discovery{Issuer: raw.Issuer, AuthorizationEndpoint: raw.Auth, TokenEndpoint: raw.Token, UserinfoEndpoint: raw.UserInfo, JWKSURI: raw.JWKS,
		PKCE: raw.PKCE, ScopesSupported: raw.Scopes, ClaimsSupported: raw.Claims, IssParameter: raw.Iss, RedirectURI: redirectURI}, nil
}

func (s *Service) oauthConfig(ctx context.Context, pv *domain.SSOProvider, redirectURI string) (*oauth2.Config, *oidc.Provider, error) {
	switch pv.Kind {
	case domain.SSOOIDC:
		p, err := s.discover(ctx, pv)
		if err != nil {
			return nil, nil, err
		}
		secret, err := s.clientSecret(ctx, pv)
		if err != nil {
			return nil, nil, err
		}
		scopes := []string{oidc.ScopeOpenID, "email", "profile"}
		for _, sc := range pv.Scopes {
			if sc = strings.TrimSpace(sc); sc != "" && !contains(scopes, sc) {
				scopes = append(scopes, sc)
			}
		}
		return &oauth2.Config{ClientID: pv.ClientID, ClientSecret: secret, Endpoint: p.Endpoint(), RedirectURL: redirectURI, Scopes: scopes}, p, nil
	case domain.SSOGitHub:
		app, err := s.githubApp(ctx, pv)
		if err != nil {
			return nil, nil, err
		}
		// GitHub App user-to-server tokens carry the App's permissions; scopes are ignored.
		return &oauth2.Config{ClientID: app.ClientID, ClientSecret: app.ClientSecret, RedirectURL: redirectURI,
			Endpoint: oauth2.Endpoint{AuthURL: app.WebURL + "/login/oauth/authorize", TokenURL: app.WebURL + "/login/oauth/access_token", AuthStyle: oauth2.AuthStyleInParams}}, nil, nil
	}
	return nil, nil, fmt.Errorf("sso: unknown provider kind %q", pv.Kind)
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func (s *Service) authorizeURL(ctx context.Context, pv *domain.SSOProvider, f *flow, state string) (string, error) {
	oc, _, err := s.oauthConfig(ctx, pv, f.redirectURI)
	if err != nil {
		return "", err
	}
	opts := []oauth2.AuthCodeOption{oauth2.S256ChallengeOption(f.verifier)}
	if pv.Kind == domain.SSOOIDC {
		opts = append(opts, oidc.Nonce(f.nonce))
	}
	return oc.AuthCodeURL(state, opts...), nil
}

func (s *Service) oidcExchange(ctx context.Context, pv *domain.SSOProvider, f *flow, q url.Values, code string) (*Claims, error) {
	oc, p, err := s.oauthConfig(ctx, pv, f.redirectURI)
	if err != nil {
		return nil, err
	}
	var meta struct {
		Issuer string `json:"issuer"`
	}
	_ = p.Claims(&meta) // the issuer was already checked by discovery
	if iss := q.Get("iss"); iss != "" && iss != meta.Issuer {
		return nil, problem(400, "sso_mixup", "Sign-in could not be completed",
			"The answer names a different identity provider ("+iss+") than the one the sign-in started with ("+meta.Issuer+"). Start again; if it repeats, tell an admin.")
	}
	hctx := oidc.ClientContext(ctx, s.httpClient())
	tok, err := oc.Exchange(hctx, code, oauth2.VerifierOption(f.verifier))
	if err != nil {
		return nil, problem(502, "sso_exchange_failed", "The provider did not accept the sign-in",
			fmt.Sprintf("Exchanging the code failed: %v. Check the client id and secret, and that %s is registered as a redirect URI.", err, f.redirectURI))
	}
	rawID, _ := tok.Extra("id_token").(string)
	if rawID == "" {
		return nil, problem(502, "sso_no_id_token", "The provider sent no ID token", "Check that the app registration allows the openid scope.")
	}
	idt, err := p.Verifier(&oidc.Config{ClientID: pv.ClientID, Now: s.now}).Verify(hctx, rawID)
	if err != nil {
		return nil, problem(401, "sso_bad_id_token", "The ID token is not valid", fmt.Sprintf("Verifying the provider's ID token failed: %v. Check the server clock and the client id.", err))
	}
	if idt.Nonce != f.nonce {
		return nil, problem(401, "sso_bad_nonce", "The ID token is not for this sign-in", "Its nonce does not match the sign-in that was started (a replay?). Start again.")
	}
	var raw map[string]any
	if err := idt.Claims(&raw); err != nil {
		return nil, err
	}
	c := &Claims{Subject: idt.Subject}
	fill(c, raw, pv.GroupsClaim)
	if c.Email == "" || len(c.Groups) == 0 && len(pv.Mappings) > 0 {
		if ui, err := p.UserInfo(hctx, oauth2.StaticTokenSource(tok)); err == nil && ui.Subject == idt.Subject {
			var more map[string]any
			if ui.Claims(&more) == nil {
				fill(c, more, pv.GroupsClaim)
			}
		}
	}
	return c, nil
}

// fill reads the standard claims and the groups claim, keeping values already set.
func fill(c *Claims, raw map[string]any, groupsClaim string) {
	str := func(k string) string { v, _ := raw[k].(string); return v }
	if c.Email == "" {
		c.Email = str("email")
		switch v := raw["email_verified"].(type) {
		case bool:
			c.EmailVerified = v
		case string: // some providers send "true"
			c.EmailVerified = v == "true"
		}
	}
	if c.Name == "" {
		c.Name = str("name")
	}
	if c.Login == "" {
		c.Login = str("preferred_username")
	}
	if c.AvatarURL == "" {
		c.AvatarURL = str("picture")
	}
	if groupsClaim == "" {
		groupsClaim = "groups"
	}
	if len(c.Groups) == 0 {
		switch v := raw[groupsClaim].(type) {
		case []any:
			for _, g := range v {
				if s, ok := g.(string); ok {
					c.Groups = append(c.Groups, s)
				}
			}
		case string:
			c.Groups = append(c.Groups, strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' })...)
		}
	}
}
