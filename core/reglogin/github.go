package reglogin

// "Connect GitHub": a login for ghcr.io without a token to copy, through the
// device flow of an OAuth app (RFC 8628,
// https://docs.github.com/en/apps/oauth-apps/building-oauth-apps/authorizing-oauth-apps#device-flow).
// It needs the app's client id and no secret. The access token ends after 8
// hours and comes with a refresh token that works once, unless the app has
// "Expire user access tokens" off; both are stored before they are used, and
// one renewal runs at a time, or the account would be signed out.
//
// GitHub's documentation promises its registry only for classic tokens
// (https://docs.github.com/en/packages/working-with-a-github-packages-registry/working-with-the-container-registry),
// so the registry itself is asked before anything is called connected.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/registry"
)

const githubGroup = group

var (
	SetGitHubClient = config.NewString("registry.github.client_id", "Ov23li3T3A3jsh7FV9dx", config.GroupOf(githubGroup),
		config.Desc("GitHub sign-in app for the registry", "The client ID of the OAuth app that Connect GitHub uses in Settings, Registries. The default is Kild's own; it is public and no secret. "+
			"For your own app, register one on GitHub with Enable Device Flow on. Empty: no Connect GitHub button, only tokens."))
	SetGitHubURL = config.NewString("registry.github.url", "https://github.com", config.GroupOf(githubGroup), config.IsAdvanced(),
		config.Desc("GitHub address", "Where Connect GitHub signs in."))
	SetGitHubAPI = config.NewString("registry.github.api_url", "https://api.github.com", config.GroupOf(githubGroup), config.IsAdvanced(),
		config.Desc("GitHub API address", "Where Kild asks whose a GitHub token is and what it may do."))
	SetGitHubApp = config.NewBool("registry.github.use_app", true, config.GroupOf(githubGroup),
		config.Desc("Try Kild's GitHub App for images on ghcr.io", "For an image on ghcr.io without a login, Kild tries its GitHub App first when the project may use it. GitHub's registry does not take that yet; then Kild goes on without it."))
	SetGitHubAppRetry = config.NewDuration("registry.github.app_retry_after", 24*time.Hour, config.GroupOf(githubGroup), config.UnitOf("ms"), config.Range(60_000, 90*24*3_600_000), config.IsAdvanced(),
		config.Desc("Try the GitHub App again after", "How long Kild remembers that GitHub's registry refused its App for an image before it tries again."))
)

const githubRegistry = "ghcr.io"

func githubHost(host string) bool { return host == githubRegistry }

// tokenWay is the way that always works.
func tokenWay() string {
	return "Use a classic token with read:packages instead: " + presetOf(githubRegistry).TokenURL
}

// Flow is one sign-in with GitHub.
type Flow struct {
	ID              string    `json:"id"`
	State           string    `json:"state" enum:"waiting,connected,failed"`
	UserCode        string    `json:"userCode" doc:"What to type on GitHub's page."`
	VerificationURL string    `json:"verificationUrl"`
	ExpiresAt       time.Time `json:"expiresAt"`
	IntervalMs      int64     `json:"intervalMs" doc:"Ask for this flow no more often than that; GitHub may make it longer."`
	Code            string    `json:"code,omitempty" enum:"access_denied,expired_token,device_flow_disabled,registry_refused,unreachable,login_exists,quota,not_found,failed" doc:"Why it failed."`
	Message         string    `json:"message,omitempty" doc:"What to do now."`
	Login           *Login    `json:"login,omitempty" doc:"The connected account."`
}

type flow struct {
	mu sync.Mutex
	Flow
	user   string // who started it: nobody else sees it
	at     Place
	id     string // the connected account it is for; "": a new one
	path   string
	image  string
	client string
	device string // GitHub's code for this sign-in; a secret
	next   time.Time
	got    *secret // signed in, but the registry could not be asked yet
}

type flows struct {
	mu sync.Mutex
	m  map[string]*flow
}

// silence is a renewal that got no answer: pulls do not wait for the next one at once.
type silence struct {
	since time.Time
	err   error
}

type githubToken struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Error        string `json:"error"`
	Interval     int64  `json:"interval"`

	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
}

