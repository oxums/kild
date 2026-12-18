package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
)

// TestMoveGenerated (D126): generated domains not under the publisher's base
// keep their first label under it; ones already there, custom and tunnel
// domains stay.
func TestMoveGenerated(t *testing.T) {
	spec := `{"config":{"domains":[{"kind":"generated","host":"web-ab12.kild.localhost"},{"kind":"generated","host":"web-cd34.apps.example.com"},` +
		`{"kind":"custom","host":"shop.example.org"},{"kind":"tunnel","host":"t.example.net","exposure":"cf"}]}}`
	r := &domain.Resource{Name: "web", Spec: json.RawMessage(spec)}
	put, moves := moveGenerated(&domain.Environment{ID: "env_1"}, "res_1", r, deploy.Publisher{Via: "cf", Base: "apps.example.com"})
	if len(moves) != 1 || moves[0].From != "web-ab12.kild.localhost" || moves[0].To != "web-ab12.apps.example.com" || moves[0].ResourceName != "web" || put == nil {
		t.Fatalf("moves %+v", moves)
	}
	if s := string(put.Spec); !strings.Contains(s, `"host":"web-ab12.apps.example.com"`) || !strings.Contains(s, `"via":"cf"`) || !strings.Contains(s, "shop.example.org") {
		t.Errorf("staged spec %s", s)
	}
	if string(r.Spec) != spec {
		t.Errorf("the head resource must not change")
	}
	if put, moves := moveGenerated(&domain.Environment{ID: "env_1"}, "res_1", put, deploy.Publisher{Via: "cf", Base: "apps.example.com"}); put != nil || len(moves) != 0 {
		t.Errorf("moving twice: %+v", moves)
	}
}

func TestStepsToChecks(t *testing.T) {
	got := stepsToChecks(&componentv1.TestConfigResponse{Steps: []*componentv1.TestStep{
		{Id: "token", State: "ok", Name: "Token active"},
		{Name: "Zone visible", Ok: false, Message: "not found", Fix: "add it", Command: "x"},
		{Id: "certificate", State: "warn", Name: "Certificate"},
	}})
	if len(got) != 3 || got[0].State != "ok" || got[1].ID != "zone_visible" || got[1].State != "error" || got[1].Command != "x" || got[2].State != "warn" || !failed(got) {
		t.Errorf("checks %+v", got)
	}
	if err := checksProblem(got); err == nil || !strings.Contains(err.Error(), "add it") {
		t.Errorf("problem %v", err)
	}
}
