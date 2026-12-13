package sso

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

// GitHub sign-in uses the instance's GitHub App (the g/github instance named
// by the provider): its user-to-server OAuth flow, with PKCE and state. The
// user's token is kept, sealed, so the repository picker can act as them
// (GitHubUserToken). Groups are "org" and "org/team-slug".

func (s *Service) githubApp(ctx context.Context, pv *domain.SSOProvider) (*GitHubApp, error) {
	if s.ghApp == nil || pv.SourceInstanceID == "" {
		return nil, problem(503, "github_app_missing", "GitHub sign-in is not set up",
			"GitHub sign-in uses the GitHub App of a g/github instance. Create the App (Settings → Components → GitHub → Create GitHub App), then pick it in Team → Single sign-on.")
	}
	app, err := s.ghApp(ctx, pv.SourceInstanceID)
	if err != nil {
		return nil, err
	}
	if app.ClientID == "" || app.ClientSecret == "" {
		return nil, problem(503, "github_app_incomplete", "The GitHub App has no client secret",
			"The g/github instance "+pv.SourceInstanceID+" has no client id or client secret. Generate a client secret in the App's settings on GitHub and save it in Settings → Components.")
	}
	app.WebURL, app.APIURL = strings.TrimRight(app.WebURL, "/"), strings.TrimRight(app.APIURL, "/")
	if app.WebURL == "" {
		app.WebURL = "https://github.com"
	}
	if app.APIURL == "" {
		app.APIURL = "https://api.github.com"
	}
	return app, nil
}

func (s *Service) githubExchange(ctx context.Context, pv *domain.SSOProvider, f *flow, code string) (*Claims, error) {
	oc, _, err := s.oauthConfig(ctx, pv, f.redirectURI)
	if err != nil {
		return nil, err
	}
	app, _ := s.githubApp(ctx, pv)
	hctx := context.WithValue(ctx, oauth2.HTTPClient, s.httpClient())
	tok, err := oc.Exchange(hctx, code, oauth2.VerifierOption(f.verifier))
	if err != nil {
		return nil, problem(502, "sso_exchange_failed", "GitHub did not accept the sign-in",
			fmt.Sprintf("Exchanging the code failed: %v. Check the App's client secret, and that %s is one of the App's callback URLs.", err, f.redirectURI))
	}
	var user struct {
		ID        int64  `json:"id"`
		Login     string `json:"login"`
		Name      string `json:"name"`
		Email     string `json:"email"`
		AvatarURL string `json:"avatar_url"`
	}
	if err := s.ghGet(ctx, app.APIURL+"/user", tok.AccessToken, &user); err != nil {
		return nil, err
	}
	c := &Claims{Subject: strconv.FormatInt(user.ID, 10), Login: user.Login, Name: firstNonEmpty(user.Name, user.Login), AvatarURL: user.AvatarURL}
	var emails []struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified bool   `json:"verified"`
	}
	if err := s.ghGet(ctx, app.APIURL+"/user/emails", tok.AccessToken, &emails); err == nil {
		for _, e := range emails {
			if e.Primary {
				c.Email, c.EmailVerified = e.Email, e.Verified
			}
		}
	}
	if c.Email == "" && user.Email != "" { // public profile email; GitHub does not say it is verified
		c.Email = user.Email
	}
	if len(pv.Mappings) > 0 {
		var orgs []struct {
			Login string `json:"login"`
		}
		if s.ghGet(ctx, app.APIURL+"/user/orgs?per_page=100", tok.AccessToken, &orgs) == nil {
			for _, o := range orgs {
				c.Groups = append(c.Groups, o.Login)
			}
		}
		var teams []struct {
			Slug string `json:"slug"`
			Org  struct {
				Login string `json:"login"`
			} `json:"organization"`
		}
		if s.ghGet(ctx, app.APIURL+"/user/teams?per_page=100", tok.AccessToken, &teams) == nil {
			for _, t := range teams {
				c.Groups = append(c.Groups, t.Org.Login+"/"+t.Slug)
			}
		}
	}
	if err := s.sealTokens(ctx, pv, c, tok); err != nil {
		return nil, err
	}
	return c, nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func tokenAD(pv, kind string) string { return "sso/" + pv + "/" + kind }

