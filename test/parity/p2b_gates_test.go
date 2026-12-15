package parity

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// P2b deploy gates (OXU-644): deploy approvals on change requests, freeze
// windows with break glass, approving from GitHub (the dev instance's g/fake
// source), scheduled changes and service dependencies, through the public API.

type gatesView struct {
	Policy map[string]any
	Now    struct {
		Blocked bool
		Reason  string
	}
	Waiting []struct{ ID, Message string }
}

type deployRequest struct {
	ID            string
	State         string
	Kind          string
	DeploymentIDs []string
	Approvals     []struct{ UserID, Via string }
}

// gatesPut sets the environment's policy, confirming a weakening when asked.
func gatesPut(t *testing.T, p project, policy map[string]any) {
	t.Helper()
	p.c.ok(t, "PUT", p.envPath()+"/gates", policy, nil)
	t.Cleanup(func() { _ = p.c.call("PUT", p.envPath()+"/gates", map[string]any{"confirmWeaken": true}, nil) })
}

// waitingDeploy applies with deploy and returns the deployment of id, which must reach waiting.
func waitingDeploy(t *testing.T, p project, id, why string) string {
	t.Helper()
	out := p.apply(t, true, "parity gated deploy")
	dep := ""
	for _, d := range out.Deployments {
		if d.ResourceID == id {
			dep = d.ID
		}
	}
	if dep == "" {
		t.Fatalf("applying with deploy started no deployment of %s: %+v", id, out)
	}
	st := p.waitStatus(t, id, "waiting", func(s status) bool { return s.State == "waiting" })
	if !strings.Contains(strings.ToLower(st.Message), why) {
		t.Errorf("waiting message %q: want it to say %q", st.Message, why)
	}
	return dep
}

func openDeployRequest(t *testing.T, p project, dep string) deployRequest {
	t.Helper()
	var found deployRequest
	eventually(t, func() string { return "no open deploy request lists " + dep }, func() bool {
		var list []deployRequest
		p.c.ok(t, "GET", p.envPath()+"/change-requests?state=open", nil, &list)
		for _, r := range list {
			if r.Kind == "deploy" && slices.Contains(r.DeploymentIDs, dep) {
				found = r
				return true
			}
		}
		return false
	})
	return found
}

func TestGatesApprovals(t *testing.T) {
	c := item(t, "gates.approvals")
	p := newProject(t, c)
	web := p.service(t, "web", nil, nil)
	p.deployOne(t, web)

	c.fails(t, 422, "", "PUT", p.envPath()+"/gates", map[string]any{"approval": map[string]any{"enabled": true, "triggers": []string{"teleport"}}})
	gatesPut(t, p, map[string]any{"approval": map[string]any{"enabled": true, "required": 1}})

	p.setVars(t, web, map[string]string{"GATED": "1"})
	dep := waitingDeploy(t, p, web, "approv")
	r := openDeployRequest(t, p, dep)

	// Prevent self-review: the one who deployed cannot approve it, until the policy allows it.
	c.fails(t, 403, "own_request", "POST", "/v1/change-requests/"+r.ID+"/approve", map[string]any{})
	c.ok(t, "PUT", p.envPath()+"/gates", map[string]any{"approval": map[string]any{"enabled": true, "required": 1, "allowSelf": true}}, nil)
	c.ok(t, "POST", "/v1/change-requests/"+r.ID+"/approve", map[string]any{}, nil)
	p.waitActive(t, web)

	var got deployRequest
	c.ok(t, "GET", "/v1/change-requests/"+r.ID, nil, &got)
	if got.State != "approved" || len(got.Approvals) != 1 {
		t.Errorf("after approving: %+v, want approved with one approval", got)
	}

	// Turning approvals off lowers protection: it needs confirmWeaken.
	c.fails(t, 428, "confirmation_required", "PUT", p.envPath()+"/gates", map[string]any{})
	c.ok(t, "PUT", p.envPath()+"/gates", map[string]any{"confirmWeaken": true}, nil)
}

