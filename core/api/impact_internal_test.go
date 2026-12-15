package api

import (
	"encoding/json"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

// Every config setting of every kind declares its impact (D74).
func TestEveryConfigSettingHasAnImpact(t *testing.T) {
	for _, k := range []domain.ResourceKind{domain.KindService, domain.KindDatabase, domain.KindBucket, domain.KindVolume} {
		var s struct {
			Properties map[string]map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(configSchemaFor(k), &s); err != nil {
			t.Fatal(err)
		}
		for name, p := range s.Properties {
			switch p["x-kild-impact"] {
			case "none", "restart", "deploy":
			default:
				t.Errorf("%s.%s: x-kild-impact is %v, want none, restart or deploy", k, name, p["x-kild-impact"])
			}
		}
	}
}

func TestFieldImpact(t *testing.T) {
	res := func(name, host, src string, vars map[string]domain.Variable) *domain.Resource {
		return &domain.Resource{Kind: domain.KindService, Name: name, Hostname: host, Variables: vars, Spec: mustJSON(map[string]any{"source": map[string]string{"repo": src}})}
	}
	doc := func(r *domain.Resource) *domain.Document {
		return &domain.Document{Resources: map[string]*domain.Resource{"res_a": r}}
	}
	built := map[string]domain.Variable{"B": {Value: "1"}, "R": {Value: "1", Scope: domain.VarRun}}
	a := doc(res("Web", "", "acme/web", built))
	for _, c := range []struct {
		b    *domain.Document
		path string
		want Impact
	}{
		{doc(res("Web", "", "acme/web", built)), "icon", ImpactNone},
		{doc(res("WEB", "", "acme/web", built)), "name", ImpactNone},     // same hostname
		{doc(res("Shop", "", "acme/web", built)), "name", ImpactRestart}, // web.internal → shop.internal
		{doc(res("Web", "", "acme/web", built)), "config.cpuLimit", ImpactRestart},
		{doc(res("Web", "", "acme/web", built)), "config.routerRules", ImpactNone},
		{doc(res("Web", "", "acme/web", built)), "config.builder", ImpactDeploy},
		{doc(res("Web", "", "acme/web", built)), "config.noSuchKey", ImpactDeploy},
		{doc(res("Web", "", "acme/web", built)), "variables.R", ImpactRestart}, // run-time only
		{doc(res("Web", "", "acme/web", built)), "variables.B", ImpactDeploy},  // a build argument of a built service
		{doc(res("Web", "", "", built)), "variables.B", ImpactRestart},         // an image: nothing to build
		{doc(res("Web", "", "acme/web", built)), "source", ImpactDeploy},
	} {
		if got := fieldImpact(a, c.b, "res_a", c.path); got != c.want {
			t.Errorf("%s: %s, want %s", c.path, got, c.want)
		}
	}
	if got := maxImpact(maxImpact(ImpactNone, ImpactDeploy), ImpactRestart); got != ImpactDeploy {
		t.Errorf("max: %s", got)
	}
	if got := configImpact(domain.KindDatabase, "backups"); got != ImpactNone {
		t.Errorf("database backups: %s", got)
	}
}
