package api

// The build cache of one service (D481, D482): whether it uses one, clearing it
// without touching what others use, and going back to the common one. What a
// clear deletes is worked out like every clean-up (ops_layers_clean.go).

import (
	"context"
	"net/http"
	"slices"
	"sync"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/layers"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/store"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
)

var buildCacheProp = x{"x-kild-impact": "none", "type": "string", "title": "Use the build cache", "enum": []string{"default", "on", "off"}, "default": "default",
	"x-ui": x{"widget": "buildcache", "group": "Build", "order": 7, "showIf": x{"image": false}, "docs": docs + "#build-cache", "options": []x{
		opt("default", "As the environment", "What the setting deploy.build.cache says for it.", "Default", "accent"),
		opt("on", "On", "Builds take over what the last ones made."),
		opt("off", "Off", "Every build starts from nothing."),
	}, "help": "Off: builds read no layers, package caches or caches of build tools, and leave none."}}

func init() { serviceSchema = withProp(serviceSchema, "buildCache", buildCacheProp) }

// ServiceCacheOwn says since when a service has a build cache of its own.
type ServiceCacheOwn struct {
	Since   string `json:"since" format:"date-time"`
	Cleared bool   `json:"cleared" doc:"Its cache was cleared. False: it was deployed again without the cache."`
	Built   bool   `json:"built" doc:"A build has filled it. Until then the next build starts from nothing."`
}

// ServiceCache is the build cache of a service.
type ServiceCache struct {
	On        bool             `json:"on" doc:"Its builds use a cache."`
	SetBy     string           `json:"setBy" enum:"service,setting" doc:"setting: deploy.build.cache."`
	Default   bool             `json:"default" doc:"What it has without a choice of its own."`
	Own       *ServiceCacheOwn `json:"own,omitempty" doc:"It has one of its own and shares nothing with other services."`
	NoBuild   string           `json:"noBuild,omitempty" doc:"Why Kild has no cache for it: an image runs, or a forge builds it."`
	Bytes     int64            `json:"bytes" doc:"Layers on this server that its next build can use."`
	MayDeploy bool             `json:"mayDeploy" doc:"You may clear it."`
}

// ServiceCacheClear is what clearing would do.
type ServiceCacheClear struct {
	Layers       LayerPreview `json:"layers" doc:"token is always set: also with nothing to delete, later builds ignore what is there. stays.shared: what others use, or may have used. It is ignored for this service and not deleted."`
	SavedBytes   uint64       `json:"savedBytes" doc:"Its saved build caches, which go too: of all branches and processors."`
	SavedEntries uint64       `json:"savedEntries"`
	Machines     []string     `json:"machines" nullable:"false" doc:"Other machines that build: each deletes its part after the next build of this service there."`
	Problems     []string     `json:"problems" nullable:"false" doc:"What could not be read."`
}

// ServiceCacheCleared is what a clear did.
type ServiceCacheCleared struct {
	Layers     int      `json:"layers"`
	FreedBytes int64    `json:"freedBytes" doc:"Layers and saved caches."`
	Problems   []string `json:"problems" nullable:"false" doc:"What could not be deleted now, and when it goes. Later builds ignore it in any case."`
}

// noCacheFits refuses a build without the cache where nothing of Kild's is built.
func (s *Server) noCacheFits(r *domain.Resource, noCache bool) error {
	if !noCache {
		return nil
	}
	if what, fix := s.deploy.NoCacheRefusal(r); what != "" {
		return problem(http.StatusUnprocessableEntity, "no_build", what, fix+".")
	}
	return nil
}

