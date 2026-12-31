package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/agent"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/image"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/store"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
)

// The node's pulled images (the kild agent's containerd store, and the
// namespaces of its c/gvisor instances where sandboxes run): how much disk
// they take, which ones a service or sandbox uses, and pruning the rest.
// Settings › Build cache shows them under the pull-through cache.

var setImagesPruneAge = config.NewDuration("cache.images.prune_min_age", time.Minute,
	config.Desc("Keep fresh images", "\"Prune unused\" keeps images pulled more recently than this, so a deploy that is still pulling is not undone."),
	config.UnitOf("ms"), config.Range(1, 30*24*60*60*1000))

var setImagesTimeout = config.NewDuration("cache.images.timeout", 30*time.Second,
	config.Desc("Image store timeout", "How long listing the node's images, or removing one of them, may take before Kild gives up."),
	config.UnitOf("ms"), config.Range(1000, 10*60*1000), config.IsAdvanced())

var setImagesKeepEvery = config.NewDuration("cache.images.keep_every", time.Minute,
	config.Desc("Tell machines which images to keep", "How often every machine hears which images sleeping, paused and starting services need, so that no prune there removes them. Only sent when the list changed."),
	config.UnitOf("ms"), config.Range(1000, 24*60*60*1000), config.IsAdvanced())

var setImagesMax = config.NewInt("cache.images.max_bytes", 0,
	config.Desc("Pulled images on each machine", "How much the pulled images of a machine may take. Over it, the ones nothing runs go, those pulled longest ago first; what a service or sandbox runs, or starts from again, always stays. Checked after builds and every cache.prune.interval. 0: no limit."),
	config.UnitOf("bytes"), config.Range(0, 1<<50))

// agentImages is the agent connection's image store (*agent.Client).
type agentImages interface {
	Images(ctx context.Context) ([]*agentv1.Image, error)
	RemoveImage(ctx context.Context, ref, namespace string) error
	KeepImages(ctx context.Context, refs []string) error
	PruneImages(ctx context.Context, minAge time.Duration, dryRun bool) (*agentv1.PruneImagesResponse, error)
}

// NodeImage is one pulled image.
type NodeImage struct {
	Ref       string         `json:"ref" doc:"Normalised reference, e.g. docker.io/library/nginx:alpine."`
	Digest    string         `json:"digest"`
	SizeBytes int64          `json:"sizeBytes" doc:"Unpacked size for this node's platform."`
	CreatedAt string         `json:"createdAt,omitempty" format:"date-time"`
	InUse     bool           `json:"inUse" doc:"A workload references it; pruning keeps it."`
	Namespace string         `json:"namespace,omitempty" doc:"The containerd namespace it is in when not the agent's own: a c/gvisor instance's, where sandboxes run. Pass it to DELETE."`
	Sandboxes []ImageSandbox `json:"sandboxes,omitempty" doc:"The sandboxes that run from it."`
	NeededBy  []ImageNeeded  `json:"neededBy,omitempty" doc:"Services that nothing runs of now and that start from it again: sleeping, paused, starting or crashed ones. Pruning keeps it."`
}

// ImageNeeded is a service that starts from an image although nothing runs from it now.
type ImageNeeded struct {
	ResourceID    string                 `json:"resourceId"`
	Name          string                 `json:"name"`
	ProjectID     string                 `json:"projectId"`
	EnvironmentID string                 `json:"environmentId"`
	State         domain.DeploymentState `json:"state"`
}

// ImageSandbox is a sandbox that runs from an image.
type ImageSandbox struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	ProjectID     string `json:"projectId"`
	EnvironmentID string `json:"environmentId"`
}

// NodeImages is the node's image store.
type NodeImages struct {
	Images      []NodeImage `json:"images" doc:"Largest first."`
	TotalBytes  int64       `json:"totalBytes"`
	InUseBytes  int64       `json:"inUseBytes"`
	UnusedBytes int64       `json:"unusedBytes"`
	Unused      int         `json:"unused" doc:"Images no workload uses and no service needs: what pruning removes."`
	Stale       bool        `json:"stale,omitempty" doc:"The node did not answer in time, so this is its last answer."`
}

