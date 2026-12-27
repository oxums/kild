package api

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

var setIndexRebuild = config.NewDuration("api.index.rebuild_interval", time.Hour,
	config.Desc("Resource index safety rebuild", "The resource → environment index and the environment cache used by live samples are kept current from committed events. "+
		"As a safety net they are rebuilt from the database this often; 0 = never."),
	config.UnitOf("ms"), config.Range(0, float64(7*24*time.Hour/time.Millisecond)), config.IsAdvanced())

// resourceIndex maps resource id → environment id, for routes and live topics
// that name only a resource (/v1/resources/{id}/…, resource.<id>.logs), and
// caches each watched environment's head document and latest deployments for
// the live producers (metrics, wires, logs), so a sample tick reads no database.
//
// Both are kept current from the store's commit hook (the same feed as the
// event bus): revision.created and environment.created mark an environment's
// resources dirty, reloaded in one query at the next lookup; deployment.* and
// revision.created drop its cache entry; project or workspace deletion (which
// cascade without per-environment events) schedule a full rebuild. Loads race
// safely with invalidations through a sequence number: a load that started
// before an invalidation does not install its result.
//
// shortcut: in memory on one node, fed by this node's commits; with several API
// nodes, a resource → env column in the store and bus-fed invalidation replace it (P4).
type resourceIndex struct {
	st store.Store

	loadMu sync.Mutex // one index refresh at a time

	mu       sync.RWMutex
	seq      uint64            // bumped by every invalidation
	envOf    map[string]string // resource → env
	dirty    map[string]uint64 // env → seq when its head changed; resources reloaded at the next lookup
	full     uint64            // seq when a full rebuild was asked for; 0 = none
	envs     map[string]*envEntry
	inval    map[string]uint64 // env → seq of its last cache invalidation
	clearSeq uint64            // seq of the last whole-cache clear
}

type envEntry struct {
	doc    *domain.Document
	latest map[string]*domain.Deployment
}

func newResourceIndex(st store.Store) *resourceIndex {
	x := &resourceIndex{st: st, envOf: map[string]string{}, dirty: map[string]uint64{}, envs: map[string]*envEntry{},
		inval: map[string]uint64{}, seq: 1, full: 1}
	st.AfterCommit(x.onCommit)
	return x
}