func (s *Server) serviceCache(ctx context.Context, id string) (*ServiceCache, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, err
	}
	e, pr, _, r, err := s.resource(ctx, p, authz.Read, id)
	if err != nil {
		return nil, err
	}
	out := &ServiceCache{SetBy: "setting"}
	out.NoBuild, _ = s.deploy.NoCacheRefusal(r)
	on, where := s.deploy.UsesCache(r, pr.ID, e.ID)
	if out.On = on; where == "service" {
		out.SetBy = "service"
	}
	out.Default, _ = s.deploy.UsesCache(nil, pr.ID, e.ID)
	if out.MayDeploy, err = s.Authz.Can(ctx, p, authz.Deploy, authz.ProjectResource(pr)); err != nil {
		return nil, err
	}
	m, err := deploy.OwnCaches(ctx, s.st, e.ID)
	if err != nil {
		return nil, err
	}
	o, own := m[id]
	if own {
		out.Own = &ServiceCacheOwn{Since: rfc(o.At), Cleared: o.Clear, Built: o.Built}
	}
	s.layers.mu.Lock() // what is known already: this is no page to wait for BuildKit
	last := s.layers.last
	s.layers.mu.Unlock()
	if last != nil && on {
		for _, c := range last.caches {
			for _, l := range c.Layers {
				if slices.ContainsFunc(l.Owners, func(u layers.Use) bool {
					return u.Owner.Environment() == e.ID && u.Owner.Service() == id && (!l.IsRun() || u.Key == o.Key)
				}) {
					out.Bytes += l.Size
				}
			}
		}
	}
	return out, nil
}

// cachedService checks that the caller may clear the cache of a service, and that it has one.
func (s *Server) cachedService(ctx context.Context, id string) (*domain.Environment, *domain.Project, *domain.Resource, layers.Owner, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, nil, nil, "", err
	}
	e, pr, _, r, err := s.resource(ctx, p, authz.Deploy, id)
	if err != nil {
		return nil, nil, nil, "", err
	}
	if err := s.noCacheFits(r, true); err != nil {
		return nil, nil, nil, "", err
	}
	return e, pr, r, layers.NewOwner(pr.ID, e.ID, id, false), nil
}

