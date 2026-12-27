package reglogin

// Kild's GitHub App as a login for ghcr.io. GitHub's registry does not take an
// App's token today: signing in works and the pull answers "denied", even with
// packages: read (https://github.com/orgs/community/discussions/171423,
// tested in https://github.com/jikig-ai/soleur/issues/6073). So it is tried
// once an image, before the pull and not with it, and a no is remembered: the
// day GitHub takes it, private images work without anybody doing anything.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/registry"
)

// NoApp is an App that cannot help with an owner's images although it is
// installed there, and why: it lacks the permission.
type NoApp struct{ Why string }

func (e *NoApp) Error() string { return e.Why }

type appTry struct {
	login registry.Login
	until time.Time // how long login, or the no, counts
}

type apps struct {
	mu   sync.Mutex
	m    map[string]appTry // by repository
	note string            // the last thing worth telling an admin
	one  singleflight.Group
}

// AppNote is what is known of the GitHub App's use for ghcr.io, "" for nothing.
func (s *Service) AppNote() string {
	s.apps.mu.Lock()
	defer s.apps.mu.Unlock()
	return s.apps.note
}

// appLogin is the App's login for an image, when GitHub's registry was seen to take it.
func (s *Service) appLogin(ctx context.Context, project, host, repo, tag string) registry.Login {
	if s.App == nil || project == "" || !githubHost(host) || !SetGitHubApp.Get(s.Config, config.Instance) {
		return registry.Login{}
	}
	key := project + "|" + repo // whether a project may use the App is App's to say, so its answer is that project's
	s.apps.mu.Lock()
	t, ok := s.apps.m[key]
	s.apps.mu.Unlock()
	if ok && s.Now().Before(t.until) {
		return t.login
	}
	v, _, _ := s.apps.one.Do(key, func() (any, error) {
		ctx, cancel := s.timeout(context.WithoutCancel(ctx))
		defer cancel()
		t, note := s.tryApp(ctx, project, host, repo, tag)
		s.apps.mu.Lock()
		defer s.apps.mu.Unlock()
		if s.apps.m == nil || len(s.apps.m) > 5000 {
			s.apps.m = map[string]appTry{}
		}
		s.apps.m[key] = t
		if note != "" {
			s.apps.note = note
		}
		return t.login, nil
	})
	l, _ := v.(registry.Login)
	return l
}

func (s *Service) tryApp(ctx context.Context, project, host, repo, tag string) (appTry, string) {
	now := s.Now()
	no := appTry{until: now.Add(SetGitHubAppRetry.Get(s.Config, config.Instance))}
	unknown := appTry{until: now.Add(SetRecheck.Get(s.Config, config.Instance))}
	owner, _, _ := strings.Cut(repo, "/")
	l, until, err := s.App(ctx, project, host, owner)
	var none *NoApp
	switch {
	case errors.As(err, &none):
		return no, none.Why
	case err != nil:
		s.Log.Info("the GitHub App gave no login for the registry", "owner", owner, "err", err)
		return unknown, ""
	case l.Password == "": // this project may not use the App
		return no, ""
	}
	ref := repo + ":" + tag
	if strings.Contains(tag, ":") {
		ref = repo + "@" + tag
	}
	if s.Registry.TryLogin(ctx, host, ref, registry.Login{}) == nil { // public: it says nothing about the App
		return unknown, ""
	}
	err = s.Registry.TryLogin(ctx, host, ref, l)
	switch {
	case err == nil, errors.Is(err, registry.ErrNotFound): // it lets the App look, whatever it finds
		return appTry{login: l, until: until.Add(-SetRenewBefore.Get(s.Config, config.Instance))}, "GitHub's registry takes Kild's GitHub App: images it may read need no login."
	case errors.Is(err, registry.ErrWrongLogin), errors.Is(err, registry.ErrLoginScope), errors.Is(err, registry.ErrNoAccess):
		return no, "GitHub's registry does not take the token of a GitHub App yet, so private images on ghcr.io need a login of their own. Kild tries it again by itself."
	}
	return unknown, ""
}
