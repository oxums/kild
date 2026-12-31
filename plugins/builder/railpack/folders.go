package railpack

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/plugins/builder/internal/bk"
)

const cachePrefix = "r" // of the names of Railpack's folders, below the build's own namespace

// more are folders Railpack has no cache for, though the tool keeps its downloads
// there: a cache, the step that fills it, and the variables that tool needs.
var more = []struct {
	language, tool, step, name, dir string
	vars                            map[string]string
}{
	{"elixir", "hex", "install", "hex-packages", "/root/.hex/packages", nil},
	{"ruby", "bundler", "install", "bundler-gems", "/root/.bundle/cache", map[string]string{"BUNDLE_GLOBAL_GEM_CACHE": "true", "BUNDLE_USER_CACHE": "/root/.bundle/cache"}},
}

// folderPlan lists the cache mounts of Railpack's plan, and adds those of more whose
// tool is on. The plan comes back when it changed, nil when not.
func folderPlan(raw []byte, language string, tools []string) ([]byte, []bk.CacheMount, error) {
	var plan map[string]json.RawMessage
	caches := map[string]struct {
		Directory string `json:"directory"`
		Type      string `json:"type,omitempty"`
	}{}
	var steps []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &plan); err != nil {
		return nil, nil, fmt.Errorf("the plan is not JSON: %w", err)
	}
	if err := part(plan["caches"], &caches); err != nil {
		return nil, nil, err
	}
	if err := part(plan["steps"], &steps); err != nil {
		return nil, nil, err
	}
	changed := false
	for _, m := range more {
		if _, there := caches[m.name]; m.language != language || there || !slices.Contains(tools, m.tool) {
			continue
		}
		for _, s := range steps {
			var name string
			var of []string
			vars := map[string]string{}
			if part(s["name"], &name) != nil || name != m.step || part(s["caches"], &of) != nil || part(s["variables"], &vars) != nil {
				continue
			}
			for k, v := range m.vars {
				if vars[k] == "" {
					vars[k] = v
				}
			}
			s["caches"], _ = json.Marshal(append(of, m.name))
			if len(vars) > 0 {
				s["variables"], _ = json.Marshal(vars)
			}
			c := caches[m.name]
			c.Directory, c.Type = m.dir, "shared"
			caches[m.name] = c
			changed = true
		}
	}
	var mounts []bk.CacheMount
	for name, c := range caches {
		if c.Directory != "" && !strings.ContainsAny(name+c.Directory, "\"\n\\ ,") {
			mounts = append(mounts, bk.CacheMount{ID: cachePrefix + "-" + name, Target: c.Directory})
		}
	}
	slices.SortFunc(mounts, func(a, b bk.CacheMount) int { return strings.Compare(a.ID, b.ID) })
	if !changed {
		return nil, mounts, nil
	}
	plan["caches"], _ = json.Marshal(caches)
	plan["steps"], _ = json.Marshal(steps)
	out, err := json.Marshal(plan)
	return out, mounts, err
}

func part(raw json.RawMessage, to any) error {
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, to); err != nil {
		return fmt.Errorf("the plan has another form than Railpack %s writes: %w", bk.RailpackVersion, err)
	}
	return nil
}
