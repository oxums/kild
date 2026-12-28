package sso

import (
	"context"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/domain"
)

// One "Connect GitHub": creating (or adopting) the GitHub App also creates its
// GitHub provider with sign-in off (Enabled false). Linking an account works
// with sign-in off; signing in with GitHub needs an admin to enable it
// (Team → Single sign-on). Deleting the App removes its providers.

// usable: a provider may run this flow. Linking a GitHub account needs no sign-in.
func usable(pv *domain.SSOProvider, linking bool) bool {
	return pv.Enabled || linking && pv.Kind == domain.SSOGitHub
}

// GitHubProviders lists the GitHub providers, sign-in on or off.
func (s *Service) GitHubProviders(ctx context.Context) ([]*domain.SSOProvider, error) {
	st, err := ssoStore(s.st)
	if err != nil {
		return nil, nil
	}
	list, err := st.ListSSOProviders(ctx)
	out := []*domain.SSOProvider{}
	for _, pv := range list {
		if pv.Kind == domain.SSOGitHub {
			out = append(out, pv)
		}
	}
	return out, err
}

// EnsureGitHubProvider returns the provider bound to a g/github instance,
// creating it with sign-in off when there is none (idempotent).
func (s *Service) EnsureGitHubProvider(ctx context.Context, p *auth.Principal, instanceID string) (*domain.SSOProvider, error) {
	list, err := s.GitHubProviders(ctx)
	if err != nil {
		return nil, err
	}
	for _, pv := range list {
		if pv.SourceInstanceID == instanceID {
			return pv, nil
		}
	}
	return s.CreateProvider(ctx, p, ProviderInput{Kind: domain.SSOGitHub, Name: "GitHub", SourceInstanceID: instanceID})
}

// GitHubAppRemovable refuses removing a g/github instance whose providers are
// the last enabled ones while SSO-only is on (nobody but the owner could sign in).
func (s *Service) GitHubAppRemovable(ctx context.Context, instanceID string) error {
	st, err := ssoStore(s.st)
	if err != nil {
		return nil
	}
	pol, err := st.GetSSOPolicy(ctx)
	if err != nil || !pol.SSOOnly {
		return err
	}
	list, err := st.ListSSOProviders(ctx)
	if err != nil {
		return err
	}
	bound := false
	for _, pv := range withoutMain(list) {
		if pv.Kind == domain.SSOGitHub && pv.SourceInstanceID == instanceID {
			bound = bound || pv.Enabled
		} else if pv.Enabled {
			return nil
		}
	}
	if !bound {
		return nil
	}
	return problem(409, "last_provider", "SSO-only needs this GitHub App",
		"People sign in with GitHub through this App, it is the last enabled sign-in provider, and SSO-only is on, so deleting it would lock out everyone but the owner. Turn SSO-only off first (Team → Single sign-on), or enable another provider.")
}

// RemoveGitHubProviders deletes the providers bound to a g/github instance
// (its App is gone) and, with them, their linked identities.
func (s *Service) RemoveGitHubProviders(ctx context.Context, p *auth.Principal, instanceID string) error {
	list, err := s.GitHubProviders(ctx)
	if err != nil {
		return err
	}
	for _, pv := range list {
		if pv.SourceInstanceID == instanceID {
			if err := s.DeleteProvider(ctx, p, pv.ID); err != nil {
				return err
			}
		}
	}
	return nil
}