func (s *Service) sealTokens(ctx context.Context, pv *domain.SSOProvider, c *Claims, tok *oauth2.Token) error {
	var err error
	if c.AccessToken, err = s.st.Sealer().Seal(ctx, s.st, secrets.Instance, tokenAD(pv.ID, "access_token"), []byte(tok.AccessToken)); err != nil {
		return err
	}
	if tok.RefreshToken != "" {
		if c.RefreshToken, err = s.st.Sealer().Seal(ctx, s.st, secrets.Instance, tokenAD(pv.ID, "refresh_token"), []byte(tok.RefreshToken)); err != nil {
			return err
		}
	}
	if !tok.Expiry.IsZero() {
		t := tok.Expiry.UTC()
		c.TokenExpiresAt = &t
	}
	return nil
}

func (s *Service) ghGet(ctx context.Context, url, token string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := s.httpClient().Do(req)
	if err != nil {
		return problem(502, "github_unreachable", "GitHub could not be reached", fmt.Sprintf("Calling %s failed: %v. Check the server's internet access.", url, err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return problem(502, "github_error", "GitHub refused a request", fmt.Sprintf("%s answered %s.", url, resp.Status))
	}
	return json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 4<<20)).Decode(out)
}

// ErrNoGitHubIdentity: the user has not connected a GitHub account.
var ErrNoGitHubIdentity = errors.New("no GitHub account is connected to this Kild account: connect one in your account settings (Connect GitHub)")

// GitHubUserToken returns a user's GitHub user-to-server token (refreshing it
// when it expired) and their GitHub login, for the repository picker (envs).
// instanceID picks the g/github instance; "" takes any GitHub identity.
func (s *Service) GitHubUserToken(ctx context.Context, userID, instanceID string) (token, login string, err error) {
	st, err := ssoStore(s.st)
	if err != nil {
		return "", "", err
	}
	ids, err := st.ListSSOIdentities(ctx, userID)
	if err != nil {
		return "", "", err
	}
	for _, id := range ids {
		pv, err := st.GetSSOProvider(ctx, id.ProviderID)
		if err != nil || pv.Kind != domain.SSOGitHub || id.AccessToken == "" || instanceID != "" && pv.SourceInstanceID != instanceID {
			continue
		}
		if id.TokenExpiresAt == nil || s.now().Add(time.Minute).Before(*id.TokenExpiresAt) {
			b, err := s.st.Sealer().Open(ctx, s.st, tokenAD(pv.ID, "access_token"), id.AccessToken)
			return string(b), id.Login, err
		}
		if id.RefreshToken == "" {
			return "", "", fmt.Errorf("the GitHub token of %s expired and cannot be refreshed: connect GitHub again", id.Login)
		}
		refresh, err := s.st.Sealer().Open(ctx, s.st, tokenAD(pv.ID, "refresh_token"), id.RefreshToken)
		if err != nil {
			return "", "", err
		}
		oc, _, err := s.oauthConfig(ctx, pv, "")
		if err != nil {
			return "", "", err
		}
		hctx := context.WithValue(ctx, oauth2.HTTPClient, s.httpClient())
		tok, err := oc.TokenSource(hctx, &oauth2.Token{RefreshToken: string(refresh), Expiry: time.Unix(1, 0)}).Token()
		if err != nil {
			return "", "", fmt.Errorf("refreshing the GitHub token of %s failed (%v): connect GitHub again", id.Login, err)
		}
		c := &Claims{Subject: id.Subject, Login: id.Login}
		if err := s.sealTokens(ctx, pv, c, tok); err != nil {
			return "", "", err
		}
		if err := st.PutSSOIdentity(ctx, c.identity(pv.ID, userID, id.Email)); err != nil {
			return "", "", err
		}
		return tok.AccessToken, id.Login, nil
	}
	return "", "", fmt.Errorf("%w: %w", store.ErrNotFound, ErrNoGitHubIdentity)
}