func (t *githubToken) secret(client string, now time.Time) secret {
	s := secret{Token: t.AccessToken, Refresh: t.RefreshToken, ClientID: client}
	if t.ExpiresIn > 0 {
		s.Until = now.Add(time.Duration(t.ExpiresIn) * time.Second).UTC()
	}
	return s
}

// githubPost sends a form to GitHub's sign-in. GitHub answers 200 with an error inside.
func (s *Service) githubPost(ctx context.Context, path string, form url.Values) (*githubToken, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(SetGitHubURL.Get(s.Config, config.Instance), "/")+path, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "kild")
	res, err := s.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, err
	}
	defer func() { _ = res.Body.Close() }() // read below
	var t githubToken
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&t); err != nil || res.StatusCode >= 500 {
		return nil, fmt.Errorf("GitHub answered HTTP %d without a result", res.StatusCode)
	}
	if t.Error == "" && res.StatusCode != http.StatusOK {
		t.Error = fmt.Sprintf("HTTP %d", res.StatusCode)
	}
	return &t, nil
}

func githubSilent(err error) *Problem {
	return problem(503, "unreachable", "GitHub does not answer", "Kild could not reach github.com ("+err.Error()+"). Check this server's internet connection, then try again.")
}

// Connect is what a sign-in with GitHub is for.
type Connect struct {
	Place
	ID    string // a connected account to sign in again; its place counts then
	Path  string // only for images under it
	Image string // an image it is for, "" for none
}

// connectInto is the login a sign-in takes the place of, "" for none. Another
// connected account for the same images is replaced; one with a token is
// somebody's choice and stays.
func connectInto(recs []record, l Login, id string) (string, error) {
	for _, r := range recs {
		if r.ID != id && r.Scope == l.Scope && r.ScopeID == l.ScopeID && r.Host == l.Host && r.Path == l.Path {
			if id == "" && r.Kind == KindGitHub {
				return r.ID, nil
			}
			return "", exists(r, l)
		}
	}
	return id, nil
}

// ConnectGitHub starts a sign-in.
func (s *Service) ConnectGitHub(ctx context.Context, user string, in Connect) (*Flow, error) {
	client := strings.TrimSpace(SetGitHubClient.Get(s.Config, config.Instance))
	if client == "" {
		return nil, problem(409, "github_connect_off", "Connect GitHub is not set up", "The setting registry.github.client_id is empty. "+tokenWay())
	}
	if in.ID != "" {
		r, err := s.get(ctx, s.Store, in.ID)
		if err != nil {
			return nil, err
		}
		if r.Kind != KindGitHub {
			return nil, exists(*r, r.Login)
		}
		in.Place, in.Path = Place{r.Scope, r.ScopeID}, or(in.Path, r.Path)
	}
	path, err := Path(githubRegistry, in.Path)
	if err != nil {
		return nil, err
	}
	recs, err := s.records(ctx, s.Store)
	if err != nil {
		return nil, err
	}
	if _, err := connectInto(recs, Login{Scope: in.Scope, ScopeID: in.Place.ID, Host: githubRegistry, Path: path}, in.ID); err != nil {
		return nil, err
	}
	ctx, cancel := s.timeout(ctx)
	defer cancel()
	t, err := s.githubPost(ctx, "/login/device/code", url.Values{"client_id": {client}, "scope": {"read:packages"}})
	if err != nil {
		return nil, githubSilent(err)
	}
	if t.Error != "" || t.DeviceCode == "" {
		return nil, s.flowProblem(t.Error)
	}
	now := s.Now().UTC()
	f := &flow{user: user, at: in.Place, id: in.ID, path: path, image: in.Image, client: client, device: t.DeviceCode, Flow: Flow{ID: domain.NewID("ghc"), State: "waiting", UserCode: t.UserCode,
		VerificationURL: t.VerificationURI, ExpiresAt: now.Add(time.Duration(max(t.ExpiresIn, 60)) * time.Second), IntervalMs: max(t.Interval, 5) * 1000}}
	if u, err := url.Parse(f.VerificationURL); err != nil || u.Scheme != "https" && u.Scheme != "http" {
		f.VerificationURL = "https://github.com/login/device"
	}
	f.next = now.Add(time.Duration(f.IntervalMs) * time.Millisecond)
	s.flows.mu.Lock()
	defer s.flows.mu.Unlock()
	if s.flows.m == nil {
		s.flows.m = map[string]*flow{}
	}
	for id, old := range s.flows.m {
		if now.After(old.ExpiresAt.Add(time.Minute)) {
			delete(s.flows.m, id)
		}
	}
	s.flows.m[f.ID] = f
	out := f.Flow
	return &out, nil
}

