package api

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/plugins/source/github"
)

// The repository and branch pickers over every source (D469): GitHub's list
// comes from ops_sources.go, the others' from the source contract.

var setPickerBranches = config.NewInt("sources.picker.branches", 100, config.Range(5, 5000),
	config.Desc("Branches in the picker", "How many branches of a repository the branch picker lists at once. The others are found by typing."))

type cachedList struct {
	at    time.Time
	repos []SourceRepo
}

// SourceRepo is one repository of a connected source.
type SourceRepo struct {
	InstanceID    string    `json:"instanceId"`
	Component     string    `json:"component" doc:"g/github, g/gitlab, g/gitea, g/git…"`
	FullName      string    `json:"fullName" doc:"owner/name; GitLab: group/subgroup/name."`
	Description   string    `json:"description,omitempty"`
	Private       bool      `json:"private"`
	DefaultBranch string    `json:"defaultBranch,omitempty"`
	WebURL        string    `json:"webUrl,omitempty"`
	PushedAt      time.Time `json:"pushedAt,omitzero" doc:"The last push, where the forge says it."`
	Yours         bool      `json:"yours" doc:"Your connected GitHub account can access it (listed first)."`
	PullRequests  bool      `json:"pullRequests" doc:"Kild can open pull requests there, so coding tasks can work on it."`
}

// SourceRepos is what the picker lists.
type SourceRepos struct {
	Items    []SourceRepo `json:"items" nullable:"false" doc:"Yours first, then in the order of each forge: the latest activity first where it says it."`
	Problems []string     `json:"problems" nullable:"false" doc:"Sources that could not be read, and the fix; the rest are listed."`
	Sources  int          `json:"sources" doc:"How many connected sources you may use. 0: an admin connects one in Settings → Components."`
}

// SourceBranches are the branches of a repository.
type SourceBranches struct {
	Names         []string `json:"names" nullable:"false"`
	DefaultBranch string   `json:"defaultBranch"`
	More          bool     `json:"more" doc:"There are more than sources.picker.branches: search with q."`
}

func (s *Server) registerSourcePicker(ss *sourcesState) {
	tags := []string{"Sources"}
	type reposIn struct {
		ProjectID string `query:"projectId" required:"true" doc:"The project you want to use a repository in (you need edit rights on it)."`
		Refresh   bool   `query:"refresh" doc:"Read the forges now instead of the cache (sources.github.cache_ttl)."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-source-repositories", Method: http.MethodGet, Path: "/v1/sources/repositories", Tags: tags,
		Summary:     "Repositories of every connected source",
		Description: "The repositories of every GitHub App, GitLab, Gitea, Forgejo and git source you may use in the project (sources.github.share). Uploads are not in it."},
		func(ctx context.Context, in *reposIn) (*struct{ Body SourceRepos }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			proj, err := s.st.GetProject(ctx, in.ProjectID)
			if err != nil {
				return nil, s.fail(err)
			}
			var snaps []component.Snapshot
			var denied error
			for _, snap := range s.sourceSnapshots(ctx) {
				if err := s.Teams().MayUseSource(ctx, p, snap.ID, proj); err != nil {
					denied = err
					continue
				}
				snaps = append(snaps, snap)
			}
			if len(snaps) == 0 && denied != nil {
				return nil, s.fail(denied)
			}
			lists, problems := make([][]SourceRepo, len(snaps)), make([][]string, len(snaps))
			var wg sync.WaitGroup
			for i, snap := range snaps {
				wg.Go(func() { lists[i], problems[i] = s.sourceRepos(ctx, ss, p.User.ID, snap, in.Refresh) })
			}
			wg.Wait()
			out := SourceRepos{Items: slices.Concat(lists...), Problems: slices.Concat(problems...), Sources: len(snaps)}
			if out.Items == nil {
				out.Items = []SourceRepo{}
			}
			if out.Problems == nil {
				out.Problems = []string{}
			}
			slices.SortStableFunc(out.Items, func(a, b SourceRepo) int {
				switch {
				case a.Yours == b.Yours:
					return 0
				case a.Yours:
					return -1
				}
				return 1
			})
			return &struct{ Body SourceRepos }{out}, nil
		})

	type branchesIn struct {
		Instance   string `path:"instance" doc:"A source instance id (g/*)."`
		ProjectID  string `query:"projectId" required:"true" doc:"The project you want to use the repository in (you need edit rights on it)."`
		Repository string `query:"repository" required:"true" maxLength:"300" doc:"Its full name or URL."`
		Q          string `query:"q" maxLength:"250" doc:"Only branches whose name contains this; GitHub finds the ones that start with it."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-source-branches", Method: http.MethodGet, Path: "/v1/sources/{instance}/branches", Tags: tags,
		Summary: "Branches of a repository", Description: "At most sources.picker.branches of them. Empty for a source that has no branches."},
		func(ctx context.Context, in *branchesIn) (*struct{ Body SourceBranches }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			proj, err := s.st.GetProject(ctx, in.ProjectID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.Teams().MayUseSource(ctx, p, in.Instance, proj); err != nil {
				return nil, s.fail(err)
			}
			src, err := s.sourceClient(in.Instance)
			if err != nil {
				return nil, problem(http.StatusBadGateway, "source_failed", "The source does not run",
					fmt.Sprintf("%s: %v. Start it in Settings → Components.", in.Instance, err))
			}
			ctx, cancel := context.WithTimeout(ctx, setForgeTimeout.Get(s.cfg, config.Instance))
			defer cancel()
			res, err := src.ListBranches(ctx, connect.NewRequest(&sourcev1.ListBranchesRequest{Repository: in.Repository, Query: in.Q,
				Limit: uint32(setPickerBranches.Get(s.cfg, config.Instance))})) //nolint:gosec // in range
			if connect.CodeOf(err) == connect.CodeUnimplemented {
				return &struct{ Body SourceBranches }{SourceBranches{Names: []string{}}}, nil
			}
			if err != nil {
				return nil, problem(http.StatusBadGateway, "source_failed", "Could not read the branches", err.Error())
			}
			out := SourceBranches{Names: res.Msg.Names, DefaultBranch: res.Msg.DefaultBranch, More: res.Msg.More}
			if out.Names == nil {
				out.Names = []string{}
			}
			return &struct{ Body SourceBranches }{out}, nil
		})
}

