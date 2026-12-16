package deploy

import "context"

// namedBuilders maps a service's builder setting to the builder component it
// asks for, when that is not the bound default (b/gh has its own path).
var namedBuilders = map[string]string{"nixpacks": "b/nixpacks"}

// namedBuilder picks an enabled instance of the component the builder setting
// names (the default instance first), unless the resource binds a builder
// itself. Without one running it keeps id, and the build log says why.
func (e *Engine) namedBuilder(ctx context.Context, snap *Snapshot, id, setting string) string {
	want := namedBuilders[setting]
	if want == "" || snap.Resource != nil && snap.Resource.Bindings[aspects[KindBuilder]] != "" {
		return id
	}
	list, err := e.comps.Instances(ctx, KindBuilder)
	if err != nil {
		return id
	}
	pick := ""
	for _, ci := range list {
		if ci.Component == want && ci.Enabled && (pick == "" || ci.IsDefault) {
			pick = ci.ID
		}
	}
	if pick == "" {
		e.log.Warn("the service asks for a builder that is not running; using the default builder", "builder", want)
		return id
	}
	return pick
}