func (s *Service) flowProblem(code string) *Problem {
	switch code {
	case "device_flow_disabled":
		return problem(409, code, "Connect GitHub is turned off for this app", "The OAuth app in registry.github.client_id has the device flow off. Its owner turns it on in the app's settings on GitHub: Enable Device Flow. "+tokenWay())
	case "access_denied":
		return problem(409, code, "GitHub was told no", "Somebody pressed Cancel on GitHub's page. Start again to connect. "+tokenWay())
	case "expired_token", "token_expired":
		return problem(409, "expired_token", "The code ran out", "GitHub's code was not used in time. Start again to get a new one.")
	case "incorrect_client_credentials", "HTTP 404", "Not Found":
		return problem(409, "failed", "GitHub does not know this app", "The setting registry.github.client_id names no OAuth app. Set it back to its default, or to the client ID on your app's page on GitHub. "+tokenWay())
	}
	return problem(409, "failed", "GitHub did not start the sign-in", "It answered: "+or(code, "nothing Kild understands")+". Try again. "+tokenWay())
}

// GitHubFlow is how a sign-in is doing. It asks GitHub itself, when that is
// due: a browser that goes away leaves nothing running here. fresh: this very
// question ended it.
func (s *Service) GitHubFlow(ctx context.Context, user, id string) (out *Flow, fresh bool, err error) {
	s.flows.mu.Lock()
	f := s.flows.m[id]
	s.flows.mu.Unlock()
	if f == nil || f.user != user {
		return nil, false, problem(404, "not_found", "This sign-in is over", "Kild has restarted since, or the code ran out. Start again.")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if now := s.Now(); f.State == "waiting" && !now.Before(f.next) {
		s.advance(ctx, f, now)
		fresh = f.State != "waiting"
	}
	c := f.Flow
	return &c, fresh, nil
}

func (f *flow) fail(p *Problem) {
	f.State, f.Code, f.Message, f.device, f.got = "failed", p.Code, p.Title+". "+p.Detail, "", nil
}

func (s *Service) advance(ctx context.Context, f *flow, now time.Time) {
	// Not cut short when the page is closed: GitHub hands a token out once.
	ctx, cancel := s.timeout(context.WithoutCancel(ctx))
	defer cancel()
	f.next = now.Add(time.Duration(f.IntervalMs) * time.Millisecond)
	if f.got == nil {
		if now.After(f.ExpiresAt) {
			f.fail(s.flowProblem("expired_token"))
			return
		}
		t, err := s.githubPost(ctx, "/login/oauth/access_token", url.Values{"client_id": {f.client}, "device_code": {f.device}, "grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}})
		switch {
		case err != nil: // the next question may get through
			s.Log.Info("github sign-in", "err", err)
			return
		case t.Error == "authorization_pending":
			return
		case t.Error == "slow_down":
			f.IntervalMs = max(t.Interval*1000, f.IntervalMs+5000)
			f.next = now.Add(time.Duration(f.IntervalMs) * time.Millisecond)
			return
		case t.Error != "" || t.AccessToken == "":
			f.fail(s.flowProblem(t.Error))
			return
		}
		sec := t.secret(f.client, now)
		f.got = &sec
	}
	name, _, status, err := s.githubUser(ctx, f.got.Token)
	if err != nil || status != http.StatusOK { // also its own request limit: the next question may get through
		if now.After(f.ExpiresAt) {
			f.fail(githubSilent(errors.New("its API did not answer after the sign-in")))
		}
		return
	}
	l := Login{Scope: f.at.Scope, ScopeID: f.at.ID, Host: githubRegistry, Path: f.path, Username: name, Kind: KindGitHub, Hint: hint(f.got.Token)}
	res := s.try(ctx, l, *f.got, f.image)
	if (res.Code == CodeUnreachable || res.Code == CodeLimited) && now.Before(f.ExpiresAt) {
		return // signed in, and the registry is asked again
	}
	if !res.OK && res.Code != CodeNotFound && res.Code != CodeNoAccess {
		f.fail(problem(409, "registry_refused", "GitHub signed you in, but its registry does not take this sign-in", res.Message+" "+tokenWay()))
		return
	}
	recs, err := s.records(ctx, s.Store)
	id := ""
	if err == nil {
		id, err = connectInto(recs, l, f.id)
	}
	if err == nil {
		f.Login, err = s.save(ctx, id, time.Time{}, l, *f.got, &res)
	}
	if err != nil {
		var p *Problem
		if !errors.As(err, &p) {
			s.Log.Error("save a connected GitHub account", "err", err)
			p = problem(500, "failed", "The account could not be saved", "Look at Kild's log, then connect again.")
		}
		f.fail(p)
		return
	}
	f.State, f.device, f.got = "connected", "", nil
	f.Message = res.Message
}

// idAt is the login that is for exactly this host and path at a place, "" for none.
func (s *Service) idAt(ctx context.Context, at Place, host, path string) (string, error) {
	recs, err := s.records(ctx, s.Store)
	for _, r := range recs {
		if r.Scope == at.Scope && r.ScopeID == at.ID && r.Host == host && r.Path == path {
			return r.ID, nil
		}
	}
	return "", err
}

func ended(r *record) *Problem {
	return problem(409, "github_ended", "The sign-in with GitHub ended", or(r.Ended, "GitHub no longer takes it")+". Connect GitHub again in Settings, Registries. "+tokenWay())
}

// github is the login of a connected account, renewed when it is about to end
// or when GitHub's registry stopped taking it before that.
func (s *Service) github(ctx context.Context, r *record, sec secret) (registry.Login, error) {
	as := func(sec secret) registry.Login { return registry.Login{Username: r.Username, Password: sec.Token} }
	if r.ID == "" { // just signed in, not saved yet
		return as(sec), nil
	}
	if r.Ended != "" {
		return registry.Login{}, ended(r)
	}
	ctx, cancel := s.timeout(ctx)
	defer cancel()
	sec, err := s.renew(ctx, r, sec, false)
	if err != nil {
		return registry.Login{}, err
	}
	s.mu.Lock()
	until := s.proven[r.ID]
	s.mu.Unlock()
	if s.Now().Before(until) {
		return as(sec), nil
	}
	trust := SetRecheck.Get(s.Config, config.Instance)
	err = s.Registry.TryLogin(ctx, r.Host, "", as(sec))
	switch {
	case errors.Is(err, registry.ErrWrongLogin):
		if sec, err = s.renew(ctx, r, sec, true); err != nil {
			return registry.Login{}, err
		}
	case err != nil && !errors.Is(err, registry.ErrNoLoginAsked):
		trust = SetRetry.Get(s.Config, config.Instance) // nobody knows: it is used as it is
	}
	s.mu.Lock()
	s.proven[r.ID] = s.Now().Add(trust)
	s.mu.Unlock()
	return as(sec), nil
}

// renew trades a refresh token for a new pair when the access token ends soon,
// or now. Everybody who waits for the same account gets the one new pair.
func (s *Service) renew(ctx context.Context, r *record, sec secret, now bool) (secret, error) {
	soon := !sec.Until.IsZero() && s.Now().Add(SetRenewBefore.Get(s.Config, config.Instance)).After(sec.Until)
	if !now && !soon {
		return sec, nil
	}
	s.mu.Lock()
	quiet := s.silent[r.ID]
	s.mu.Unlock()
	if quiet.err != nil && s.Now().Sub(quiet.since) < SetRetry.Get(s.Config, config.Instance) {
		if !now && s.Now().Before(sec.Until) {
			return sec, nil
		}
		return sec, quiet.err
	}
	ch := s.one.DoChan(r.ID, func() (any, error) {
		// It goes on when the pull that asked is cancelled: half a renewal loses the account.
		ctx, cancel := s.timeout(context.WithoutCancel(ctx))
		defer cancel()
		return s.trade(ctx, r.ID, sec, now)
	})
	select {
	case <-ctx.Done():
		return sec, githubSilent(ctx.Err())
	case a := <-ch:
		out, _ := a.Val.(secret)
		return out, a.Err
	}
}

func (s *Service) trade(ctx context.Context, id string, was secret, now bool) (secret, error) {
	r, err := s.get(ctx, s.Store, id)
	if err != nil {
		return was, err
	}
	s.mu.Lock()
	sec, waiting := s.unsaved[id]
	s.mu.Unlock()
	if waiting { // got earlier, and the database did not take it
		return sec, s.keep(ctx, r, sec)
	}
	if sec, err = s.unseal(ctx, r); err != nil {
		return was, err
	}
	if sec.Token != was.Token { // renewed, or connected again, since the caller looked
		return sec, nil
	}
	if r.Ended != "" {
		return was, ended(r)
	}
	alive := !now && s.Now().Before(sec.Until)
	// Only GitHub's own word ends an account: an answer about something else, like its request limit, passes.
	notNow := func(err error) (secret, error) {
		s.mu.Lock()
		s.silent[id] = silence{s.Now(), err}
		s.mu.Unlock()
		if alive {
			return sec, nil // it still works for a while; a later pull tries again
		}
		return was, err
	}
	if sec.Refresh != "" {
		t, err := s.githubPost(ctx, "/login/oauth/access_token", url.Values{"client_id": {sec.ClientID}, "grant_type": {"refresh_token"}, "refresh_token": {sec.Refresh}})
		switch {
		case err != nil:
			return notNow(githubSilent(err))
		case t.Error == "" && t.AccessToken != "":
			next := t.secret(sec.ClientID, s.Now())
			if next.Refresh == "" { // the app's tokens stopped ending
				next.Refresh = sec.Refresh
			}
			s.mu.Lock()
			s.unsaved[id] = next
			s.mu.Unlock()
			return next, s.keep(ctx, r, next)
		case t.Error != "bad_refresh_token":
			return notNow(problem(503, "unreachable", "GitHub did not renew this sign-in", "It answered: "+or(t.Error, "nothing Kild understands")+". Kild tries again with a later pull. If it stays like this, connect GitHub again in Settings, Registries. "+tokenWay()))
		}
	} else if sec.Until.IsZero() || s.Now().Before(sec.Until) { // the registry said no to a token that should not have ended
		_, _, status, err := s.githubUser(ctx, sec.Token)
		if err != nil || status != http.StatusUnauthorized {
			return sec, nil
		}
	}
	const why = "GitHub no longer takes it: it was revoked, or the app was removed from the account"
	r.Ended = why
	if err := s.update(ctx, id, r.UpdatedAt, func(r *record) { r.Ended = why }); err != nil {
		s.Log.Warn("note that a GitHub sign-in ended", "id", id, "err", err)
	}
	return was, ended(r)
}

// keep stores a new pair before anybody uses it. The old refresh token is
// spent, so a database that is busy for a moment gets a few tries, and the pair
// stays in memory until one works.
func (s *Service) keep(ctx context.Context, r *record, sec secret) error {
	sealed, err := s.seal(ctx, r.Login, sec)
	for wait := 50 * time.Millisecond; err == nil; wait *= 2 {
		err = s.update(ctx, r.ID, r.UpdatedAt, func(r *record) { r.Secret, r.Hint, r.Ended = sealed, hint(sec.Token), "" })
		if err == nil {
			s.mu.Lock()
			delete(s.unsaved, r.ID)
			s.mu.Unlock()
			return nil
		}
		var p *Problem
		if errors.As(err, &p) || wait > time.Second {
			break // removed meanwhile, or the database is really gone
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
			err = nil
		}
	}
	return fmt.Errorf("the renewed GitHub login could not be stored: %w", err)
}
