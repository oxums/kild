package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// OAuth is an OAuth 2.0 authorization-code connection to a forge (RFC 6749
// §4.1, refresh per §6). GitLab and Gitea rotate the refresh token on every
// refresh, so the current pair lives in the component's state directory, not
// in its config: losing it means signing in again, never a stale token.
type OAuth struct {
	Name         string // "GitLab"
	AuthorizeURL string // https://gitlab.com/oauth/authorize
	TokenURL     string // https://gitlab.com/oauth/token
	ClientID     string
	ClientSecret string
	Scopes       string // space separated
	StateDir     string
	HC           *http.Client
	Margin       time.Duration // refresh this long before expiry

	mu  sync.Mutex
	tok *oauthToken
}

type oauthToken struct {
	Access    string    `json:"accessToken"`
	Refresh   string    `json:"refreshToken"`
	ExpiresAt time.Time `json:"expiresAt"`
	Login     string    `json:"login,omitempty"`
}

// Enabled reports whether a client is configured.
func (o *OAuth) Enabled() bool { return o != nil && o.ClientID != "" && o.ClientSecret != "" }

func (o *OAuth) file() string { return filepath.Join(o.StateDir, "oauth.json") }

func (o *OAuth) load() *oauthToken {
	if o.tok != nil || o.StateDir == "" {
		return o.tok
	}
	b, err := os.ReadFile(o.file())
	if err != nil {
		return nil
	}
	var t oauthToken
	if json.Unmarshal(b, &t) == nil && t.Access != "" {
		o.tok = &t
	}
	return o.tok
}

func (o *OAuth) save(t *oauthToken) error {
	o.tok = t
	if o.StateDir == "" {
		return nil
	}
	b, _ := json.Marshal(t)
	tmp := o.file() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, o.file())
}

// Connected reports whether a sign-in is stored, and as whom.
func (o *OAuth) Connected() (bool, string) {
	if !o.Enabled() {
		return false, ""
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	t := o.load()
	if t == nil {
		return false, ""
	}
	return true, t.Login
}

// AuthURL is where the browser goes to sign in.
func (o *OAuth) AuthURL(redirectURI, state string) string {
	q := url.Values{"client_id": {o.ClientID}, "redirect_uri": {redirectURI}, "response_type": {"code"}, "state": {state}}
	if o.Scopes != "" {
		q.Set("scope", o.Scopes)
	}
	return o.AuthorizeURL + "?" + q.Encode()
}

// Token returns a valid access token, refreshing it when it is about to expire.
func (o *OAuth) Token(ctx context.Context) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	t := o.load()
	if t == nil {
		return "", fmt.Errorf("no %s sign-in is stored. Fix: open Settings → GitLab, Gitea & git and press \"Sign in with %s\" on this instance, or set an access token in its config", o.Name, o.Name)
	}
	if t.ExpiresAt.IsZero() || time.Now().Add(o.Margin).Before(t.ExpiresAt) || t.Refresh == "" {
		return t.Access, nil
	}
	nt, err := o.grant(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {t.Refresh}})
	if err != nil {
		return "", fmt.Errorf("renewing the %s sign-in failed: %w. Fix: sign in with %s again (Settings → GitLab, Gitea & git)", o.Name, err, o.Name)
	}
	nt.Login = t.Login
	if err := o.save(nt); err != nil {
		return "", fmt.Errorf("store the renewed %s token in %s: %w. The disk may be full or read-only", o.Name, o.StateDir, err)
	}
	return nt.Access, nil
}

// Exchange trades an authorization code for tokens and stores them.
func (o *OAuth) Exchange(ctx context.Context, code, redirectURI, login string) error {
	t, err := o.grant(ctx, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirectURI}})
	if err != nil {
		return err
	}
	t.Login = login
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.save(t)
}

// SetLogin records who signed in (after Exchange, once the user is known).
func (o *OAuth) SetLogin(login string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if t := o.load(); t != nil {
		t.Login = login
		_ = o.save(t)
	}
}

// Forget drops the stored sign-in.
func (o *OAuth) Forget() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.tok = nil
	if o.StateDir == "" {
		return nil
	}
	if err := os.Remove(o.file()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (o *OAuth) grant(ctx context.Context, form url.Values) (*oauthToken, error) {
	form.Set("client_id", o.ClientID)
	form.Set("client_secret", o.ClientSecret)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	res, err := o.HC.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach %s (%v). Check this machine's internet access and the instance's URL", o.TokenURL, err)
	}
	defer func() { _ = res.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var out struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		Error        string `json:"error"`
		Description  string `json:"error_description"`
	}
	_ = json.Unmarshal(body, &out)
	if res.StatusCode/100 != 2 || out.AccessToken == "" {
		why := out.Description
		if why == "" {
			why = out.Error
		}
		if why == "" {
			why = strings.TrimSpace(string(body))
		}
		return nil, fmt.Errorf("%s refused the sign-in (%d: %s). Why: the application id or secret is wrong, the redirect URI registered on %s differs from Kild's, or the code expired. Fix: compare them in the application's settings and sign in again",
			o.Name, res.StatusCode, Truncate(why, 300), o.Name)
	}
	t := &oauthToken{Access: out.AccessToken, Refresh: out.RefreshToken}
	if out.ExpiresIn > 0 {
		t.ExpiresAt = time.Now().Add(time.Duration(out.ExpiresIn) * time.Second)
	}
	return t, nil
}

// MountOAuth serves the component routes the core's sign-in flow calls
// (core/api/ops_sources_forge.go): GET /oauth/status, POST /oauth/url,
// POST /oauth/exchange and POST /oauth/forget. whoami names the account a
// fresh token belongs to.
func MountOAuth(mux *http.ServeMux, get func() *OAuth, whoami func(ctx context.Context) (string, error)) {
	reply := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	fail := func(w http.ResponseWriter, status int, err error) {
		reply(w, status, map[string]string{"error": err.Error()})
	}
	mux.HandleFunc("GET /oauth/status", func(w http.ResponseWriter, r *http.Request) {
		o := get()
		ok, login := o.Connected()
		reply(w, 200, map[string]any{"enabled": o.Enabled(), "connected": ok, "login": login})
	})
	mux.HandleFunc("POST /oauth/url", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ RedirectURI, State string }
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
			fail(w, 400, err)
			return
		}
		o := get()
		if !o.Enabled() {
			fail(w, 412, fmt.Errorf("this %s instance has no OAuth application. Fix: create one on %s (redirect URI %s), then paste its id and secret into the instance's OAuth fields", o.Name, o.Name, in.RedirectURI))
			return
		}
		reply(w, 200, map[string]string{"url": o.AuthURL(in.RedirectURI, in.State)})
	})
	mux.HandleFunc("POST /oauth/exchange", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Code, RedirectURI string }
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
			fail(w, 400, err)
			return
		}
		o := get()
		if err := o.Exchange(r.Context(), in.Code, in.RedirectURI, ""); err != nil {
			fail(w, 502, err)
			return
		}
		login, err := whoami(r.Context())
		if err == nil {
			o.SetLogin(login)
		}
		reply(w, 200, map[string]string{"login": login})
	})
	mux.HandleFunc("POST /oauth/forget", func(w http.ResponseWriter, r *http.Request) {
		if err := get().Forget(); err != nil {
			fail(w, 500, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
