package container

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
)

// idAllocator hands out one 65536-ID host range per resource, persisted so a
// resource keeps its range across deployments (its volumes stay owned by it).
//
// shortcut: ranges are never released; with the default 4096 ranges that is
// thousands of resources per node. Upgrade to release-on-resource-delete when
// the deploy engine reports deletions.
type idAllocator struct {
	mu     sync.Mutex
	path   string
	base   uint32
	ranges uint32
	Keys   map[string]uint32 `json:"keys"` // key → range index
}

func loadIDs(path string, base, ranges uint32) (*idAllocator, error) {
	a := &idAllocator{path: path, base: base, ranges: max(ranges, 1), Keys: map[string]uint32{}}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(data, a); err != nil {
			return nil, fmt.Errorf("%s is damaged (%w); move it away to start over (workloads keep running, volumes are re-owned on their next start)", path, err)
		}
	}
	return a, nil
}

// get returns the host ID base for key, allocating the lowest free range.
func (a *idAllocator) get(key string) (uint32, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if i, ok := a.Keys[key]; ok {
		return a.base + i*idRangeSize, nil
	}
	used := make(map[uint32]bool, len(a.Keys))
	for _, i := range a.Keys {
		used[i] = true
	}
	for i := uint32(0); i < a.ranges; i++ {
		if used[i] {
			continue
		}
		if uint64(a.base)+uint64(i+1)*idRangeSize > 1<<32-1 {
			break
		}
		a.Keys[key] = i
		data, _ := json.Marshal(a)
		tmp := a.path + ".tmp"
		if err := os.WriteFile(tmp, data, 0o600); err != nil {
			return 0, err
		}
		if err := os.Rename(tmp, a.path); err != nil {
			return 0, err
		}
		return a.base + i*idRangeSize, nil
	}
	return 0, fmt.Errorf("all %d user-namespace ID ranges are taken. Raise idRanges in the c/container instance config, or turn userNamespaces off", a.ranges)
}

// shiftID maps an owner ID into the range at base: IDs of another workload's
// range (or plain container IDs below 65536) keep their offset.
func shiftID(id, base, idBase uint32) (uint32, bool) {
	switch {
	case id >= base && id < base+idRangeSize:
		return id, false
	case id >= idBase:
		return base + (id-idBase)%idRangeSize, true
	case id < idRangeSize:
		return base + id, true
	}
	return id, false // a host ID outside every range: leave it alone
}
