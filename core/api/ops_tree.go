package api

import (
	"context"
	"net/http"
	"sort"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
)

// TreeResource is one resource of GET /v1/tree: what `kild list` prints.
type TreeResource struct {
	ID            string                 `json:"id"`
	EnvironmentID string                 `json:"environmentId"`
	Kind          domain.ResourceKind    `json:"kind"`
	Name          string                 `json:"name"`
	Hostname      string                 `json:"hostname" doc:"Its DNS label (<hostname>.internal)."`
	State         domain.DeploymentState `json:"state,omitempty" doc:"Its newest deployment's state, and removed when that one is stopped and only kept for its workflow runs; absent when it was never deployed."`
	Message       string                 `json:"message,omitempty" doc:"What that deployment does now. An active one whose app takes no connections says \"Starting: …\" or \"Not answering: …\"."`
	DeploymentID  string                 `json:"deploymentId,omitempty"`
}

func (s *Server) registerTree() {
	type treeIn struct {
		PageQuery
		WorkspaceID string `query:"workspaceId" doc:"Only this workspace."`
	}
	type treeOut struct {
		Body struct {
			Projects     []*domain.Project     `json:"projects"`
			Environments []*domain.Environment `json:"environments"`
			Resources    []TreeResource        `json:"resources" doc:"Every resource of the listed environments' head revisions, by environment then name."`
			Next         string                `json:"next,omitempty"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-tree", Method: http.MethodGet, Path: "/v1/tree", Tags: []string{"Projects"},
		Summary: "Projects, environments and resources with their state, in one answer",
		Description: "A page of the projects you can see (as GET /v1/projects), all their environments and every resource of each environment's head revision with its newest deployment's state. " +
			"Four queries however many projects or environments; staged (unapplied) changes are not included. `kild list` prints it as a tree."},
		func(ctx context.Context, in *treeIn) (*treeOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &treeOut{}
			out.Body.Resources = []TreeResource{}
			if out.Body.Projects, out.Body.Environments, out.Body.Next, err = s.visibleProjects(ctx, p, in.WorkspaceID, in.page()); err != nil {
				return nil, s.fail(err)
			}
			if len(out.Body.Environments) == 0 {
				return out, nil
			}
			ids := make([]string, len(out.Body.Environments))
			for i, e := range out.Body.Environments {
				ids[i] = e.ID
			}
			heads, err := s.st.HeadDocuments(ctx, ids)
			if err != nil {
				return nil, s.fail(err)
			}
			latest, err := s.st.LatestDeploymentsIn(ctx, ids)
			if err != nil {
				return nil, s.fail(err)
			}
			out.Body.Resources = treeResources(ids, heads, latest)
			return out, nil
		})
}

// treeResources flattens the head documents of envIDs, in that order, each by name.
func treeResources(envIDs []string, heads map[string]*domain.Revision, latest map[string]map[string]*domain.Deployment) []TreeResource {
	out := []TreeResource{}
	for _, envID := range envIDs {
		rev := heads[envID]
		if rev == nil || rev.Document == nil {
			continue
		}
		hosts := domain.EffectiveHostnames(rev.Document)
		start := len(out)
		for id, r := range rev.Document.Resources {
			if r == nil {
				continue
			}
			tr := TreeResource{ID: id, EnvironmentID: envID, Kind: r.Kind, Name: r.Name, Hostname: hosts[id]}
			if d := latest[envID][id]; d != nil {
				tr.State, tr.Message, tr.DeploymentID = deploy.StateOf(d), d.Message, d.ID
			}
			out = append(out, tr)
		}
		part := out[start:]
		sort.Slice(part, func(i, j int) bool { return strings.ToLower(part[i].Name) < strings.ToLower(part[j].Name) })
	}
	return out
}