// imageStore is the image store of the server's own machine ("" or server) or of a node, and that node's id.
func (s *Server) imageStore(node string) (agentImages, string, error) {
	if node != "" && node != nodes.ServerID {
		if !s.nodes.Has(node) {
			return nil, "", problem(http.StatusNotFound, "node_not_found", "No such node", "No node has the id "+node+". List them with: kild nodes list")
		}
		return agent.Over(s.nodes.Client(node)), node, nil
	}
	st, err := s.localImages()
	return st, "", err
}

func (s *Server) localImages() (agentImages, error) {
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

// neededImages are the images on a machine ("": the server's own) that no prune takes.
func (s *Server) neededImages(ctx context.Context, node string) ([]deploy.ImageNeed, error) {
	list, err := s.deploy.NeededImages(ctx)
	return slices.DeleteFunc(list, func(n deploy.ImageNeed) bool { return !n.On(cmp.Or(node, nodes.ServerID)) }), err
}

func imageRefs(needs []deploy.ImageNeed) []string {
	out := make([]string, 0, len(needs))
	for _, n := range needs {
		out = append(out, n.Image)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// neededBy are the services among needs that start from an image.
func neededBy(needs []deploy.ImageNeed, ref, digest string) (out []ImageNeeded) {
	for _, n := range needs {
		if image.Kept([]string{n.Image})(ref, digest) && !slices.ContainsFunc(out, func(x ImageNeeded) bool { return x.ResourceID == n.ResourceID }) {
			out = append(out, ImageNeeded{ResourceID: n.ResourceID, Name: n.Name, ProjectID: n.ProjectID, EnvironmentID: n.EnvironmentID, State: n.State})
		}
	}
	return out
}

// startImageKeeper tells every machine which images it must keep, for the
// prunes that do not go through the server (kild agent images prune).
func (s *Server) startImageKeeper(ctx context.Context) {
	if s.deploy == nil || s.agent == nil && s.nodes == nil {
		return
	}
	s.wg.Go(func() {
		sent := map[string]string{}
		for {
			s.keepImages(ctx, sent)
			select {
			case <-ctx.Done():
				return
			case <-time.After(setImagesKeepEvery.Get(s.cfg, config.Instance)):
			}
		}
	})
}

func (s *Server) keepImages(ctx context.Context, sent map[string]string) {
	needs, err := s.deploy.NeededImages(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("which images services need", "err", err)
		}
		return
	}
	for node, ai := range s.imageStores(ctx) {
		refs := imageRefs(slices.DeleteFunc(slices.Clone(needs), func(n deploy.ImageNeed) bool { return !n.On(node) }))
		key := strings.Join(refs, "\n")
		if was, ok := sent[node]; ok && was == key {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, setImagesTimeout.Get(s.cfg, config.Instance))
		err := ai.KeepImages(cctx, refs)
		cancel()
		switch {
		case err == nil:
			sent[node] = key
		case connect.CodeOf(err) == connect.CodeUnimplemented: // an older agent: asked again until it is updated
		case ctx.Err() == nil:
			s.log.Debug("tell a machine which images to keep (tried again)", "node", node, "err", err)
		}
	}
}

// imageStores are the image stores that answer, by machine.
func (s *Server) imageStores(ctx context.Context) map[string]agentImages {
	to := map[string]agentImages{}
	if ai, ok := s.agent.(agentImages); ok {
		to[nodes.ServerID] = ai
	}
	if s.nodes != nil {
		list, err := s.nodes.List(ctx)
		if err != nil && ctx.Err() == nil {
			s.log.Warn("machines with images: listing the nodes", "err", err)
		}
		for _, n := range list {
			if n.Server || n.State == "joining" || n.State == "unreachable" {
				continue
			}
			to[n.ID] = agent.Over(s.nodes.Client(n.ID))
		}
	}
	return to
}

// sweepImages holds every machine's pulled images to cache.images.max_bytes.
// With dry it removes nothing and adds up what would go.
func (s *Server) sweepImages(ctx context.Context, limit int64, dry bool) (n int, freed int64) {
	if limit <= 0 || s.deploy == nil {
		return 0, 0
	}
	if dry { // a page waits for it
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, link.SetCallTimeout.Get(s.cfg, config.Instance))
		defer cancel()
	}
	needs, err := s.deploy.NeededImages(ctx)
	if err != nil { // never prune blind
		s.log.Warn("the limit for pulled images was not applied", "err", err)
		return 0, 0
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for node, st := range s.imageStores(ctx) {
		wg.Go(func() {
			key := node // as prunes name it: the server's own machine is ""
			if node == nodes.ServerID {
				key = ""
			}
			if !dry {
				if _, busy := imagePruning.LoadOrStore(key, true); busy {
					return
				}
				defer imagePruning.Delete(key)
			}
			refs := imageRefs(slices.DeleteFunc(slices.Clone(needs), func(n deploy.ImageNeed) bool { return !n.On(node) }))
			res, err := pruneImages(ctx, st, refs, setImagesPruneAge.Get(s.cfg, config.Instance), setImagesTimeout.Get(s.cfg, config.Instance), limit, dry, s.tellPrune(ctx, key))
			mu.Lock()
			n, freed = n+len(res.Removed), freed+res.ReclaimedBytes
			mu.Unlock()
			switch {
			case err != nil && ctx.Err() == nil:
				s.log.Warn("the limit for pulled images was not applied to a machine (tried again)", "node", node, "err", problemText(err))
			case !dry && len(res.Removed) > 0:
				s.log.Info("applied the limit for pulled images", "node", node, "removed", len(res.Removed), "freed_bytes", res.ReclaimedBytes)
			}
		})
	}
	wg.Wait()
	return n, freed
}

// tellPrune sends a machine's prune to the open pages.
func (s *Server) tellPrune(ctx context.Context, node string) func(ImagePruneProgress) {
	return func(pr ImagePruneProgress) {
		pr.Node = node
		s.bus.PublishEphemeral(store.NewEvent(ctx, domain.TopicInstance, eventImagesPrune, pr.ID, pr))
	}
}

// imageErr explains an agent failure.
func imageErr(err error) error {
	var away *nodes.Unreachable
	if errors.As(err, &away) {
		return problem(away.Problem())
	}
	switch connect.CodeOf(err) {
	case connect.CodeUnavailable:
		return problem(http.StatusServiceUnavailable, "agent_unreachable", "Can't reach the image store",
			"The kild agent or its containerd did not answer ("+err.Error()+"). Check them: systemctl status kild-agent containerd.")
	case connect.CodeFailedPrecondition:
		return problem(http.StatusConflict, "image_in_use", "Image in use",
			"A service or sandbox still runs from this image, and removing it would break that. Redeploy the service onto another image or delete the sandbox, then remove the image. Prune unused skips images in use.")
	case connect.CodeInvalidArgument:
		return problem(http.StatusUnprocessableEntity, "invalid", "Not an image store of this node", err.Error())
	case connect.CodeNotFound:
		return problem(http.StatusNotFound, "image_not_found", "Image not found", "It was already removed; refresh the list.")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return problem(http.StatusGatewayTimeout, "timeout", "The image store took too long", "Try again, or raise cache.images.timeout.")
	}
	return err
}

// imageSandboxes maps the sandbox ids among the images' workloads to their
// sandboxes, in one query (none when no image has a workload).
func (s *Server) imageSandboxes(ctx context.Context, list []*agentv1.Image, node string) (map[string]ImageSandbox, error) {
	if !slices.ContainsFunc(list, func(im *agentv1.Image) bool { return len(im.Workloads) > 0 }) {
		return nil, nil
	}
	out := map[string]ImageSandbox{}
	for p := (store.Page{Limit: 1000}); ; {
		l, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: sandbox.KindSandbox}, p)
		if err != nil {
			return nil, err
		}
		for _, r := range l.Items {
			var sb sandbox.Sandbox
			if json.Unmarshal(r.Data, &sb) != nil {
				continue
			}
			if on, _, _ := deploy.ParseAgentID(sb.Backend); on == node { // a node cannot name others' sandboxes
				out[sb.ID] = ImageSandbox{ID: sb.ID, Name: sb.Name, ProjectID: sb.ProjectID, EnvironmentID: sb.EnvironmentID}
			}
		}
		if l.Next == "" {
			return out, nil
		}
		p.After = l.Next
	}
}

