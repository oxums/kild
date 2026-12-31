package api

import (
	"encoding/json"
	"reflect"
	"strings"
	"sync"

	"github.com/lu2000luk/kild/core/domain"
)

// Change impact (D74): what applying a staged change needs before it takes
// effect. Each config setting declares it next to its definition, as the
// schema annotation "x-kild-impact" (absent: deploy); resource fields
// (name, icon, variables…) are classified in fieldImpact. A change's impact
// is the most of its fields; apply skips the runtime for "none", reruns the
// image already running for "restart" (no build) and deploys as before for
// "deploy". Staging a "none" change applies it at once (stageInstant).
//
// Classes follow how Kubernetes splits a Deployment's fields (pod template
// changes roll the pods with the same image; replicas/labels don't touch
// them), Fly.io's `fly machine update` (config only, no image build) and
// Railway, whose service name/icon edits apply without a deployment.

// Impact is none < restart < deploy.
type Impact string

const (
	ImpactNone    Impact = "none"    // no runtime effect: applies at once
	ImpactRestart Impact = "restart" // new processes with the running image, no build
	ImpactDeploy  Impact = "deploy"  // a new build or image
)

func (i Impact) rank() int {
	switch i {
	case ImpactNone:
		return 0
	case ImpactRestart:
		return 1
	}
	return 2
}

func maxImpact(a, b Impact) Impact {
	if a == "" || b.rank() > a.rank() {
		return b
	}
	return a
}

// configOutside are config keys no schema describes, by their impact.
var configOutside = map[string]Impact{
	"routerRules":  ImpactNone, // the router reads the head revision (core/router/edge)
	"errorPages":   ImpactNone,
	"buildingPage": ImpactNone,
	"tracing":      ImpactNone,
	"maxBodyBytes": ImpactNone, // the router's request body limit (core/router/edge/gate.go)
	"access":       ImpactNone, // the access policy, checked at the router (core/access, D199)
}

var schemaImpacts = sync.OnceValue(func() map[domain.ResourceKind]map[string]Impact {
	out := map[domain.ResourceKind]map[string]Impact{}
	for _, k := range []domain.ResourceKind{domain.KindService, domain.KindDatabase, domain.KindBucket, domain.KindVolume, domain.KindStatic, domain.KindQueue, domain.KindKV, domain.KindVM} {
		var s struct {
			Properties map[string]struct {
				Impact Impact `json:"x-kild-impact"`
			} `json:"properties"`
		}
		_ = json.Unmarshal(configSchemaFor(k), &s)
		m := map[string]Impact{}
		for name, p := range s.Properties {
			m[name] = p.Impact
		}
		out[k] = m
	}
	return out
})

// configImpact is a config key's declared impact (deploy when it has none).
func configImpact(k domain.ResourceKind, key string) Impact {
	if i := configOutside[key]; i != "" {
		return i
	}
	if k != domain.KindDatabase && k != domain.KindBucket && k != domain.KindVolume && k != domain.KindStatic && k != domain.KindQueue && k != domain.KindKV && k != domain.KindVM {
		k = domain.KindService // every other kind uses the service schema (configSchemaFor)
	}
	if i := schemaImpacts()[k][key]; i != "" {
		return i
	}
	return ImpactDeploy
}

// builds reports whether a resource is built here: build-time variables need a new build.
func builds(r *domain.Resource) bool {
	if r == nil {
		return false
	}
	sp := specOf(r)
	inline, _ := sp.Config["dockerfileInline"].(string)
	return sp.Source != nil && sp.Source.Repo != "" || inline != ""
}

// fieldImpact is the impact of one changed field of resource id between two
// documents. uiPath is the review path (uiPathOf): "name", "config.cpuLimit",
// "variables.PORT".
func fieldImpact(a, b *domain.Document, id, uiPath string) Impact {
	ra, rb := a.Resources[id], b.Resources[id]
	if ra == nil || rb == nil {
		return ImpactDeploy
	}
	head, rest, _ := strings.Cut(uiPath, ".")
	switch head {
	case "icon", "group", "dependsOn": // dependsOn: read when a deployment starts, from its snapshot
		return ImpactNone
	case "name":
		// The private hostname follows the name while it is automatic: then the network alias changes.
		if domain.EffectiveHostnames(a)[id] != domain.EffectiveHostnames(b)[id] {
			return ImpactRestart
		}
		return ImpactNone
	case "config":
		if rest == "domains" && viaOnly(ra, rb) {
			return ImpactNone
		}
		return configImpact(rb.Kind, rest)
	case "variables":
		va, inA := ra.Variables[rest]
		vb, inB := rb.Variables[rest]
		runOnly := (!inA || va.Scope == domain.VarRun) && (!inB || vb.Scope == domain.VarRun)
		if runOnly || !builds(rb) {
			return ImpactRestart
		}
		return ImpactDeploy // a build argument: a new build
	case "sharedVariables":
		if builds(rb) {
			return ImpactDeploy
		}
		return ImpactRestart
	case "hostname", "volumes", "files", "sharedFiles":
		return ImpactRestart
	}
	return ImpactDeploy // source, bindings and anything new
}

// viaOnly reports whether a service's domains differ only in which server its
// public ports open on: the routers read that from the head revision (core/deploy/via.go).
func viaOnly(a, b *domain.Resource) bool {
	without := func(r *domain.Resource) []any {
		list, _ := specOf(r).Config["domains"].([]any)
		for _, raw := range list {
			if m, _ := raw.(map[string]any); isPort(m) {
				delete(m, "via")
			}
		}
		return list
	}
	return reflect.DeepEqual(without(a), without(b))
}

// resourceImpact is the most any field of rd needs (deploy for adds and removes).
func resourceImpact(a, b *domain.Document, rd domain.ResourceDiff) Impact {
	if rd.Change != domain.ResourceChanged {
		return ImpactDeploy
	}
	out := ImpactNone
	for _, f := range varFields(rd.Fields, jsonValue(a.Resources[rd.ID]), jsonValue(b.Resources[rd.ID])) {
		ui, _ := uiPathOf(f.Path)
		if out = maxImpact(out, fieldImpact(a, b, rd.ID, ui)); out == ImpactDeploy {
			break
		}
	}
	return out
}
