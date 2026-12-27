package api

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

// Staging a suggestion never puts it live: only what needs no restart is
// applied at once (envs.changes.instant_apply), and nothing a suggestion may
// touch is such a setting.
func TestFixFieldsAreNeverInstant(t *testing.T) {
	kinds := []domain.ResourceKind{domain.KindService, domain.KindDatabase}
	for _, f := range fixFields {
		if !slices.ContainsFunc(kinds, func(k domain.ResourceKind) bool { return fixSchema(k)[f] != nil }) {
			t.Errorf("%s is in no settings form: is it spelled right?", f)
		}
		for _, k := range kinds {
			if configImpact(k, f) == ImpactNone {
				t.Errorf("staging %s of a %s would apply it at once", f, k)
			}
		}
	}
	doc := func(image, value string) *domain.Document {
		return &domain.Document{Resources: map[string]*domain.Resource{"r": {Kind: domain.KindService, Name: "web",
			Spec: json.RawMessage(`{"source":{"image":"` + image + `"}}`), Variables: map[string]domain.Variable{"A": {Value: value}}}}}
	}
	for _, path := range []string{"source.image", "variables.A"} {
		if i := fieldImpact(doc("nginx:1", "1"), doc("nginx:2", "2"), "r", path); i == ImpactNone {
			t.Errorf("staging %s would apply it at once", path)
		}
	}
	// What decides who runs what, and who reaches it, is no field of a suggestion.
	for _, never := range []string{"preDeployCommand", "domains", "runAsUser", "dockerfileInline", "egressMode", "access", "routerRules", "placement", "superuserSetup"} {
		if slices.Contains(fixFields, never) {
			t.Errorf("a suggestion may set %s", never)
		}
	}
}

func TestFixSchemaSaysWhatTheFormSays(t *testing.T) {
	m := fixSchema(domain.KindService)["memoryLimit"].(map[string]any)
	if d := m["description"].(string); !strings.Contains(d, "Memory limit.") || !strings.Contains(d, "In bytes.") || !strings.Contains(d, "Default: 1073741824.") || m["minimum"] == nil {
		t.Errorf("memoryLimit: %v", m)
	}
	r := fixSchema(domain.KindService)["restartPolicy"].(map[string]any)
	if e := r["enum"].([]any); len(e) != 4 || e[3] != nil {
		t.Errorf("restartPolicy: %v", r)
	}
}

// A variable that is sealed, or looks like a secret, is a mask to the model.
func TestFixVars(t *testing.T) {
	got := fixVars(&domain.Resource{Variables: map[string]domain.Variable{"PORT": {Value: "8080"}, "API_TOKEN": {Value: "abc"}, "SEALED": {Sealed: true}}})
	if got["PORT"] != "8080" || got["API_TOKEN"] != "(a secret, not shown)" || got["SEALED"] != "(a secret, not shown)" {
		t.Errorf("got %v", got)
	}
}

func TestMiddle(t *testing.T) {
	long := strings.Repeat("a line of the output\n", 1000)
	got := middle("first\n"+long+"last", 400)
	if len(got) > 430 || !strings.HasPrefix(got, "first\n") || !strings.HasSuffix(got, "last") || !strings.Contains(got, "(cut)") {
		t.Errorf("%d bytes: %s", len(got), got)
	}
	if middle("short", 400) != "short" {
		t.Error("a short one is not cut")
	}
}
