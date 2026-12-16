package api

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/config"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
)

// The node's pulled images (the kild agent's containerd store): how much disk
// they take, which ones a workload uses, and pruning the rest. Settings ›
// Build cache shows them under the pull-through cache.

var setImagesPruneAge = config.NewDuration("cache.images.prune_min_age", time.Minute,
	config.Desc("Keep fresh images", "\"Prune unused\" keeps images pulled more recently than this, so a deploy that is still pulling is not undone."),
	config.UnitOf("ms"), config.Range(1, 30*24*60*60*1000))

var setImagesTimeout = config.NewDuration("cache.images.timeout", 30*time.Second,
	config.Desc("Image store timeout", "How long listing or pruning the node's images may take before the request gives up."),
	config.UnitOf("ms"), config.Range(1000, 10*60*1000), config.IsAdvanced())

// agentImages is the agent connection's image store (*agent.Client).
type agentImages interface {
	Images(ctx context.Context) ([]*agentv1.Image, error)
	PruneImages(ctx context.Context, minAge time.Duration, dryRun bool) (*agentv1.PruneImagesResponse, error)
	RemoveImage(ctx context.Context, ref string) error
}

// NodeImage is one pulled image.
type NodeImage struct {
	Ref       string `json:"ref" doc:"Normalised reference, e.g. docker.io/library/nginx:alpine."`
	Digest    string `json:"digest"`
	SizeBytes int64  `json:"sizeBytes" doc:"Unpacked size for this node's platform."`
	CreatedAt string `json:"createdAt,omitempty" format:"date-time"`
	InUse     bool   `json:"inUse" doc:"A workload references it; pruning keeps it."`
}

// NodeImages is the node's image store.
type NodeImages struct {
	Images      []NodeImage `json:"images" doc:"Largest first."`
	TotalBytes  int64       `json:"totalBytes"`
	InUseBytes  int64       `json:"inUseBytes"`
	UnusedBytes int64       `json:"unusedBytes"`
	Unused      int         `json:"unused" doc:"Images no workload uses."`
}

func (s *Server) imageStore() (agentImages, error) {
	if s.agent == nil {
		return nil, problem(http.StatusServiceUnavailable, "no_agent", "No image store here",
			"This server runs without the kild agent (deploy.agent=off, or not Linux), so it has no pulled images to show. Run kild on Linux with the agent, or set deploy.agent=auto.")
	}
	ai, ok := s.agent.(agentImages)
	if !ok {
		return nil, problem(http.StatusServiceUnavailable, "no_agent", "Image store unavailable", "This server's agent connection can't list images. Restart kild so it reconnects: sudo systemctl restart kild.")
	}
	return ai, nil
}

// imageErr explains an agent failure.
func imageErr(err error) error {
	switch connect.CodeOf(err) {
	case connect.CodeUnavailable:
		return problem(http.StatusServiceUnavailable, "agent_unreachable", "Can't reach the image store",
			"The kild agent or its containerd did not answer ("+err.Error()+"). Check them: systemctl status kild-agent containerd.")
	case connect.CodeFailedPrecondition:
		return problem(http.StatusConflict, "image_in_use", "Image in use", "A workload still uses this image. Stop or redeploy that service first.")
	case connect.CodeNotFound:
		return problem(http.StatusNotFound, "image_not_found", "Image not found", "It was already removed; refresh the list.")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return problem(http.StatusGatewayTimeout, "timeout", "The image store took too long", "Try again, or raise cache.images.timeout.")
	}
	return err
}

