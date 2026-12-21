package api

// Personal git credentials for dev boxes (core/coding, D306): your own token
// per git host, so git in your dev boxes can push (the project's source only
// gives them a read-only credential). Tokens are sealed at rest and never
// returned; the list shows host, username, a hint, when set, last used and
// last refused. Signed-in sessions and personal access tokens only: a
// project or deploy token acts for a project, not a person. Live:
// devbox.git_credential.updated on user.<id> (no token).

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/coding"
	"github.com/lu2000luk/kild/core/domain"
)

// gitCredCaller is the person a git credential route acts for.
func gitCredCaller(ctx context.Context, write bool) (*auth.Principal, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, err
	}
	if t := p.Token; t != nil && t.Type != domain.TokenPersonal {
		return nil, problem(http.StatusForbidden, "personal_only", "Git credentials are personal",
			"A "+string(t.Type)+" token acts for a project, not a person, so it cannot read or change anyone's git credentials. Use a personal access token (kild login, or Settings → Tokens).")
	}
	if write && !authz.CanApply(p) {
		return nil, problem(http.StatusForbidden, "forbidden", "This token cannot change things",
			"Its scopes allow reading only. Use a personal access token with the edit scope, or none.")
	}
	return p, nil
}

// auditGitCred records who set or removed a credential for which host (never the token).
func (s *Server) auditGitCred(ctx context.Context, action, host string) {
	e := audit.Entry{Action: action, TargetKind: "git_credential", TargetID: host, TargetName: host}
	if err := audit.RecordWith(context.WithoutCancel(ctx), s.cfg, s.st, e); err != nil {
		s.log.Warn("audit", "action", action, "err", err)
	}
}

func (s *Server) registerDevboxGitCredentials() {
	d := s.devboxes()
	tags := []string{"Dev boxes"}
	type gitCredList struct {
		Body struct {
			Items []*coding.GitCredential `json:"items" nullable:"false" doc:"By host."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-git-credentials", Method: http.MethodGet, Path: "/v1/me/git-credentials", Tags: tags,
		Summary: "Your git credentials", Description: "Your own credentials per git host, which git in your dev boxes uses to push. Tokens are never returned: `hint` shows their ends."},
		func(ctx context.Context, _ *empty) (*gitCredList, error) {
			p, err := gitCredCaller(ctx, false)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &gitCredList{}
			if out.Body.Items, err = d.GitCredentials(ctx, p.User.ID); err != nil {
				return nil, s.fail(err)
			}
			return out, nil
		})

	type gitCredSetIn struct{ Body coding.GitCredentialSet }
	huma.Register(s.api, huma.Operation{OperationID: "set-git-credential", Method: http.MethodPost, Path: "/v1/me/git-credentials", Tags: tags,
		Summary: "Add or replace a git credential",
		Description: "Stores your token for a git host, encrypted; one per host, so adding one for a host you have replaces it. Git in your dev boxes gets it for that host " +
			"(within devbox.git.personal_scope) instead of the source's read-only credential, so pushes work. At most devbox.git.max_credentials hosts."},
		func(ctx context.Context, in *gitCredSetIn) (*struct{ Body *coding.GitCredential }, error) {
			p, err := gitCredCaller(ctx, true)
			if err != nil {
				return nil, s.fail(err)
			}
			c, err := d.SetGitCredential(ctx, p.User.ID, in.Body)
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditGitCred(ctx, "devbox.git_credential.set", c.Host)
			return &struct{ Body *coding.GitCredential }{c}, nil
		})

	type gitCredHostIn struct {
		Host string `path:"host" doc:"The host as listed, like github.com or git.example.com:8443."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-git-credential", Method: http.MethodDelete, Path: "/v1/me/git-credentials/{host}", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Remove a git credential", Description: "Forgets your token for the host: pushes from your dev boxes to it fail until you add one again (revoke the token on the host too if it leaked)."},
		func(ctx context.Context, in *gitCredHostIn) (*struct{}, error) {
			p, err := gitCredCaller(ctx, true)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := d.DeleteGitCredential(ctx, p.User.ID, in.Host); err != nil {
				return nil, s.fail(err)
			}
			s.auditGitCred(ctx, "devbox.git_credential.delete", in.Host)
			return nil, nil
		})
}