// sourceSnapshots are the source instances that list repositories, GitHub first.
func (s *Server) sourceSnapshots(ctx context.Context) []component.Snapshot {
	out := s.githubInstances(ctx)
	if s.host == nil {
		return nil
	}
	var rest []component.Snapshot
	for _, snap := range s.host.List() {
		if strings.HasPrefix(snap.Component, "g/") && snap.Component != github.ID && snap.Component != "g/upload" {
			rest = append(rest, snap)
		}
	}
	slices.SortFunc(rest, func(a, b component.Snapshot) int { return strings.Compare(a.ID, b.ID) })
	return append(out, rest...)
}

// sourceRepos lists one source's repositories, or says why it cannot.
func (s *Server) sourceRepos(ctx context.Context, ss *sourcesState, userID string, snap component.Snapshot, refresh bool) (repos []SourceRepo, problems []string) {
	if snap.State == component.StateStopped { // by request: nothing is wrong
		return nil, nil
	}
	if snap.State != component.StateServing {
		return nil, []string{fmt.Sprintf("%s is not running. Start it, or fix its settings, in Settings → Components → %s.", snap.Name, snap.Name)}
	}
	if snap.Component == github.ID {
		list, err := s.githubRepos(ctx, ss, snap.ID, refresh)
		if err != nil {
			return nil, []string{fmt.Sprintf("%s: %v", snap.Name, err)}
		}
		views := repoViews(snap.ID, list.Repositories, s.yourRepos(ctx, ss, userID, snap.ID, refresh))
		sortRepos(views)
		for _, r := range views {
			repos = append(repos, SourceRepo{InstanceID: snap.ID, Component: snap.Component, FullName: r.FullName, Description: r.Description, Private: r.Private,
				DefaultBranch: r.DefaultBranch, WebURL: r.WebURL, PushedAt: r.PushedAt, Yours: r.Yours, PullRequests: true})
		}
		return repos, list.Problems
	}
	ss.mu.Lock()
	c, ok := ss.other[snap.ID]
	ss.mu.Unlock()
	if ok && !refresh && time.Since(c.at) < setGitHubCache.Get(s.cfg, config.Instance) {
		return c.repos, nil
	}
	limit := setForgeTimeout.Get(s.cfg, config.Instance)
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	fail := func(err error) ([]SourceRepo, []string) {
		if ctx.Err() != nil {
			err = fmt.Errorf("it did not answer within sources.forge.timeout (%s); retry, or raise it", limit)
		}
		return nil, []string{fmt.Sprintf("%s: %v", snap.Name, err)}
	}
	src, err := s.sourceClient(snap.ID)
	if err != nil {
		return fail(err)
	}
	caps, err := src.GetCapabilities(ctx, connect.NewRequest(&sourcev1.GetCapabilitiesRequest{}))
	if err != nil {
		return fail(err)
	}
	res, err := src.ListRepositories(ctx, connect.NewRequest(&sourcev1.ListRepositoriesRequest{}))
	if err != nil {
		return fail(err)
	}
	for _, r := range res.Msg.Repositories {
		repos = append(repos, SourceRepo{InstanceID: snap.ID, Component: snap.Component, FullName: r.FullName, Private: r.Private, DefaultBranch: r.DefaultBranch,
			WebURL: r.WebUrl, PullRequests: caps.Msg.GetCapabilities().GetProposeChanges()})
	}
	ss.mu.Lock()
	ss.other[snap.ID] = cachedList{at: time.Now(), repos: repos}
	ss.mu.Unlock()
	return repos, nil
}