func toNodeImages(list []*agentv1.Image, sandboxes map[string]ImageSandbox, needs []deploy.ImageNeed) NodeImages {
	out := NodeImages{Images: make([]NodeImage, 0, len(list))}
	for _, im := range list {
		// Sizes are the node's word: bounded so that no sum leaves what a browser counts exactly.
		n := NodeImage{Ref: im.Ref, Digest: im.Digest, SizeBytes: int64(min(im.SizeBytes, 1<<53/uint64(len(list)))), InUse: im.InUse, Namespace: im.Namespace}
		for _, w := range im.Workloads {
			if sb, ok := sandboxes[w]; ok {
				n.Sandboxes = append(n.Sandboxes, sb)
			}
		}
		if !n.InUse {
			n.NeededBy = neededBy(needs, im.Ref, im.Digest)
		}
		if im.CreatedAtMs > 0 {
			n.CreatedAt = time.UnixMilli(im.CreatedAtMs).UTC().Format(time.RFC3339)
		}
		out.Images = append(out.Images, n)
		out.TotalBytes += n.SizeBytes
		if n.InUse || len(n.NeededBy) > 0 {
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
		func(ctx context.Context, in *struct {
			Node string `query:"node" doc:"A node's id. Empty: the server's own machine."`
		}) (*struct{ Body NodeImages }, error) {
			if err := s.mirrorAdmin(ctx); err != nil {
				return nil, s.fail(err)
			}
			st, node, err := s.imageStore(in.Node)
			if err != nil {
				return nil, err
			}
			var list []*agentv1.Image
			stale := false
			if node != "" {
				a := askNodes(ctx, s, &s.nodeImages, []string{node}, func(ctx context.Context, _ string) ([]*agentv1.Image, error) { return st.Images(ctx) })[node]
				if !a.OK {
					return nil, imageErr(a.Err)
				}
				list, stale = a.Value, a.Stale
			} else {
				ctx, cancel := context.WithTimeout(ctx, setImagesTimeout.Get(s.cfg, config.Instance))
				defer cancel()
				if list, err = st.Images(ctx); err != nil {
					return nil, imageErr(err)
				}
			}
			sbx, err := s.imageSandboxes(ctx, list, node)
			if err != nil {
				return nil, s.fail(err)
			}
			needs, err := s.neededImages(ctx, node)
			if err != nil {
				return nil, s.fail(err)
			}
			out := toNodeImages(list, sbx, needs)
			out.Stale = stale
			return &struct{ Body NodeImages }{out}, nil
		})

	type pruneIn struct {
		Node string `query:"node" doc:"A node's id. Empty: the server's own machine."`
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
		Summary: "Remove every image no workload uses",
		Description: "Keeps images a service or sandbox uses, those a sleeping, paused or starting service needs, and those pulled within cache.images.prune_min_age. Rolling back to a removed image pulls it again. " +
			"When the machine's disk is still too full to pull anything after that, needed images go too, oldest first (its image.gc.needed_when_full). " +
			"It lists what goes first, then removes the images one by one: each step is sent as an " + eventImagesPrune + " event (ImagePruneProgress) on the instance topic, to admins. " +
			"One prune runs at a time on each machine (409 prune_running); it carries on if the request is closed."},
		func(ctx context.Context, in *pruneIn) (*pruneOut, error) {
			if err := s.mirrorAdmin(ctx); err != nil {
				return nil, s.fail(err)
			}
			st, node, err := s.imageStore(in.Node)
			if err != nil {
				return nil, err
			}
			if _, busy := imagePruning.LoadOrStore(node, true); busy {
				return nil, problem(http.StatusConflict, "prune_running", "A prune is already running",
					"Someone else's Prune unused is removing images on this node right now (its progress shows on the button). Wait for it to finish, then prune again if anything is left.")
			}
			defer imagePruning.Delete(node)
			ctx = context.WithoutCancel(ctx)
			needs, err := s.neededImages(ctx, node)
			if err != nil {
				return nil, s.fail(err)
			}
			res, err := pruneImages(ctx, st, imageRefs(needs), setImagesPruneAge.Get(s.cfg, config.Instance), setImagesTimeout.Get(s.cfg, config.Instance), 0, in.Body.DryRun, s.tellPrune(ctx, node))
			if err != nil {
				return nil, err
			}
			out := &pruneOut{}
			out.Body.Removed, out.Body.ReclaimedBytes = res.Removed, res.ReclaimedBytes
			return out, nil
		})

	type removeIn struct {
		Ref       string `query:"ref" required:"true" doc:"The image reference, as listed."`
		Node      string `query:"node" doc:"A node's id. Empty: the server's own machine."`
		Namespace string `query:"namespace" doc:"Its namespace, as listed (a sandbox image's). Empty: the agent's own."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "remove-node-image", Method: http.MethodDelete, Path: "/v1/cache/images", Tags: tags,
		Summary: "Remove one image no workload uses", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *removeIn) (*struct{}, error) {
			if err := s.mirrorAdmin(ctx); err != nil {
				return nil, s.fail(err)
			}
			st, node, err := s.imageStore(in.Node)
			if err != nil {
				return nil, err
			}
			if strings.TrimSpace(in.Ref) == "" {
				return nil, problem(http.StatusUnprocessableEntity, "invalid", "No image named", "Pass ?ref= with the image reference, as GET /v1/cache/images lists it.")
			}
			if err := s.imageFree(ctx, st, node, in.Ref); err != nil {
				return nil, err
			}
			ctx, cancel := context.WithTimeout(ctx, setImagesTimeout.Get(s.cfg, config.Instance))
			defer cancel()
			if err := st.RemoveImage(ctx, in.Ref, in.Namespace); err != nil {
				return nil, imageErr(err)
			}
			return nil, nil
		})
}

// imageFree refuses an image that a service which does not run now starts from again.
func (s *Server) imageFree(ctx context.Context, st agentImages, node, ref string) error {
	needs, err := s.neededImages(ctx, node)
	if err != nil {
		return s.fail(err)
	}
	if len(needs) == 0 {
		return nil
	}
	lctx, cancel := context.WithTimeout(ctx, setImagesTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	list, err := st.Images(lctx) // its digest: a service may name it by that
	if err != nil {
		return imageErr(err)
	}
	for _, im := range list {
		if im.Ref != ref {
			continue
		}
		if by := neededBy(needs, im.Ref, im.Digest); len(by) > 0 {
			return problem(http.StatusConflict, "image_needed", "A service still needs this image",
				fmt.Sprintf("%s is %s and starts from it again; without it, that start would first pull it. Delete that service or deploy it with another image first, or run kild agent images rm %s on the machine to remove it all the same.", by[0].Name, by[0].State, ref))
		}
	}
	return nil
}

// eventImagesPrune is the kind of the instance-topic events a running prune sends.
const eventImagesPrune = "images.prune"

// imagePruning holds the nodes ("": the server's own machine) being pruned: one
// prune at a time each, so every open Cache page shows the same progress.
var imagePruning sync.Map

// ImagePruneProgress is a running "Prune unused" (images.prune events on the
// instance topic, admins only): what it removes is counted before the first
// image goes, so the percentage is known from the start.
type ImagePruneProgress struct {
	ID         string `json:"id" doc:"This prune."`
	Node       string `json:"node,omitempty" doc:"The node it runs on; empty: the server's own machine."`
	State      string `json:"state" enum:"running,done,failed"`
	Total      int    `json:"total" doc:"Images it removes."`
	Done       int    `json:"done"`
	TotalBytes int64  `json:"totalBytes" doc:"Their sizes."`
	DoneBytes  int64  `json:"doneBytes"`
	Current    string `json:"current,omitempty" doc:"The image being removed."`
	Error      string `json:"error,omitempty" doc:"Why it stopped (state failed)."`
}

type prunedImages struct {
	Removed        []string
	ReclaimedBytes int64
}

// pruneImages removes the images nothing uses, older than minAge, one by
// one, sending progress before each and at the end. An image that got used
// meanwhile is skipped (the agent refuses it); another failure stops the
// prune with what was removed so far kept. timeout bounds each agent call.
// needed are kept too, unless the agent finds its disk still full at the end.
// With a limit only as many go as bring all images under it, those pulled
// longest ago first.
func pruneImages(ctx context.Context, st agentImages, needed []string, minAge, timeout time.Duration, limit int64, dryRun bool, send func(ImagePruneProgress)) (prunedImages, error) {
	lctx, cancel := context.WithTimeout(ctx, timeout)
	list, err := st.Images(lctx)
	cancel()
	if err != nil {
		return prunedImages{}, imageErr(err)
	}
	out := prunedImages{Removed: []string{}}
	pr := ImagePruneProgress{ID: domain.NewID("imgprune"), State: "running"}
	var todo []*agentv1.Image
	kept, held := image.Kept(needed), false
	var total int64
	for _, im := range list {
		total += int64(im.SizeBytes)
	}
	if limit > 0 {
		list = slices.SortedStableFunc(slices.Values(list), func(a, b *agentv1.Image) int { return cmp.Compare(a.CreatedAtMs, b.CreatedAtMs) })
	}
	for _, im := range list {
		if limit > 0 && total-pr.TotalBytes <= limit {
			break
		}
		if im.InUse || time.Since(time.UnixMilli(im.CreatedAtMs)) < minAge {
			continue
		}
		if kept(im.Ref, im.Digest) {
			held = true
			continue
		}
		todo = append(todo, im)
		pr.Total++
		pr.TotalBytes += int64(im.SizeBytes)
	}
	if dryRun {
		for _, im := range todo {
			out.Removed = append(out.Removed, im.Ref)
		}
		out.ReclaimedBytes = pr.TotalBytes
		return out, nil
	}
	for _, im := range todo {
		pr.Current = im.Ref
		send(pr)
		rctx, cancel := context.WithTimeout(ctx, timeout)
		err := st.RemoveImage(rctx, im.Ref, im.Namespace)
		cancel()
		switch {
		case err == nil:
			out.Removed = append(out.Removed, im.Ref)
			out.ReclaimedBytes += int64(im.SizeBytes)
		case connect.CodeOf(err) == connect.CodeFailedPrecondition, connect.CodeOf(err) == connect.CodeNotFound:
			// started meanwhile, or already gone: nothing to do
		default:
			e := imageErr(err)
			pr.State, pr.Current, pr.Error = "failed", "", problemText(e)
			send(pr)
			return out, e
		}
		pr.Done++
		pr.DoneBytes += int64(im.SizeBytes)
	}
	if held && limit == 0 { // the agent knows its disk; one that does not know the list yet would take them all
		kctx, cancel := context.WithTimeout(ctx, timeout)
		err := st.KeepImages(kctx, needed)
		if err == nil {
			var res *agentv1.PruneImagesResponse
			if res, err = st.PruneImages(kctx, minAge, false); err == nil {
				out.Removed = append(out.Removed, res.Removed...)
				out.ReclaimedBytes += int64(res.ReclaimedBytes) //nolint:gosec // an estimate of a disk's content
			}
		}
		cancel()
		if err != nil && connect.CodeOf(err) != connect.CodeUnimplemented {
			e := imageErr(err)
			pr.State, pr.Current, pr.Error = "failed", "", problemText(e)
			send(pr)
			return out, e
		}
	}
	if len(todo) > 0 {
		pr.State, pr.Current = "done", ""
		send(pr)
	}
	return out, nil
}
