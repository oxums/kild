package reglogin

// Asking a registry about a login. The answer tells a wrong token from one
// that may not read packages and from an image that does not exist, because
// each is fixed somewhere else.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
)

// What a check finds.
const (
	CodeOK          = "ok"
	CodeOpen        = "no_login_needed"
	CodeWrongToken  = "wrong_token"
	CodeScope       = "missing_scope"
	CodeNotFound    = "image_not_found"
	CodeNoAccess    = "no_access"
	CodeLimited     = "rate_limited"
	CodeUnreachable = "unreachable"
	CodeEnded       = "ended"
)

// Result is what a registry said about a login.
type Result struct {
	OK      bool      `json:"ok"`
	Code    string    `json:"code" enum:"ok,no_login_needed,wrong_token,missing_scope,image_not_found,no_access,rate_limited,unreachable,ended"`
	Title   string    `json:"title"`
	Message string    `json:"message" doc:"What happened and what to do about it."`
	Image   string    `json:"image,omitempty" doc:"The image that was asked for; without one only the login was."`
	At      time.Time `json:"at"`
}

// Check asks a registry about a login that is not saved.
func (s *Service) Check(ctx context.Context, in Entry) (Result, error) {
	l, err := s.prepare(&in)
	if err != nil {
		return Result{}, err
	}
	return s.try(ctx, l, secret{Token: in.Token}, in.Image), nil
}

// CheckSaved asks about a saved login and remembers the answer.
func (s *Service) CheckSaved(ctx context.Context, id, img string) (Result, error) {
	r, err := s.get(ctx, s.Store, id)
	if err != nil {
		return Result{}, err
	}
	sec, err := s.unseal(ctx, r)
	if err != nil {
		return Result{}, err
	}
	s.mu.Lock() // a person asks how it is now, and not an hour ago
	delete(s.made, id)
	delete(s.silent, id)
	s.mu.Unlock()
	res := s.try(ctx, r.Login, sec, img)
	err = s.update(ctx, id, r.UpdatedAt, func(r *record) { k := kept(res, r.Host); r.Check = &k })
	return res, err
}

// kept is what of a check is about the login and not about one image: the list
// is shown to people who may not see every image, and an image that is missing
// is no fault of the login.
func kept(r Result, host string) Result {
	if r.Code == CodeOK || r.Code == CodeNotFound || r.Code == CodeNoAccess {
		return Result{OK: true, Code: CodeOK, Title: host + " takes this login", Message: "It works.", At: r.At}
	}
	r.Image = ""
	return r
}

// update changes what is written beside a login, unless its token was set anew
// since: at is the UpdatedAt the caller saw.
func (s *Service) update(ctx context.Context, id string, at time.Time, f func(*record)) error {
	return s.Store.Tx(ctx, func(tx store.Tx) error {
		r, err := s.get(ctx, tx, id)
		if err != nil {
			return err
		}
		if !r.UpdatedAt.Equal(at) {
			return nil
		}
		f(r)
		return s.write(ctx, tx, *r)
	})
}

func (s *Service) try(ctx context.Context, l Login, sec secret, img string) Result {
	ctx, cancel := s.timeout(ctx)
	defer cancel()
	res := s.ask(ctx, l, sec, img)
	res.At = s.Now().UTC()
	return res
}

func (s *Service) ask(ctx context.Context, l Login, sec secret, img string) Result {
	ref := "" // the image without its host, when it is one of this login's
	if img = strings.TrimSpace(img); img != "" {
		host, repo, tag := Split(img)
		if host != l.Host || !under(repo, l.Path) {
			img = ""
		} else if ref = repo + ":" + tag; strings.Contains(tag, ":") {
			ref = repo + "@" + tag
		}
	}
	login, err := s.use(ctx, &record{Login: l}, sec)
	if err != nil {
		var p *Problem
		if !errors.As(err, &p) {
			return s.unreachable(l.Host, err)
		}
		code := CodeWrongToken
		switch p.Code {
		case "unreachable":
			code = CodeUnreachable
		case "github_ended":
			code = CodeEnded
		}
		return Result{Code: code, Title: p.Title, Message: p.Detail}
	}
	return s.verdict(ctx, l, login, ref, img, s.Registry.TryLogin(ctx, l.Host, ref, login))
}