func toNodeImages(list []*agentv1.Image) NodeImages {
	out := NodeImages{Images: make([]NodeImage, 0, len(list))}
	for _, im := range list {
		n := NodeImage{Ref: im.Ref, Digest: im.Digest, SizeBytes: int64(im.SizeBytes), InUse: im.InUse}
		if im.CreatedAtMs > 0 {
			n.CreatedAt = time.UnixMilli(im.CreatedAtMs).UTC().Format(time.RFC3339)
		}
		out.Images = append(out.Images, n)
		out.TotalBytes += n.SizeBytes
		if n.InUse {
			out.InUseBytes += n.SizeBytes
		} else {
			out.UnusedBytes += n.SizeBytes
			out.Unused++
		}
	}
	sort.SliceStable(out.Images, func(i, j int) bool { return out.Images[i].SizeBytes > out.Images[j].SizeBytes })
	return out
}

func (s *Server) registerImages() {
	tags := []string{"Build cache"}
	huma.Register(s.api, huma.Operation{OperationID: "list-node-images", Method: http.MethodGet, Path: "/v1/cache/images", Tags: tags,
		Summary: "The node's pulled images and their disk use", Description: "Every image in the node's image store, largest first, with whether a workload uses it, and the totals in use and unused."},
		func(ctx context.Context, _ *struct{}) (*struct{ Body NodeImages }, error) {
			if err := s.mirrorAdmin(ctx); err != nil {
				return nil, s.fail(err)
			}
			st, err := s.imageStore()
			if err != nil {
				return nil, err
			}
			ctx, cancel := context.WithTimeout(ctx, setImagesTimeout.Get(s.cfg, config.Instance))
			defer cancel()
			list, err := st.Images(ctx)
			if err != nil {
				return nil, imageErr(err)
			}
			return &struct{ Body NodeImages }{toNodeImages(list)}, nil
		})

	type pruneIn struct {
		Body struct {
			DryRun bool `json:"dryRun,omitempty" doc:"Only report what would go."`
		}
	}
	type pruneOut struct {
		Body struct {
			Removed        []string `json:"removed"`
			ReclaimedBytes int64    `json:"reclaimedBytes" doc:"Estimate: the removed images' sizes."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "prune-node-images", Method: http.MethodPost, Path: "/v1/cache/images/prune", Tags: tags,
		Summary: "Remove every image no workload uses", Description: "Keeps images a workload uses and those pulled within cache.images.prune_min_age. Rolling back to a removed image pulls it again."},
		func(ctx context.Context, in *pruneIn) (*pruneOut, error) {
			if err := s.mirrorAdmin(ctx); err != nil {
				return nil, s.fail(err)
			}
			st, err := s.imageStore()
			if err != nil {
				return nil, err
			}
			ctx, cancel := context.WithTimeout(ctx, setImagesTimeout.Get(s.cfg, config.Instance))
			defer cancel()
			res, err := st.PruneImages(ctx, setImagesPruneAge.Get(s.cfg, config.Instance), in.Body.DryRun)
			if err != nil {
				return nil, imageErr(err)
			}
			out := &pruneOut{}
			out.Body.Removed, out.Body.ReclaimedBytes = res.Removed, int64(res.ReclaimedBytes)
			if out.Body.Removed == nil {
				out.Body.Removed = []string{}
			}
			return out, nil
		})

	type removeIn struct {
		Ref string `query:"ref" required:"true" doc:"The image reference, as listed."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "remove-node-image", Method: http.MethodDelete, Path: "/v1/cache/images", Tags: tags,
		Summary: "Remove one image no workload uses", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *removeIn) (*struct{}, error) {
			if err := s.mirrorAdmin(ctx); err != nil {
				return nil, s.fail(err)
			}
			st, err := s.imageStore()
			if err != nil {
				return nil, err
			}
			if strings.TrimSpace(in.Ref) == "" {
				return nil, problem(http.StatusUnprocessableEntity, "invalid", "No image named", "Pass ?ref= with the image reference, as GET /v1/cache/images lists it.")
			}
			ctx, cancel := context.WithTimeout(ctx, setImagesTimeout.Get(s.cfg, config.Instance))
			defer cancel()
			if err := st.RemoveImage(ctx, in.Ref); err != nil {
				return nil, imageErr(err)
			}
			return nil, nil
		})
}
