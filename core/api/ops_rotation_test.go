package api_test

import (
	"strings"
	"testing"
)

// The rotation API (D205): settings stage like any edit, a hook gets its
// signing secret once (never returned again), rotating and cancelling ask
// first, and a second run of one variable is refused.
func TestRotationAPI(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("vault")
	env := p.Environment.ID
	owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{
		"name": "Web", "kind": "service", "source": map[string]string{"image": "nginx:1"}}}, nil)
	web := resourcesOrDraft(owner, env)["Web"]
	owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", map[string]any{"op": "update", "resourceId": web,
		"patch": map[string]any{"variables": map[string]any{"GREETING": "hi"}, "sealedVariables": map[string]any{"API_KEY": "sk_live_1", "SESSION_SECRET": "s1"}}}, nil)
	owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": false}, nil)

	v := "/v1/environments/" + env + "/variables/"
	q := "?resource=" + web
	owner.fails(422, "invalid", "PUT", v+"GREETING/rotation"+q, map[string]any{"rotator": "random"})
	owner.fails(422, "invalid", "PUT", v+"API_KEY/rotation"+q, map[string]any{"rotator": "hook", "hook": "http://127.0.0.1:9/rotate"})
	owner.fails(422, "", "PUT", v+"API_KEY/rotation"+q, map[string]any{"rotator": "random", "length": 8})

	var staged struct{ ChangesetID, HookSecret string }
	owner.ok("PUT", v+"API_KEY/rotation"+q, map[string]any{"rotator": "hook", "hook": "https://vault.example.com/rotate", "everyDays": 90}, &staged)
	if staged.ChangesetID == "" || !strings.HasPrefix(staged.HookSecret, "whsec_") {
		t.Fatalf("staged %+v", staged)
	}
	var again struct{ HookSecret string }
	owner.ok("PUT", v+"API_KEY/rotation"+q, map[string]any{"rotator": "hook", "hook": "https://vault.example.com/rotate", "everyDays": 30}, &again)
	if again.HookSecret != "" {
		t.Fatal("the signing secret was shown twice")
	}
	owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": false}, nil)

	var secrets []struct {
		Owner, Name   string
		HookSecretSet bool `json:"hookSecretSet"`
		Rotation      *struct {
			Rotator    string
			EveryDays  int
			HookSecret string
		}
	}
	owner.ok("GET", "/v1/environments/"+env+"/secrets", nil, &secrets)
	if len(secrets) != 2 || secrets[0].Name != "API_KEY" || secrets[0].Rotation == nil || secrets[0].Rotation.EveryDays != 30 ||
		secrets[0].Rotation.HookSecret != "" || !secrets[0].HookSecretSet {
		t.Fatalf("secrets %+v", secrets)
	}

	var plan struct {
		Rotator    string
		Dependents []string
	}
	owner.ok("GET", v+"API_KEY/rotation/plan"+q, nil, &plan)
	if plan.Rotator != "hook" || len(plan.Dependents) != 1 || plan.Dependents[0] != web {
		t.Fatalf("plan %+v", plan)
	}

	// Rotating (random, so no hook leaves the test) asks first and runs once per variable.
	owner.fails(428, "confirmation_required", "POST", v+"SESSION_SECRET/rotate"+q, map[string]any{})
	var run struct{ ID, State, Step string }
	owner.ok("POST", v+"SESSION_SECRET/rotate"+q, map[string]any{"confirm": true}, &run)
	if run.ID == "" || run.Step != "create" {
		t.Fatalf("run %+v", run)
	}
	owner.fails(409, "rotation_running", "POST", v+"SESSION_SECRET/rotate"+q, map[string]any{"confirm": true})

	var history []struct{ ID string }
	owner.ok("GET", v+"SESSION_SECRET/rotations"+q, nil, &history)
	if len(history) != 1 || history[0].ID != run.ID {
		t.Fatalf("history %+v", history)
	}
	owner.fails(428, "confirmation_required", "POST", "/v1/rotations/"+run.ID+"/cancel", map[string]any{})
	var cancelled struct{ CancelAsked bool }
	owner.ok("POST", "/v1/rotations/"+run.ID+"/cancel", map[string]any{"confirm": true}, &cancelled)
	if !cancelled.CancelAsked {
		t.Fatal("cancel not recorded")
	}
	raw := owner.do("GET", "/v1/rotations/"+run.ID, nil, nil)
	if raw.StatusCode != 200 {
		t.Fatalf("get run: %d", raw.StatusCode)
	}
}
