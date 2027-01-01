package deploy

// A service's own build cache (D481, D482). BuildKit finds a layer by what made
// it, whoever that was, and of several results it takes the newest. So "without
// the cache" for one service would give its fresh results to every other one,
// and deleting the newest brings the old one back. Instead, a service whose cache
// was cleared builds under a key of its own: it neither finds what was there
// before nor changes what others find, and its next builds are as fast as ever.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

var setBuildCache = config.NewBool("deploy.build.cache", true,
	config.Desc("Use the build cache", "Builds take over what the last ones made: layers, package caches and the caches of build tools. Off: every build starts from nothing and leaves nothing for the next one. "+
		"A service can have its own choice in its Build settings."), scoped)

// RecordOwnCache is the kind of the records: one for an environment, with its services in it.
const RecordOwnCache = "cache.own"

// OwnCache says that a service no longer uses what was in the build cache at At.
type OwnCache struct {
	Key   string    `json:"key"` // CacheDescriptors.own_key
	At    time.Time `json:"at"`
	By    string    `json:"by,omitempty"`    // a user's id
	Clear bool      `json:"clear,omitempty"` // somebody cleared the cache; else it was deployed again without it
	Built bool      `json:"built,omitempty"` // a build with Key has worked
	// Keep: layers the service had for itself were deleted, so the common cache
	// would make its next build slow once more. It goes on with its own.
	Keep bool `json:"keep,omitempty"`
	// Image is what ran then, and Architecture its processor. When the first
	// build with Key makes the same layers, what was ignored is as good.
	Image        string `json:"image,omitempty"`
	Architecture string `json:"architecture,omitempty"`
}

// Used reports whether a build with it took anything from a cache.
func (o OwnCache) Used() bool { return o.Key == "" || o.Built }