func TestGatesFreezeWindows(t *testing.T) {
	c := item(t, "gates.freeze-windows")
	p := newProject(t, c)
	web := p.service(t, "web", nil, nil)
	p.deployOne(t, web)

	now := time.Now().UTC()
	freeze := map[string]any{"name": "Parity freeze", "kind": "deny", "from": now.Add(-time.Minute), "until": now.Add(time.Hour), "timeZone": "UTC"}
	var pre struct {
		Now     struct{ Blocked bool }
		Windows []struct {
			OpenNow bool
			Error   string
		}
	}
	c.ok(t, "POST", "/v1/gates/windows/preview", map[string]any{"windows": []any{freeze, map[string]any{"name": "bad", "kind": "deny", "schedule": "not cron", "minutes": 10}}}, &pre)
	if !pre.Now.Blocked || len(pre.Windows) != 2 || !pre.Windows[0].OpenNow || pre.Windows[1].Error == "" {
		t.Fatalf("preview %+v: want blocked, the freeze open now and the bad cron explained", pre)
	}
	c.fails(t, 422, "", "PUT", p.envPath()+"/gates", map[string]any{"windows": []any{map[string]any{"name": "x", "kind": "deny", "schedule": "0 1 * * *"}}})
	gatesPut(t, p, map[string]any{"windows": []any{freeze}, "breakGlass": map[string]any{"roles": []string{"owner"}}})

	var v gatesView
	c.ok(t, "GET", p.envPath()+"/gates", nil, &v)
	if !v.Now.Blocked || !strings.Contains(v.Now.Reason, "Parity freeze") {
		t.Fatalf("gates now %+v: want blocked by Parity freeze", v.Now)
	}

	p.setVars(t, web, map[string]string{"FROZEN": "1"})
	dep := waitingDeploy(t, p, web, "parity freeze")

	// Break glass: confirmed, with a reason, audited.
	c.fails(t, 428, "confirmation_required", "POST", "/v1/deployments/"+dep+"/break-glass", map[string]any{"reason": "hotfix for the outage"})
	c.fails(t, 422, "reason_required", "POST", "/v1/deployments/"+dep+"/break-glass", map[string]any{"reason": "x", "confirm": true})
	c.ok(t, "POST", "/v1/deployments/"+dep+"/break-glass", map[string]any{"reason": "hotfix for the outage", "confirm": true}, nil)
	p.waitActive(t, web)

	// Removing a freeze needs confirmWeaken.
	c.fails(t, 428, "confirmation_required", "PUT", p.envPath()+"/gates", map[string]any{"breakGlass": map[string]any{"roles": []string{"owner"}}})
}

func TestGatesGitHubApproval(t *testing.T) {
	c := item(t, "gates.github-approval")
	p := newProject(t, c)
	web := p.service(t, "web", nil, nil)
	p.deployOne(t, web)
	c.ok(t, "PUT", "/v1/config/project/gates.github.write_access_enough?id="+p.ID, map[string]any{"value": true, "confirm": true}, nil)
	gatesPut(t, p, map[string]any{"approval": map[string]any{"enabled": true}})

	p.setVars(t, web, map[string]string{"FROM_GITHUB": "1"})
	dep := waitingDeploy(t, p, web, "approv")
	r := openDeployRequest(t, p, dep)

	// No write access: the click does not count.
	envsHook(t, c, "approval", map[string]any{"externalId": r.ID, "approve": true, "author": "octo-reader", "senderId": "901", "canWrite": false})
	time.Sleep(2 * time.Second)
	var got deployRequest
	c.ok(t, "GET", "/v1/change-requests/"+r.ID, nil, &got)
	if got.State != "open" || len(got.Approvals) != 0 {
		t.Fatalf("a click without write access counted: %+v", got)
	}

	// Write access (enough here): approved from GitHub, the deploy starts.
	envsHook(t, c, "approval", map[string]any{"externalId": r.ID, "approve": true, "author": "octo-writer", "senderId": "902", "canWrite": true})
	p.waitActive(t, web)
	c.ok(t, "GET", "/v1/change-requests/"+r.ID, nil, &got)
	if got.State != "approved" || len(got.Approvals) != 1 || got.Approvals[0].Via != "github" {
		t.Errorf("after the GitHub approval: %+v, want approved via github", got)
	}
}