// onCommit runs in the store's commit hook: map updates only, never blocks.
func (x *resourceIndex) onCommit(c store.Commit) {
	if len(c.Events) == 0 {
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, e := range c.Events {
		switch {
		case e.Kind == "project.deleted" || e.Kind == "workspace.deleted":
			x.seq++
			x.full, x.clearSeq = x.seq, x.seq
			clear(x.envs)
		case e.Kind == "environment.created":
			x.seq++
			x.dirty[e.SubjectID] = x.seq
		case strings.HasPrefix(e.Topic, "env.") && !strings.HasPrefix(e.Kind, "changeset."):
			envID := strings.TrimPrefix(e.Topic, "env.")
			x.seq++
			delete(x.envs, envID)
			x.inval[envID] = x.seq
			switch e.Kind {
			case "revision.created":
				x.dirty[envID] = x.seq
			case "environment.deleted":
				delete(x.dirty, envID)
				for id, env := range x.envOf {
					if env == envID {
						delete(x.envOf, id)
					}
				}
			}
		}
	}
}

// invalidateAll schedules a full index rebuild and drops the environment cache (the safety net).
func (x *resourceIndex) invalidateAll() {
	x.mu.Lock()
	x.seq++
	x.full, x.clearSeq = x.seq, x.seq
	clear(x.envs)
	x.mu.Unlock()
}

// rebuildLoop runs the safety net every api.index.rebuild_interval until ctx ends.
func (x *resourceIndex) rebuildLoop(ctx context.Context, cfg *config.Resolver) {
	for {
		every := setIndexRebuild.Get(cfg, config.Instance)
		if every <= 0 {
			every = time.Minute // off: look at the setting again later
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		if setIndexRebuild.Get(cfg, config.Instance) > 0 {
			x.invalidateAll()
		}
	}
}

// refresh brings the index up to date: a full rebuild if one is due, else a
// reload of the dirty environments' heads (one query).
func (x *resourceIndex) refresh(ctx context.Context) error {
	x.mu.RLock()
	idle := x.full == 0 && len(x.dirty) == 0
	x.mu.RUnlock()
	if idle {
		return nil
	}
	x.loadMu.Lock()
	defer x.loadMu.Unlock()
	x.mu.RLock()
	full := x.full
	dirty := make(map[string]uint64, len(x.dirty))
	for env, s := range x.dirty {
		dirty[env] = s
	}
	start := x.seq
	x.mu.RUnlock()
	if full != 0 {
		return x.rebuild(ctx, start)
	}
	if len(dirty) == 0 {
		return nil
	}
	ids := make([]string, 0, len(dirty))
	for env := range dirty {
		ids = append(ids, env)
	}
	heads, err := x.st.HeadDocuments(ctx, ids)
	if err != nil {
		return err
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, env := range ids {
		if x.dirty[env] != dirty[env] {
			continue // changed again meanwhile: reloaded next time
		}
		delete(x.dirty, env)
		var doc *domain.Document
		if rev := heads[env]; rev != nil {
			doc = rev.Document
		}
		x.putLocked(env, doc)
	}
	return nil
}

// rebuild reads every head document (three queries). start is x.seq when it began.
func (x *resourceIndex) rebuild(ctx context.Context, start uint64) error {
	var projectIDs []string
	after := ""
	for {
		page, err := x.st.ListProjects(ctx, store.ProjectFilter{}, store.Page{After: after, Limit: 500})
		if err != nil {
			return err
		}
		for _, p := range page.Items {
			projectIDs = append(projectIDs, p.ID)
		}
		if page.Next == "" {
			break
		}
		after = page.Next
	}
	m := map[string]string{}
	if len(projectIDs) > 0 {
		envs, err := x.st.ListEnvironments(ctx, projectIDs...)
		if err != nil {
			return err
		}
		ids := make([]string, len(envs))
		for i, e := range envs {
			ids[i] = e.ID
		}
		heads, err := x.st.HeadDocuments(ctx, ids)
		if err != nil {
			return err
		}
		for envID, rev := range heads {
			if rev.Document != nil {
				for id := range rev.Document.Resources {
					m[id] = envID
				}
			}
		}
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.envOf = m
	if x.full <= start {
		x.full = 0
	}
	for env, s := range x.dirty {
		if s <= start {
			delete(x.dirty, env)
		}
	}
	return nil
}

// env returns the environment holding a resource, or store.ErrNotFound. While the
// store can not be read, what is loaded holds: a resource never moves to another one.
func (x *resourceIndex) env(ctx context.Context, resourceID string) (string, error) {
	err := x.refresh(ctx)
	x.mu.RLock()
	envID, ok := x.envOf[resourceID]
	x.mu.RUnlock()
	switch {
	case ok:
		return envID, nil
	case err != nil:
		return "", err
	}
	return "", store.ErrNotFound
}

// count is how many resources the environments in envs hold.
func (x *resourceIndex) count(ctx context.Context, envs map[string]string) (int, error) {
	if err := x.refresh(ctx); err != nil {
		return 0, err
	}
	x.mu.RLock()
	defer x.mu.RUnlock()
	n := 0
	for _, env := range x.envOf {
		if _, ok := envs[env]; ok {
			n++
		}
	}
	return n, nil
}

// envIDs is every environment that has resources (the fake telemetry walks them).
func (x *resourceIndex) envIDs(ctx context.Context) []string {
	_ = x.refresh(ctx)
	x.mu.RLock()
	defer x.mu.RUnlock()
	seen := map[string]bool{}
	out := []string{}
	for _, env := range x.envOf {
		if !seen[env] {
			seen[env] = true
			out = append(out, env)
		}
	}
	return out
}

// put records the resources of an environment's new head document (right
// after an apply, before the commit hook's reload).
func (x *resourceIndex) put(envID string, doc *domain.Document) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.putLocked(envID, doc)
}

func (x *resourceIndex) putLocked(envID string, doc *domain.Document) {
	for id, e := range x.envOf {
		if e == envID && (doc == nil || doc.Resources[id] == nil) {
			delete(x.envOf, id)
		}
	}
	if doc != nil {
		for id := range doc.Resources {
			x.envOf[id] = envID
		}
	}
}

// state returns an environment's head document and newest deployment per
// resource: from the cache, or two indexed queries after a change.
func (x *resourceIndex) state(ctx context.Context, envID string) (*domain.Document, map[string]*domain.Deployment, error) {
	x.mu.RLock()
	e := x.envs[envID]
	start := x.seq
	x.mu.RUnlock()
	if e != nil {
		return e.doc, e.latest, nil
	}
	e = &envEntry{doc: domain.NewDocument()}
	heads, err := x.st.HeadDocuments(ctx, []string{envID})
	if err != nil {
		return nil, nil, err
	}
	if rev := heads[envID]; rev != nil && rev.Document != nil {
		e.doc = rev.Document
		if e.latest, err = x.st.LatestDeployments(ctx, envID); err != nil {
			return nil, nil, err
		}
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if first := x.envs[envID]; first != nil {
		return first.doc, first.latest, nil // loaded at the same time: one document for all, which callers compare by its address
	}
	if rev := heads[envID]; rev != nil && x.inval[envID] <= start && x.clearSeq <= start {
		x.envs[envID] = e // unchanged since the load began; a missing env is not cached
	}
	return e.doc, e.latest, nil
}
