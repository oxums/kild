package iac

import (
	"encoding/json"
	"reflect"
	"strings"

	"github.com/lu2000luk/kild/core/domain"
)

// A function's runner writes a part of the function's resource when it is saved (core/functions, ApplyPlan):
// its tier, the image or the Dockerfile it is built with, and its port. A file says nothing about that part.

// aspectRunner is functions.Aspect, which this package cannot import.
const aspectRunner = "runner"

// planLabel is in every Dockerfile f/source writes (core/deploy, plannedStart).
const planLabel = "\nLABEL dev.kild.start-seconds="

func text(m map[string]any, k string) string { s, _ := m[k].(string); return s }

// RunnerBuilt reports whether how r is built is its runner's to say. It is not for what is no function, and for
// a function with an image, a repository or a Dockerfile of somebody's own, which is run like a service.
func RunnerBuilt(r *domain.Resource) bool {
	if r == nil || r.Kind != domain.KindFunction {
		return false
	}
	spec := specMap(r.Spec)
	fn, src, df := asMap(spec["function"]), asMap(spec["source"]), text(asMap(spec["config"]), "dockerfileInline")
	if text(src, "repo") != "" {
		return false
	}
	return text(fn, "tier") != "" ||
		(df == "" || strings.Contains(df, planLabel)) && (text(src, "image") == "" || text(src, "image") == text(fn, "image"))
}

// HasCode reports whether function r says what it runs.
func HasCode(r *domain.Resource) bool {
	fn := asMap(specMap(r.Spec)["function"])
	return fn["files"] != nil || fn["artifact"] != nil || fn["source"] != nil || text(fn, "image") != ""
}

// FunctionCode is what a runner's plan for r was made from.
func FunctionCode(r *domain.Resource) string {
	b, _ := json.Marshal([]any{specMap(r.Spec)["function"], r.Bindings[aspectRunner]})
	return string(b)
}

func copyKey(to, from map[string]any, k string) {
	if v, ok := from[k]; ok {
		to[k] = v
	} else {
		delete(to, k)
	}
}

// TakePlan gives r what a runner wrote into from, and from's function.
func TakePlan(r, from *domain.Resource) {
	spec, planned := specMap(r.Spec), specMap(from.Spec)
	if spec == nil {
		spec = map[string]any{}
	}
	copyKey(spec, planned, "function")
	copyKey(spec, planned, "source")
	cfg := asMap(spec["config"])
	if cfg == nil {
		cfg = map[string]any{}
	}
	copyKey(cfg, asMap(planned["config"]), "builder")
	copyKey(cfg, asMap(planned["config"]), "dockerfileInline")
	if _, set := cfg["sleepWhenIdle"]; !set && text(asMap(planned["function"]), "tier") == "process" {
		cfg["sleepWhenIdle"] = true // as when it is saved in Kild
	}
	if spec["config"] = cfg; len(cfg) == 0 {
		delete(spec, "config")
	}
	r.Spec, _ = json.Marshal(spec)
	if id := from.Bindings[aspectRunner]; id != "" {
		if r.Bindings == nil {
			r.Bindings = map[string]string{}
		}
		r.Bindings[aspectRunner] = id
	}
	if p, ok := from.Variables["PORT"]; ok {
		if _, said := r.Variables["PORT"]; !said {
			if r.Variables == nil {
				r.Variables = map[string]domain.Variable{}
			}
			r.Variables["PORT"] = p
		}
	}
}

// WithoutPlan is doc without what runners wrote, for a file. The tier stays, so an older server can apply it.
func WithoutPlan(doc *domain.Document) *domain.Document {
	if doc == nil {
		return nil
	}
	doc = doc.Clone()
	for _, r := range doc.Resources {
		spec := map[string]any(nil)
		if RunnerBuilt(r) {
			spec = specMap(r.Spec)
		}
		if text(asMap(spec["function"]), "tier") != "process" {
			continue
		}
		delete(spec, "source")
		if cfg := asMap(spec["config"]); cfg != nil {
			delete(cfg, "builder")
			delete(cfg, "dockerfileInline")
		}
		r.Spec, _ = json.Marshal(spec)
		if v, ok := r.Variables["PORT"]; ok && v.Value != "" {
			delete(r.Variables, "PORT")
		}
	}
	return doc
}

// keepPlan carries over what a function's runner wrote, so that only what the file changes is a change.
// The plan of a function whose code did change is made again before it is written (api, iacFunctions).
func keepPlan(live, doc *domain.Document) {
	for id, r := range doc.Resources {
		lr := live.Resources[id]
		if lr == nil {
			continue
		}
		dropTier(r, lr)
		if !RunnerBuilt(r) || !RunnerBuilt(lr) {
			continue
		}
		spec, was := specMap(r.Spec), asMap(specMap(lr.Spec)["function"])
		fn := asMap(spec["function"])
		if fn == nil || text(was, "tier") == "" {
			continue
		}
		fn["tier"] = was["tier"]
		if p, now := text(was, "preset"), text(fn, "preset"); now == "" && p != "" || now == "javascript" && (p == "node" || p == "") { // as the runner calls it
			copyKey(fn, was, "preset")
		}
		for _, k := range []string{"http", "limits", "permissions"} {
			if fn[k] == nil && isZero(was[k]) {
				copyKey(fn, was, k)
			}
		}
		from := *lr
		own := r.Bindings[aspectRunner]
		moves := own != "" && own != lr.Bindings[aspectRunner] || own == "" && doc.Bindings[aspectRunner] != live.Bindings[aspectRunner]
		if own != "" || doc.Bindings[aspectRunner] != live.Bindings[aspectRunner] { // it moves to another runner
			from.Bindings = nil
		}
		if moves || !reflect.DeepEqual(fn["port"], was["port"]) { // the runner says the new one
			from.Variables = nil
		}
		planned := specMap(lr.Spec)
		planned["function"] = fn
		from.Spec, _ = json.Marshal(planned)
		TakePlan(r, &from)
	}
}

// dropTier makes a function of a pulled file that got a Dockerfile or an image of its own one that is run like
// a service: the tier the file still has is from the runner that built it before. An older pull has the
// runner's Dockerfile in it, which is no choice of anybody.
func dropTier(r, live *domain.Resource) {
	if r.Kind != domain.KindFunction {
		return
	}
	spec, was := specMap(r.Spec), specMap(live.Spec)
	fn := asMap(spec["function"])
	if text(fn, "tier") == "" {
		return
	}
	df, img := text(asMap(spec["config"]), "dockerfileInline"), text(asMap(spec["source"]), "image")
	built := text(asMap(was["function"]), "tier") != ""
	own := df != "" && !strings.Contains(df, planLabel) && !(built && df == text(asMap(was["config"]), "dockerfileInline")) ||
		img != "" && img != text(fn, "image") && !(built && img == text(asMap(was["source"]), "image"))
	if own {
		delete(fn, "tier")
		r.Spec, _ = json.Marshal(spec)
	}
}

// isZero reports a value that says nothing: {"public": false}, {}.
func isZero(v any) bool {
	m, ok := v.(map[string]any)
	for _, x := range m {
		if x != nil && !reflect.ValueOf(x).IsZero() {
			return false
		}
	}
	return ok
}