// TestGatesGitHubPermission: an App made before approve-from-GitHub lacks
// checks: write. The source reports it, Kild names the step left (the App's
// owner adds it, then installations accept it) with the pages that do it, the
// gates view and the doctor say so, and an installation accepting it (a
// webhook) updates the state at once. g/fake plays GitHub here.
func TestGatesGitHubPermission(t *testing.T) {
	c := item(t, "gates.github-permission")
	p := newProject(t, c)
	type access struct {
		InstanceID, Pending, Help, AppSettingsURL string
		Ready, AppGranted                         bool
		Installations                             []struct {
			Account, SettingsURL string
			Granted              bool
		}
	}
	setAccess := func(app, inst bool) {
		envsHook(t, c, "access", map[string]any{"appGranted": app, "installationGranted": inst})
	}
	t.Cleanup(func() { setAccess(true, true) })
	state := func(refresh bool) access {
		var list []access
		path := "/v1/sources/access"
		if refresh {
			path += "?refresh=true"
		}
		c.ok(t, "GET", path, nil, &list)
		for _, a := range list {
			if len(a.Installations) > 0 {
				return a
			}
		}
		t.Fatalf("no source reports approval-check access: %v", list)
		return access{}
	}
	waitFor := func(what string, ok func(access) bool) access {
		var a access
		eventually(t, func() string { return what + ": " + toJSON(a) }, func() bool { a = state(false); return ok(a) })
		return a
	}

	// Step 1 missing: the webhook alone updates the cached state (no refresh).
	setAccess(false, false)
	a := waitFor("the App's missing permission never showed", func(a access) bool { return a.Pending == "app" })
	if a.Ready || a.AppGranted || a.AppSettingsURL == "" || !strings.Contains(a.Help, "Read and write") || !strings.Contains(a.Help, a.AppSettingsURL) {
		t.Errorf("step 1 left: %+v; want the permissions page and what to set there", a)
	}

	// The gates sheet shows it once approve-from-GitHub is on for the project.
	c.ok(t, "PUT", "/v1/config/project/gates.github.approvals?id="+p.ID, map[string]any{"value": true, "confirm": true}, nil)
	var g struct {
		GitHub struct {
			Approvals bool
			Access    []access
		}
	}
	c.ok(t, "GET", p.envPath()+"/gates", nil, &g)
	if !g.GitHub.Approvals || !slices.ContainsFunc(g.GitHub.Access, func(x access) bool { return x.Pending == "app" }) {
		t.Errorf("gates view with approvals on: %+v, want the missing permission", g.GitHub)
	}

	// The doctor reports it (component checks).
	var rep struct {
		Checks []struct{ ID, Status, Fix string }
	}
	c.ok(t, "GET", "/v1/admin/doctor?group=components", nil, &rep)
	if !slices.ContainsFunc(rep.Checks, func(x struct{ ID, Status, Fix string }) bool {
		return strings.HasSuffix(x.ID, ".approval_checks") && x.Status == "warn" && strings.Contains(x.Fix, "kild sources --check")
	}) {
		t.Errorf("doctor: no approval_checks warning in %v", rep.Checks)
	}

	// Step 1 done, step 2 left: each installation names where to accept.
	setAccess(true, false)
	a = waitFor("step 2 never showed", func(a access) bool { return a.Pending == "installations" })
	if !a.AppGranted || a.Installations[0].Granted || a.Installations[0].SettingsURL == "" || !strings.Contains(a.Help, a.Installations[0].SettingsURL) {
		t.Errorf("step 2 left: %+v", a)
	}

	// Accepted (installation webhook): ready, and Check again agrees.
	setAccess(true, true)
	waitFor("accepting never made it ready", func(a access) bool { return a.Ready })
	if a = state(true); !a.Ready || a.Pending != "" || a.Help != "" {
		t.Errorf("after Check again: %+v, want ready", a)
	}
}