// savedCaches asks every build cache component about a service, all at once.
func (s *Server) savedCaches(ctx context.Context, do func(context.Context, cacheClient) error) (problems []string) {
	ctx, cancel := context.WithTimeout(ctx, setCacheUsageTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, c := range s.cacheClients(ctx, "") {
		wg.Go(func() {
			if err := do(ctx, c); err != nil {
				mu.Lock()
				defer mu.Unlock()
				problems = append(problems, c.v.Name+": "+cacheErr(err))
			}
		})
	}
	wg.Wait()
	slices.Sort(problems)
	return problems
}

func (s *Server) previewServiceClear(ctx context.Context, id string) (*ServiceCacheClear, error) {
	_, pr, _, owner, err := s.cachedService(ctx, id)
	if err != nil {
		return nil, err
	}
	all := int64(0)
	pv, err := s.previewCleanup(ctx, LayerSelection{UnusedHours: &all, ServiceID: id, only: &owner})
	if err != nil {
		return nil, err
	}
	out := &ServiceCacheClear{Layers: *pv, Machines: []string{}}
	var mu sync.Mutex
	scope := &buildcachev1.Scope{WorkspaceId: pr.WorkspaceID, ProjectId: pr.ID, ServiceId: id}
	out.Problems = s.savedCaches(ctx, func(ctx context.Context, c cacheClient) error {
		res, err := c.c.Usage(ctx, connect.NewRequest(&buildcachev1.UsageRequest{Scope: scope}))
		if err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		out.SavedBytes, out.SavedEntries = out.SavedBytes+res.Msg.Bytes, out.SavedEntries+res.Msg.Entries
		return nil
	})
	if out.Problems == nil {
		out.Problems = []string{}
	}
	if s.nodes != nil {
		places, err := s.nodes.BuildPlaces()
		if err != nil {
			out.Problems = append(out.Problems, "The other machines: "+err.Error())
		}
		for _, x := range places {
			if nodes.Builds(x.Role) {
				out.Machines = append(out.Machines, x.Name)
			}
		}
	}
	return out, nil
}

func (s *Server) clearService(ctx context.Context, id, token string) (*ServiceCacheCleared, error) {
	e, pr, r, owner, err := s.cachedService(ctx, id)
	if err != nil {
		return nil, err
	}
	p, err := me(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.planOf(token, p.User.ID, &owner); err != nil {
		return nil, err
	}
	ctx = context.WithoutCancel(ctx) // a closed page does not stop half way
	// First: a build that starts while this deletes ignores what is left.
	if err := s.st.Tx(ctx, func(tx store.Tx) error {
		_, err := s.deploy.IgnoreCache(ctx, tx, e.ID, id, p.User.ID, true)
		return err
	}); err != nil {
		return nil, err
	}
	out := &ServiceCacheCleared{Problems: []string{}}
	const later = " Its next build deletes what is left."
	if freed, err := s.runCleanup(ctx, token, "", &owner); err != nil {
		out.Problems = append(out.Problems, "No layers were deleted now: "+err.Error()+"."+later)
	} else {
		out.Layers, out.FreedBytes = freed.Deleted, freed.FreedBytes
		for _, x := range freed.Errors {
			out.Problems = append(out.Problems, x+"."+later)
		}
	}
	var mu sync.Mutex
	scope := &buildcachev1.Scope{WorkspaceId: pr.WorkspaceID, ProjectId: pr.ID, ServiceId: id}
	out.Problems = append(out.Problems, s.savedCaches(ctx, func(ctx context.Context, c cacheClient) error {
		res, err := c.c.Purge(ctx, connect.NewRequest(&buildcachev1.PurgeRequest{Scope: scope}))
		if err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		out.FreedBytes += int64(res.Msg.FreedBytes) //nolint:gosec // bytes on a disk
		return nil
	})...)
	s.auditQuiet(ctx, audit.Entry{Action: "cache.cleared", TargetKind: "service", TargetID: id, TargetName: r.Name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID,
		Meta: map[string]any{"environmentId": e.ID, "layers": out.Layers, "freedBytes": out.FreedBytes}})
	return out, nil
}

func (s *Server) registerServiceCache() {
	tags := []string{"Build cache"}
	huma.Register(s.api, huma.Operation{OperationID: "get-build-cache", Method: http.MethodGet, Path: "/v1/resources/{id}/build-cache", Tags: tags,
		Summary: "The build cache of a service", Description: "Whether its builds use one, and whether that is its own. Turn it off with config.buildCache of the service, or with the setting deploy.build.cache for an environment, a project or a workspace."},
		func(ctx context.Context, in *resourceIn) (*struct{ Body ServiceCache }, error) {
			v, err := s.serviceCache(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body ServiceCache }{*v}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "preview-clear-build-cache", Method: http.MethodPost, Path: "/v1/resources/{id}/build-cache/preview", Tags: tags,
		Summary:     "What clearing the build cache of a service would do",
		Description: "Deletes nothing. What only this service uses would go. What other services use too, or may have used, stays for them, and this service ignores it."},
		func(ctx context.Context, in *resourceIn) (*struct{ Body ServiceCacheClear }, error) {
			v, err := s.previewServiceClear(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body ServiceCacheClear }{*v}, nil
		})
	type clearServiceIn struct {
		ID   string `path:"id" doc:"Resource id."`
		Body struct {
			Token string `json:"token" doc:"layers.token of the preview."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "clear-build-cache", Method: http.MethodPost, Path: "/v1/resources/{id}/build-cache/clear", Tags: tags,
		Summary:     "Clear the build cache of a service",
		Description: "Deletes at most what the preview showed. The next build starts from nothing, and the service then has a cache of its own. A build that runs goes on with what it started with. Needs deploy rights."},
		func(ctx context.Context, in *clearServiceIn) (*struct{ Body ServiceCacheCleared }, error) {
			v, err := s.clearService(ctx, in.ID, in.Body.Token)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body ServiceCacheCleared }{*v}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "share-build-cache", Method: http.MethodPost, Path: "/v1/resources/{id}/build-cache/share", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary:     "Have a service use the common build cache again",
		Description: "After a clear, or a deployment without the cache, a service has a cache of its own. This ends it: the next build may take over what other services made, and what was ignored if it is still there."},
		func(ctx context.Context, in *resourceIn) (*struct{}, error) {
			e, pr, r, _, err := s.cachedService(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			var did bool
			if err := s.st.Tx(ctx, func(tx store.Tx) (err error) {
				did, err = deploy.ShareCache(ctx, tx, e.ID, in.ID, "")
				return err
			}); err != nil {
				return nil, s.fail(err)
			}
			if did {
				s.auditQuiet(ctx, audit.Entry{Action: "cache.shared", TargetKind: "service", TargetID: in.ID, TargetName: r.Name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID,
					Meta: map[string]any{"environmentId": e.ID}})
			}
			return nil, nil
		})
}
