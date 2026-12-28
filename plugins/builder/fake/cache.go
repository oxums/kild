package fake

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// layerCache pretends to be BuildKit's cache: each step of a build leaves a
// layer that stands on the one before.
type layerCache struct {
	mu     sync.Mutex
	layers []*builderv1.CacheLayer
}

func (c *layerCache) built(owner, buildID string, steps []*builderv1.Step) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now().UnixMilli()
	parent, chain := "", ""
	for _, s := range steps {
		l := &builderv1.CacheLayer{Type: "regular", Description: "mount / from exec /bin/sh -c " + strings.TrimPrefix(s.Name, "RUN ")}
		switch {
		case strings.HasPrefix(s.Name, "FROM "):
			l.Description = "pulled from docker.io/library/" + s.Name[5:]
		case strings.HasPrefix(s.Name, "COPY "):
			l.Description = "[stage-0 1/1] " + s.Name
			chain += owner // everybody's files differ
		case !strings.HasPrefix(s.Name, "RUN "):
			continue
		}
		chain += "\n" + s.Name
		l.Id = fmt.Sprintf("fake%016x", hash(chain))
		if i := slices.IndexFunc(c.layers, func(o *builderv1.CacheLayer) bool { return o.Id == l.Id }); i >= 0 {
			l = c.layers[i]
		} else {
			l.CreatedMs, l.SizeBytes = now, int64(hash(chain)%(900<<20)) //nolint:gosec // below 900 MB
			if parent != "" {
				l.Parents = []string{parent}
			}
			c.layers = append(c.layers, l)
		}
		l.LastUsedMs, l.Uses = now, l.Uses+1
		l.UsedBy = slices.DeleteFunc(l.UsedBy, func(u *builderv1.CacheUse) bool { return u.Owner == owner })
		if owner != "" {
			l.UsedBy = slices.Insert(l.UsedBy, 0, &builderv1.CacheUse{Owner: owner, BuildId: buildID, AtMs: now})
		}
		parent = l.Id
	}
}

func (b *builder) ReadCaches(_ context.Context, _ *connect.Request[builderv1.ReadCachesRequest], stream *connect.ServerStream[builderv1.ReadCachesResponse]) error {
	b.cache.mu.Lock()
	defer b.cache.mu.Unlock()
	if err := stream.Send(&builderv1.ReadCachesResponse{Part: &builderv1.ReadCachesResponse_Info{Info: &builderv1.CacheInfo{Id: "main", Running: true, ReadMs: time.Now().UnixMilli(), LimitBytes: 10 << 30}}}); err != nil {
		return err
	}
	return stream.Send(&builderv1.ReadCachesResponse{Part: &builderv1.ReadCachesResponse_Layers{Layers: &builderv1.CacheLayers{Layers: b.cache.layers}}})
}

func (b *builder) PruneCache(_ context.Context, req *connect.Request[builderv1.PruneCacheRequest]) (*connect.Response[builderv1.PruneCacheResponse], error) {
	b.cache.mu.Lock()
	defer b.cache.mu.Unlock()
	res := &builderv1.PruneCacheResponse{}
	for _, id := range req.Msg.Ids {
		i := slices.IndexFunc(b.cache.layers, func(l *builderv1.CacheLayer) bool { return l.Id == id })
		if i < 0 || slices.ContainsFunc(b.cache.layers, func(l *builderv1.CacheLayer) bool { return slices.Contains(l.Parents, id) }) {
			continue
		}
		res.Deleted, res.FreedBytes = append(res.Deleted, id), res.FreedBytes+b.cache.layers[i].SizeBytes
		b.cache.layers = slices.Delete(b.cache.layers, i, i+1)
	}
	return connect.NewResponse(res), nil
}