func TestGatesScheduledChanges(t *testing.T) {
	c := item(t, "gates.scheduled-changes")
	p := newProject(t, c)
	web := p.service(t, "web", nil, map[string]string{"WHEN": "now"})
	p.deployOne(t, web)
	head := headRevision(t, c, p.Env)

	type sched struct {
		ID, State, Note string
		Revision        int64
	}
	sp := p.envPath() + "/schedules"
	c.fails(t, 422, "nothing_staged", "POST", sp, map[string]any{"applyAt": time.Now().Add(time.Hour), "deploy": true})
	p.setVars(t, web, map[string]string{"WHEN": "later"})
	c.fails(t, 422, "in_the_past", "POST", sp, map[string]any{"applyAt": time.Now().Add(-time.Hour), "deploy": true})

	// One to cancel.
	var s sched
	c.ok(t, "POST", sp, map[string]any{"applyAt": time.Now().Add(time.Hour), "timeZone": "Europe/Rome", "deploy": true}, &s)
	c.ok(t, "DELETE", "/v1/schedules/"+s.ID, nil, nil)

	// One that runs: the draft applies and deploys at the time.
	c.ok(t, "POST", sp, map[string]any{"applyAt": time.Now().Add(3 * time.Second), "deploy": true, "message": "parity scheduled"}, &s)
	eventually(t, func() string { return "the scheduled change never applied: " + toJSON(s) }, func() bool {
		var list []sched
		c.ok(t, "GET", sp, nil, &list)
		for _, x := range list {
			if x.ID == s.ID {
				s = x
			}
		}
		return s.State == "applied" || s.State == "failed"
	})
	if s.State != "applied" || s.Revision <= head {
		t.Fatalf("schedule %+v: want applied as a revision after %d", s, head)
	}
	p.waitActive(t, web)
	if vars, _ := p.resolved(t, web); vars["WHEN"].Value != "later" {
		t.Errorf("after the scheduled apply WHEN is %q, want later", vars["WHEN"].Value)
	}
}

func TestGatesServiceDependencies(t *testing.T) {
	c := item(t, "gates.service-dependencies")
	p := newProject(t, c)
	db := p.service(t, "db", nil, nil)
	web := p.service(t, "web", nil, nil)

	// Staged with the two new services; the cycle and self checks read the draft.
	p.update(t, web, map[string]any{"dependsOn": []any{map[string]any{"service": db, "condition": "healthy"}}})
	c.fails(t, 409, "dependency_cycle", "POST", p.envPath()+"/changeset/changes",
		map[string]any{"op": "update", "resourceId": db, "patch": map[string]any{"dependsOn": []any{map[string]any{"service": web}}}})
	c.fails(t, 422, "bad_dependency", "POST", p.envPath()+"/changeset/changes",
		map[string]any{"op": "update", "resourceId": db, "patch": map[string]any{"dependsOn": []any{map[string]any{"service": db}}}})
	// Deploying both: web waits for db, then both run.
	p.apply(t, true, "web after db")

	var order struct{ Start, Stop [][]string }
	c.ok(t, "GET", p.envPath()+"/start-order", nil, &order)
	at := func(waves [][]string, id string) int {
		for i, w := range waves {
			if slices.Contains(w, id) {
				return i
			}
		}
		return -1
	}
	if at(order.Start, db) < 0 || at(order.Start, db) >= at(order.Start, web) || at(order.Stop, web) >= at(order.Stop, db) {
		t.Fatalf("start order %v / stop order %v: want db before web, and web stopped first", order.Start, order.Stop)
	}
	p.waitActive(t, db)
	p.waitActive(t, web)
	var v struct {
		Resources []struct {
			ID        string
			DependsOn []struct{ Service, Condition string }
		}
	}
	c.ok(t, "GET", p.envPath()+"/view", nil, &v)
	for _, r := range v.Resources {
		if r.ID == web && (len(r.DependsOn) != 1 || r.DependsOn[0].Service != db) {
			t.Errorf("web's dependsOn in the view is %+v", r.DependsOn)
		}
	}
}