// OwnCaches are the services of an environment with a cache of their own.
func OwnCaches(ctx context.Context, ops store.Ops, env string) (map[string]OwnCache, error) {
	r, err := ops.GetRecord(ctx, RecordOwnCache, env)
	if errors.Is(err, store.ErrNotFound) {
		return map[string]OwnCache{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]OwnCache{}
	return out, json.Unmarshal(r.Data, &out)
}

// AllOwnCaches is OwnCaches for the whole server, by environment.
func AllOwnCaches(ctx context.Context, ops store.Ops) (map[string]map[string]OwnCache, error) {
	out := map[string]map[string]OwnCache{}
	for page := (store.Page{Limit: 1000}); ; {
		list, err := ops.ListRecords(ctx, store.RecordFilter{Kind: RecordOwnCache}, page)
		if err != nil {
			return nil, err
		}
		for _, r := range list.Items {
			m := map[string]OwnCache{}
			if err := json.Unmarshal(r.Data, &m); err != nil {
				return nil, err
			}
			out[r.ID] = m
		}
		if list.Next == "" {
			return out, nil
		}
		page.After = list.Next
	}
}

func saveOwnCaches(ctx context.Context, tx store.Tx, env string, m map[string]OwnCache) error {
	if len(m) == 0 {
		return DropOwnCaches(ctx, tx, env)
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return tx.PutRecord(ctx, &store.Record{Kind: RecordOwnCache, ID: env, Scope: "environment", ScopeID: env, Data: raw})
}

// DropOwnCaches forgets them, when the environment is deleted.
func DropOwnCaches(ctx context.Context, tx store.Tx, env string) error {
	if err := tx.DeleteRecord(ctx, RecordOwnCache, env); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return nil
}

// CopyOwnCaches has the copies of services ignore what the services do: ids are
// the new ids by the old ones (envs.Rekey). From then on they share a cache.
func CopyOwnCaches(ctx context.Context, tx store.Tx, from, to string, ids map[string]string) error {
	have, err := OwnCaches(ctx, tx, from)
	if err != nil {
		return err
	}
	out := map[string]OwnCache{}
	for id, o := range have {
		if ids[id] != "" {
			o.Image = "" // the copy never ran it, and goes on with what the other one has
			out[ids[id]] = o
		}
	}
	if len(out) == 0 {
		return nil
	}
	return saveOwnCaches(ctx, tx, to, out)
}

// newCacheKey is greater than every one made before.
func newCacheKey() string { return strings.TrimPrefix(domain.NewID("c"), "c_") }

// IgnoreCache gives a service a cache of its own, empty, and returns the key.
func (e *Engine) IgnoreCache(ctx context.Context, tx store.Tx, env, service, by string, clear bool) (string, error) {
	m, err := OwnCaches(ctx, tx, env)
	if err != nil {
		return "", err
	}
	o := OwnCache{Key: newCacheKey(), At: time.Now().UTC(), By: by, Clear: clear}
	old := m[service]
	o.Keep = clear || old.Keep || old.Built
	serving, err := tx.ServingDeployments(ctx, env)
	if err != nil {
		return "", err
	}
	if d := serving[service]; d != nil {
		snap := ReadSnapshot(d)
		o.Image, o.Architecture = d.ImageDigest, archOf(&snap)
	}
	m[service] = o
	return o.Key, saveOwnCaches(ctx, tx, env, m)
}

// ShareCache has a service use the common cache again. key: only if that is
// still its own ("": whatever it is).
func ShareCache(ctx context.Context, tx store.Tx, env, service, key string) (bool, error) {
	m, err := OwnCaches(ctx, tx, env)
	if err != nil {
		return false, err
	}
	o, ok := m[service]
	if !ok || key != "" && o.Key != key {
		return false, nil
	}
	delete(m, service)
	return true, saveOwnCaches(ctx, tx, env, m)
}

// UsesCache is the switch "Use the build cache" of a service, and where it is
// set: "service", or the setting. r nil: of what an environment builds otherwise.
func (e *Engine) UsesCache(r *domain.Resource, project, env string) (on bool, where string) {
	switch specOf(r).Config.BuildCache {
	case "on":
		return true, "service"
	case "off":
		return false, "service"
	}
	return setBuildCache.Get(e.cfg, e.chain(project, env)), setBuildCache.Key
}

// ownKey is for ToolCacheSecrets, which keeps the caches of tools apart by it too.
type ownKey struct{}

// OwnKey is the key of the build that ctx is for, "" when it shares its cache.
func OwnKey(ctx context.Context) string {
	k, _ := ctx.Value(ownKey{}).(string)
	return k
}

// withoutCache has a build find nothing and leave nothing that another finds:
// its layers are deleted by the next one.
func withoutCache(req *builderv1.BuildRequest) {
	k := newCacheKey()
	req.Cache = &buildcachev1.CacheDescriptors{MountNamespace: req.Cache.GetMountNamespace(), Disabled: true, OwnKey: k, Fresh: true, DropBefore: k}
}

// ownCache decides, once for a build, which cache it has. What it started with
// counts to its end, whatever is cleared meanwhile. An error ends the build: one
// that cannot tell what to ignore would use it.
func (e *Engine) ownCache(ctx context.Context, d *domain.Deployment, snap *Snapshot, req *builderv1.BuildRequest) (OwnCache, error) {
	log := func(l string) { e.logs(d.ResourceID, d.ID, "build", l) }
	if on, where := e.UsesCache(snap.Resource, snap.ProjectID, d.EnvironmentID); !on || req.Cache.GetDisabled() {
		if !on && where == "service" {
			log("Building without a cache, as this service's Build settings say")
		} else if !on {
			log("Building without a cache (" + where + ")")
		}
		withoutCache(req)
		return OwnCache{}, nil
	}
	m, err := OwnCaches(ctx, e.st, d.EnvironmentID)
	if err != nil {
		return OwnCache{}, fmt.Errorf("read which build cache this service ignores: %w", err)
	}
	o := m[d.ResourceID]
	if o.Key == "" { // somebody shared the cache again since; this one was still asked for without
		o.Key = snap.NoCache
	}
	if req.Cache == nil {
		req.Cache = &buildcachev1.CacheDescriptors{}
	}
	c := req.Cache
	c.OwnKey, c.Fresh = o.Key, o.Key != "" && !o.Built
	if o.Key == "" || o.Keep || o.Built { // until then the old layers may be good again
		c.DropBefore = newCacheKey()
	}
	switch {
	case c.Fresh && o.Clear:
		log("This service's build cache was cleared, so this build starts from nothing")
	case c.Fresh:
		log("Building without what was in the cache before")
	}
	return o, nil
}

// builtFresh is for after a build that worked. The first one with a key is
// compared with the image from before: when all its layers are the same, what was
// ignored was fine, and the service shares its cache again. A build that began
// before the key was made, and was still there when the server started again,
// has nothing of it.
func (e *Engine) builtFresh(ctx context.Context, d *domain.Deployment, snap *Snapshot, o OwnCache, img string) {
	if o.Key == "" || o.Built || o.At.Truncate(time.Millisecond).After(d.UpdatedAt) {
		return
	}
	same, all := 0, false
	var layers []string
	if o.Image != "" && o.Architecture == archOf(snap) && e.imageLayers != nil {
		before, err := e.imageLayers(ctx, o.Image)
		if err == nil {
			layers, err = e.imageLayers(ctx, img)
		}
		if err != nil {
			e.log.Debug("could not compare an image with the one before", "deployment", d.ID, "err", err)
		}
		for i, l := range layers {
			if i < len(before) && before[i] == l {
				same++
			}
		}
		all = len(layers) > 0 && slices.Equal(before, layers)
	}
	var shares bool
	err := e.st.Tx(ctx, func(tx store.Tx) (err error) {
		if all && !o.Keep {
			shares, err = ShareCache(ctx, tx, d.EnvironmentID, d.ResourceID, o.Key)
			return err
		}
		m, err := OwnCaches(ctx, tx, d.EnvironmentID)
		if err != nil || m[d.ResourceID].Key != o.Key { // it was cleared again meanwhile
			return err
		}
		o.Built, o.Image, o.Architecture = true, "", ""
		m[d.ResourceID] = o
		return saveOwnCaches(ctx, tx, d.EnvironmentID, m)
	})
	switch {
	case err != nil:
		e.log.Warn("could not write down that a service has a build cache of its own again; its next build works it out", "deployment", d.ID, "err", err)
	case all:
		l := "All " + fmt.Sprint(same) + " layers came out as before, so nothing was uploaded"
		if shares {
			l += ". The old cache is fine and is used again"
		}
		e.logs(d.ResourceID, d.ID, "build", l)
	case same > 0:
		e.logs(d.ResourceID, d.ID, "build", fmt.Sprintf("%d of %d layers came out as before and were not uploaded again", same, len(layers)))
	}
}

// noCacheFor is for builds that are for no service: a function's compile, a dev
// box. They have the switch of their environment.
func (e *Engine) noCacheFor(in build.IsolatedBuild, req *builderv1.BuildRequest) {
	if req.Cache.GetOwnKey() != "" { // the try before
		return
	}
	if in.Service == "" && in.Project != "" {
		if on, where := e.UsesCache(nil, in.Project, in.Environment); !on {
			in.Log("Building without a cache (" + where + ")")
			withoutCache(req)
			return
		}
	}
	if req.Cache.GetDisabled() {
		withoutCache(req)
	}
}

// NoCacheRefusal is why a service cannot be deployed without the build cache,
// "" when it can.
func (e *Engine) NoCacheRefusal(r *domain.Resource) (what, fix string) {
	sp := specOf(r)
	if ci, ok := ciBuilders[sp.Config.Builder]; ok {
		return ci.title + " builds this service, and Kild has no part in the cache it uses", "Clear the cache there, or turn it off in the workflow"
	}
	if sp.Source.Image != "" && sp.Source.Repo == "" {
		return "This service runs an image, so nothing is built", "Deploy it again without this option"
	}
	if snap := (&Snapshot{Resource: r}); r != nil && isolate(snap) { // a function or a static site: only some are built
		if p := fetchPlan(snap); p == nil || p.Pull || p.Compile || p.DockerfileInline != "" && !staticSite(snap) {
			return "Its files are used as they are, so there is no build that could leave out a cache", "Deploy it again without this option"
		}
	}
	return "", ""
}

// LocalImage is an image of Kild's own registry as its repository and digest.
func LocalImage(cfg *config.Resolver, ref string) (repo, digest string, ok bool) {
	rest, ok := strings.CutPrefix(ref, registry.RefHost(cfg)+"/")
	repo, digest, pinned := strings.Cut(rest, "@")
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		repo = repo[:i]
	}
	return repo, digest, ok && pinned
}
