package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
)

// ImageNeed is a deployment that starts from an image again although nothing
// may run from it now: a sleeping or paused service has no container that
// would hold its image (D373).
type ImageNeed struct {
	Image         string // the reference it starts
	DeploymentID  string
	ResourceID    string
	EnvironmentID string
	ProjectID     string
	Name          string
	State         domain.DeploymentState
	Nodes         []string // the machines that have it; empty: not known, so any may
}

// On says whether node may have the image.
func (n ImageNeed) On(node string) bool { return len(n.Nodes) == 0 || slices.Contains(n.Nodes, node) }

// NeededImages is every deployment that is not finished, and the ones that
// crashed and were not replaced: redeploying those starts the same image.
func (e *Engine) NeededImages(ctx context.Context) ([]ImageNeed, error) {
	var out []ImageNeed
	slept := map[string]wakes{}
	for p := (store.Page{Limit: 1000}); e.fleet.On(); {
		list, err := e.st.ListRecords(ctx, store.RecordFilter{Kind: recordWakes}, p)
		if err != nil {
			return nil, err
		}
		for _, r := range list.Items {
			var w wakes
			_ = json.Unmarshal(r.Data, &w)
			slept[r.ID] = w
		}
		if list.Next == "" {
			break
		}
		p.After = list.Next
	}
	heads := map[string]*domain.Document{}
	for _, f := range []store.DeploymentFilter{{Unfinished: true}, {States: []domain.DeploymentState{domain.DeployCrashed}, Latest: true}} {
		for p := (store.Page{Limit: 1000}); ; {
			list, err := e.st.ListDeployments(ctx, f, p)
			if err != nil {
				return nil, err
			}
			for _, d := range list.Items {
				if d.State == domain.DeployCrashed { // a deleted service's stays Crashed
					doc, ok := heads[d.EnvironmentID]
					if !ok {
						rev, err := e.st.GetRevision(ctx, d.EnvironmentID, 0)
						if err != nil && !errors.Is(err, store.ErrNotFound) {
							return nil, err
						}
						if err == nil {
							doc = rev.Document
						}
						heads[d.EnvironmentID] = doc
					}
					if doc == nil || doc.Resources[d.ResourceID] == nil {
						continue
					}
				}
				snap := ReadSnapshot(d)
				image := firstOf(d.ImageDigest, snap.Image)
				if image == "" {
					continue
				}
				n := ImageNeed{Image: image, DeploymentID: d.ID, ResourceID: d.ResourceID, EnvironmentID: d.EnvironmentID, ProjectID: snap.ProjectID, Name: resName(&snap), State: d.State}
				if e.fleet.On() {
					if n.Nodes = e.nodesOf(d.ID); len(n.Nodes) == 0 {
						n.Nodes = slept[d.ResourceID].Nodes
					}
				} else {
					n.Nodes = []string{placement.Server}
				}
				out = append(out, n)
			}
			if list.Next == "" {
				break
			}
			p.After = list.Next
		}
	}
	return out, nil
}
