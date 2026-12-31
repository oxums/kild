package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/coding"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/functions"
)

// repoGate enforces sources.github.share wherever a service's repository is
// set or changed (staging a create or a source edit, apply, put-document, IaC
// apply): a repository a connected source reaches is refused unless
// teams.MayUseSource allows it. Public repositories no source reaches still
// deploy by anonymous clone, as the Sources screen says. Default mode
// (members) returns at once, without a query.
func (s *Server) repoGate(ctx context.Context, p *auth.Principal, projectID string, repos []string) error {
	if len(repos) == 0 {
		return nil
	}
	if open, err := s.sharedWithAll(ctx, projectID); open || err != nil {
		return err
	}
	for _, snap := range s.sourceSnapshots(ctx) {
		list, _ := s.sourceRepos(ctx, s.src, p.User.ID, snap, false) // one that can't be read: builds can't use it either, so only anonymous (public) clones work
		for _, repo := range repos {
			host := coding.RepoHost(repo)
			if !slices.ContainsFunc(list, func(r SourceRepo) bool {
				return build.SameRepo(repo, r.FullName) && (host == "" || r.WebURL == "" || host == coding.RepoHost(r.WebURL))
			}) {
				continue
			}
			err := s.mayUseGitHub(ctx, p, snap.ID, projectID)
			if pe, ok := err.(interface {
				Problem() (int, string, string, string)
			}); ok {
				_, code, title, detail := pe.Problem()
				return problem(http.StatusForbidden, code, title, fmt.Sprintf("%s is reached through the source %s. %s", repo, snap.Name, detail))
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// newRepos lists the repositories of after's services that before does not
// have for the same resource: the ones being set or changed.
func newRepos(before, after *domain.Document) []string {
	var out []string
	for id, r := range after.Resources {
		repo := resourceRepo(r)
		if repo == "" {
			continue
		}
		if before != nil {
			if old := before.Resources[id]; old != nil && build.SameRepo(resourceRepo(old), repo) {
				continue
			}
		}
		out = append(out, repo)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func resourceRepo(r *domain.Resource) string {
	if r == nil || len(r.Spec) == 0 {
		return ""
	}
	var sp struct {
		Source struct {
			Repo string `json:"repo"`
		} `json:"source"`
	}
	_ = json.Unmarshal(r.Spec, &sp)
	if sp.Source.Repo == "" && r.Kind == domain.KindFunction {
		return functions.SourceRepo(functions.Of(r)) // a git or build function's repository (D121)
	}
	return sp.Source.Repo
}

// stagedRepos is the repository a stage request sets: a create's source or an update's new source.
func stagedRepos(in *changeIn) []string {
	switch {
	case in.Body.Op == "create" && in.Body.Input != nil && in.Body.Input.Source != nil && in.Body.Input.Source.Repo != "":
		return []string{in.Body.Input.Source.Repo}
	case in.Body.Op == "update" && in.Body.Patch != nil && in.Body.Patch.Source != nil && in.Body.Patch.Source.Repo != "":
		return []string{in.Body.Patch.Source.Repo}
	}
	return nil
}

// applyRepoGate checks the repositories the caller's draft would set (read before apply's tx, so a GitHub call never holds the write lock).
func (s *Server) applyRepoGate(ctx context.Context, p *auth.Principal, e *domain.Environment) error {
	if open, err := s.sharedWithAll(ctx, e.ProjectID); open || err != nil {
		return err
	}
	cs, err := myDraft(ctx, s.st, p, e.ID)
	if err != nil || cs == nil {
		return err
	}
	doc, _, err := s.st.DraftDocument(ctx, cs.ID)
	if err != nil {
		return err
	}
	head, err := s.st.GetRevision(ctx, e.ID, 0)
	if err != nil {
		return err
	}
	return s.repoGate(ctx, p, e.ProjectID, newRepos(head.Document, doc))
}

// sharedWithAll: sources.github.share is members (the default) for the project's workspace, or no sources exist.
func (s *Server) sharedWithAll(ctx context.Context, projectID string) (bool, error) {
	if s.src == nil {
		return true, nil
	}
	proj, err := s.st.GetProject(ctx, projectID)
	if err != nil {
		return false, err
	}
	chain := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: proj.WorkspaceID}}
	mode, _ := s.cfg.Resolve("sources.github.share", chain).Value.(string)
	return mode == "" || mode == shareMembers, nil
}
