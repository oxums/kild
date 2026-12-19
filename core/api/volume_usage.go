package api

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Volume usage (D84): what the volume driver measures,
// never a simulation. Views and the metrics producer read a per-environment
// cache and never wait on the driver: a stale cache starts one background
// refresh, and every refresh is sent live as
// "volumes.usage" on env.<id>. A volume with no data on disk yet shows as
// not deployed; one whose usage is not known yet as unknown ("Measuring…").

const (
	usageMeasured    = "measured"
	usageNotDeployed = "notDeployed"
	usageUnknown     = "unknown"
)

var (
	setVolUsageEvery = config.NewDuration("volumes.usage.interval", 30*time.Second,
		config.Desc("Volume usage refresh", "How often the volume driver is asked how much each volume uses, while someone looks at the environment. "+
			"The driver keeps its own cache too (v/dir: usageCacheSeconds), so a shorter interval than that shows nothing newer."),
		config.UnitOf("ms"), config.Range(1000, 86_400_000))
	setVolUsageTimeout = config.NewDuration("volumes.usage.timeout", 10*time.Second,
		config.Desc("Volume usage timeout", "How long one refresh may wait for the volume driver. Volumes it did not answer for in time keep their last known usage."),
		config.UnitOf("ms"), config.Range(100, 600_000), config.IsAdvanced())
)

type volUsage struct {
	used  int64
	state string
}

type envVolUsage struct {
	at   time.Time           // last refresh finished
	busy bool                // a refresh is running
	vols map[string]volUsage // replaced whole, never mutated: readers keep their snapshot
}

type volUsageCache struct {
	mu   sync.Mutex
	envs map[string]*envVolUsage
}

// volumeUsages is the environment's known volume usage, by volume id. It
// never blocks on the driver: when the cache is older than
// volumes.usage.interval it starts one background refresh and answers with
// what it has.
func (s *Server) volumeUsages(envID string) map[string]volUsage {
	c := &s.vols
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.envs == nil {
		c.envs = map[string]*envVolUsage{}
	}
	e := c.envs[envID]
	if e == nil {
		e = &envVolUsage{}
		c.envs[envID] = e
	}
	if !e.busy && time.Since(e.at) >= setVolUsageEvery.Get(s.cfg, config.Instance) && s.deploy != nil {
		e.busy = true
		go s.refreshVolumeUsage(envID)
	}
	return e.vols
}

// usedFn reads a volume's used bytes from the cache (0 when not measured).
func (s *Server) usedFn(envID string) func(string) int64 {
	vols := s.volumeUsages(envID)
	return func(id string) int64 { return vols[id].used }
}

// refreshVolumeUsage asks the driver and publishes what changed.
func (s *Server) refreshVolumeUsage(envID string) {
	ctx, cancel := context.WithTimeout(context.Background(), setVolUsageTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	var doc *domain.Document
	env, err := s.st.GetEnvironment(ctx, envID)
	if err == nil {
		doc, _, err = s.index.state(ctx, envID)
	}
	got := map[string]volUsage{}
	if err == nil {
		for id, u := range s.deploy.VolumeUsage(ctx, env, doc) {
			got[id] = measuredOrNot(u.Exists, u.UsedBytes)
		}
		s.volumeMetrics(env.ProjectID, envID, doc, got)
	}
	c := &s.vols
	c.mu.Lock()
	e := c.envs[envID]
	prev := e.vols
	next := prev
	if err == nil {
		next = mergeUsage(prev, got, doc)
	}
	e.vols, e.at, e.busy = next, time.Now(), false
	c.mu.Unlock()
	// Sent even when nothing changed: the first refresh races the view it was
	// started by, and a client that got the view after this event would
	// otherwise show "Measuring…" until a number changes. Clients skip no-ops.
	if len(next) == 0 && len(prev) == 0 {
		return
	}
	rows := make([]volumeUsageRow, 0, len(next))
	for id, u := range next {
		rows = append(rows, volumeUsageRow{ID: id, Usage: u.state, UsedBytes: u.used})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	s.bus.PublishEphemeral(store.NewEvent(ctx, domain.TopicEnv(envID), "volumes.usage", envID, rows))
}

// volumeUsageRow is one volume of the "volumes.usage" event (json, a list of every measured volume of the environment).
type volumeUsageRow struct {
	ID        string `json:"id"`
	Usage     string `json:"usage" enum:"measured,notDeployed,unknown"`
	UsedBytes int64  `json:"usedBytes"`
}

func measuredOrNot(exists bool, used uint64) volUsage {
	if !exists {
		return volUsage{state: usageNotDeployed}
	}
	return volUsage{used: int64(min(used, 1<<62)), state: usageMeasured} //nolint:gosec // capped
}

// mergeUsage is the cache after a refresh: what the driver answered, the last
// known usage of volumes it did not answer for, and nothing of volumes no
// longer in the document.
func mergeUsage(prev, got map[string]volUsage, doc *domain.Document) map[string]volUsage {
	next := make(map[string]volUsage, len(got))
	for id, r := range doc.Resources {
		if r == nil || r.Kind != domain.KindVolume {
			continue
		}
		if u, ok := got[id]; ok {
			next[id] = u
		} else if u, ok := prev[id]; ok {
			next[id] = u
		}
	}
	return next
}

// volumeUsageIn is a volume's usage for a view: the cache's, else a guess
// from the document: a volume not applied yet, or whose service never had a
// deployment, has no data on disk; anything else is being measured.
func volumeUsageIn(vols map[string]volUsage, applied *domain.Document, latest map[string]*domain.Deployment, shown *domain.Document, id string) volUsage {
	if u, ok := vols[id]; ok {
		return u
	}
	if applied == nil || applied.Resources[id] == nil {
		return volUsage{state: usageNotDeployed}
	}
	for rid, r := range shown.Resources {
		if r == nil {
			continue
		}
		for _, va := range r.Volumes {
			if va.Volume == id && latest[rid] != nil {
				return volUsage{state: usageUnknown}
			}
		}
	}
	return volUsage{state: usageNotDeployed}
}