func (s *Service) unreachable(host string, err error) Result {
	why := "It did not answer in time (registry.login.check_timeout). Check that this server can reach it: curl -I https://" + host + "/v2/"
	switch {
	case registry.Refused(err):
		why = "It is at a private or reserved address, where Kild asks no registry by itself. If it is one you run, an admin allows it with this entry in the setting registry.mirror.upstreams: " + registry.AllowEntry(host)
	case !errors.Is(err, context.DeadlineExceeded):
		s.Log.Info("registry login check", "host", host, "err", err)
		why = strings.TrimSuffix(upper(err.Error()), ".") + ". Check the host's name, and that this server can reach it: curl -I https://" + host + "/v2/"
	}
	return Result{Code: CodeUnreachable, Title: host + " could not be asked", Message: why}
}

func (s *Service) verdict(ctx context.Context, l Login, login registry.Login, ref, img string, err error) Result {
	pre := presetOf(l.Host)
	need := pre.Need
	r := Result{Image: img}
	if errors.Is(err, registry.ErrWrongLogin) && githubHost(l.Host) { // it answers "denied" to a wrong token and to a right one without the scope
		err = s.githubSays(ctx, login.Password)
	}
	switch {
	case err == nil:
		r.OK, r.Code, r.Title = true, CodeOK, l.Host+" takes this login"
		r.Message = "It works."
		if ref != "" {
			r.Message = "It can read " + img + "."
		}
	case errors.Is(err, registry.ErrNoLoginAsked):
		r.OK, r.Code, r.Title, r.Message = true, CodeOpen, l.Host+" asks for no login", "Everybody may read this registry, so it cannot say whether the token is right."
	case errors.Is(err, registry.ErrWrongLogin):
		r.Code, r.Title = CodeWrongToken, l.Host+" refused this login"
		r.Message = "The user name or the token is wrong, or the token has ended or was revoked. " + need
	case errors.Is(err, registry.ErrLoginScope):
		r.Code, r.Title = CodeScope, "The token may not read packages"
		r.Message = "The token itself is right, but it lacks a permission. " + need
	case errors.Is(err, registry.ErrNotFound):
		r.Code, r.Title = CodeNotFound, "There is no image "+img
		r.Message = "The login works. Check the image's name and tag: the registry has none like that."
	case errors.Is(err, registry.ErrNoAccess):
		r.Code, r.Title = CodeNoAccess, "This login cannot read "+img
		r.Message = "The login works, but the registry does not let it read this image, or there is no image by that name: registries do not say which."
		if githubHost(l.Host) {
			r.Message += " Check the name, that the account may read the package (its page, Package settings, Manage access), and for an organization with single sign-on that the token is authorized for it (Configure SSO beside the token)."
		} else {
			r.Message += " Check the name, and give the account read access to the repository."
		}
	case errors.Is(err, registry.ErrRateLimited):
		r.Code, r.Title, r.Message = CodeLimited, l.Host+" takes no more questions for now", "Its request limit is used up. Wait a while and check again, or save the login without a check."
	default:
		return s.unreachable(l.Host, err)
	}
	return r
}

// githubSays asks the one who issued a GitHub token what its registry leaves
// unsaid. Only tokens in GitHub's own format go there. Classic tokens and
// OAuth tokens name their scopes in a header
// (https://docs.github.com/en/apps/oauth-apps/building-oauth-apps/scopes-for-oauth-apps).
func (s *Service) githubSays(ctx context.Context, token string) error {
	if !strings.HasPrefix(token, "ghp_") && !strings.HasPrefix(token, "gho_") {
		return registry.ErrWrongLogin
	}
	_, scopes, status, err := s.githubUser(ctx, token)
	switch {
	case err != nil || status != http.StatusOK:
		return registry.ErrWrongLogin
	case !slices.ContainsFunc(scopes, func(v string) bool { return strings.HasSuffix(v, ":packages") }):
		return registry.ErrLoginScope
	}
	return registry.ErrWrongLogin
}

// githubUser is whose token it is, and what it may do.
func (s *Service) githubUser(ctx context.Context, token string) (login string, scopes []string, status int, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, SetGitHubAPI.Get(s.Config, config.Instance)+"/user", nil)
	if err != nil {
		return "", nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "kild") // GitHub refuses a request without one
	res, err := s.http.Do(req)
	if err != nil {
		return "", nil, 0, err
	}
	defer func() { _ = res.Body.Close() }() // read below
	var u struct {
		Login string `json:"login"`
	}
	if res.StatusCode == http.StatusOK {
		if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&u); err != nil {
			return "", nil, res.StatusCode, err
		}
	}
	for _, v := range strings.Split(res.Header.Get("X-OAuth-Scopes"), ",") {
		scopes = append(scopes, strings.TrimSpace(v))
	}
	return u.Login, scopes, res.StatusCode, nil
}
