package teams

import (
	"context"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// setGitHubShare is registered here only; core/api's sources read it by key.
var setGitHubShare = config.NewEnum("sources.github.share", "members", []string{"members", "admins", "grants"},
	config.Desc("Who may use the connected repositories",
		"members: anyone who may edit a project can list and connect the repositories of GitHub, GitLab, Gitea and git sources. admins: only instance and workspace admins. grants: the source instance's access list (Settings → Components → the instance → Access) decides; an empty list allows everyone."),
	config.In(config.ScopeInstance, config.ScopeWorkspace))

// MayUseSource decides whether p may use a repository of a source
// instance in a project (the repository pickers and coding tasks call it). The decision
// follows sources.github.share for the project's workspace.
func (s *Service) MayUseSource(ctx context.Context, p *auth.Principal, instanceID string, project *domain.Project) error {
	if err := s.authz.Check(ctx, p, authz.Edit, authz.ProjectResource(project)); err != nil {
		return err
	}
	chain := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: project.WorkspaceID}}
	deny := func(detail string) error {
		return problem(403, "source_not_shared", "Repositories not shared with you", detail)
	}
	switch setGitHubShare.Get(s.cfg, chain) {
	case "admins":
		ok, err := s.authz.Can(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindWorkspace, ID: project.WorkspaceID, WorkspaceID: project.WorkspaceID})
		if err != nil || ok {
			return err
		}
		return deny("Only admins may connect repositories here (sources.github.share is admins). Ask a workspace admin to connect it for you.")
	case "grants":
		grants, err := s.st.ListComponentGrants(ctx, instanceID)
		if err != nil {
			return err
		}
		if Allowed(grants, project.WorkspaceID, project.ID, p.User.ID) || p.IsAdmin() {
			return nil
		}
		return deny("This source is shared only with some workspaces, projects or people (sources.github.share is grants). Ask an admin to add this project in Settings → Components → the source → Access.")
	}
	return nil
}

// MayUseComponent reports whether a project may use a component instance
// under its grants (one query); for pickers that want to grey out instances.
func MayUseComponent(ctx context.Context, ops store.Ops, instanceID string, project *domain.Project, userID string) (bool, error) {
	grants, err := ops.ListComponentGrants(ctx, instanceID)
	if err != nil {
		return false, err
	}
	return Allowed(grants, project.WorkspaceID, project.ID, userID), nil
}
