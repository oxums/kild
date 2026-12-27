package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/functions"
	"github.com/lu2000luk/kild/core/store"
)

type issueDep struct{ ID, State string }

type issueOut struct {
	ID, ServiceID, ServiceName, EnvironmentName, Type, Message, File, Status string
	Count                                                                    int64
	IgnoreLeft                                                               int64
	CanEdit                                                                  bool
	Assignee                                                                 *struct{ ID, Name string }
	FirstIn, LastIn, ResolvedIn, ReturnedIn                                  *issueDep
	Day                                                                      []int64
}

type issuePage struct {
	Items   []issueOut
	Next    string
	Enabled bool
	OffBy   string
	Counts  struct{ Open, Resolved, Ignored int64 }
}

// crashed is a project with a service that throws while it starts, and the one error of it.
type crashed struct {
	h          *harness
	owner      *client
	p          created
	base, res  string
	deployment string
}

// sealedNote is part of what a service with simulateCrash prints, and the value of a sealed variable of it.
const sealedNote = "in this service's settings"

func (h *harness) crashed() *crashed {
	h.t.Helper()
	h.set("issues.flush.interval", 200)
	h.set("issues.join.wait", 200)
	h.fakes()
	c := &crashed{h: h, owner: h.setupOwner()}
	c.p = c.owner.project("shop")
	c.base = "/v1/projects/" + c.p.Project.ID + "/issues"
	c.res, _ = c.owner.stageService(c.p.Environment.ID, "web")
	c.owner.ok("POST", "/v1/environments/"+c.p.Environment.ID+"/changeset/changes", map[string]any{"op": "update", "resourceId": c.res,
		"patch": map[string]any{"config": map[string]any{"simulateCrash": true}, "sealedVariables": map[string]any{"NOTE": sealedNote}}}, nil)
	c.owner.ok("POST", "/v1/environments/"+c.p.Environment.ID+"/changeset/apply", map[string]any{"deploy": true}, nil)
	c.deployment = c.owner.waitStatus(c.p.Environment.ID, c.res, func(s statusOut) bool { return s.State == "crashed" }).DeploymentID
	return c
}

func (c *crashed) wait(what, query string, ok func(issuePage) bool) issuePage {
	c.h.t.Helper()
	var pg issuePage
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		pg = issuePage{}
		if c.owner.ok("GET", c.base+query, nil, &pg); ok(pg) {
			return pg
		}
	}
	b, _ := json.Marshal(pg)
	c.h.t.Fatalf("%s: %s", what, b)
	return pg
}

func (c *crashed) one() issueOut {
	c.h.t.Helper()
	return c.wait("no error found", "", func(pg issuePage) bool { return len(pg.Items) == 1 }).Items[0]
}

func TestIssueRoutes(t *testing.T) {
	h := newHarness(t)
	c := h.crashed()
	i := c.one()
	if i.Type != "Error" || !strings.Contains(i.Message, "simulated crash") || i.File != "/app/server.js" || i.Count != 1 || i.ServiceName != "web" || !i.CanEdit || len(i.Day) != 24 || i.Day[23] != 1 {
		t.Fatalf("the error: %+v", i)
	}
	if i.FirstIn == nil || i.FirstIn.ID != c.deployment {
		t.Fatalf("the deployment that introduced it is not named: %+v", i.FirstIn)
	}
	path := c.base + "/" + i.ID

	var d struct {
		issueOut
		Trace struct {
			Exceptions []struct{ Frames []struct{ App bool } }
		}
		Latest      struct{ ID, Text, Stream string }
		Chart       struct{ Counts []int64 }
		Deployments []struct {
			ID    string
			Count int64
		}
	}
	c.owner.ok("GET", path, nil, &d)
	if len(d.Trace.Exceptions) != 1 || len(d.Trace.Exceptions[0].Frames) != 1 || !d.Trace.Exceptions[0].Frames[0].App || !strings.Contains(d.Latest.Text, "at start (") ||
		len(d.Chart.Counts) != 14*24 || len(d.Deployments) != 1 || d.Deployments[0].Count != 1 {
		t.Fatalf("its page: %+v", d)
	}
	var ev struct{ Items []struct{ ID, Text string } }
	if c.owner.ok("GET", path+"/events", nil, &ev); len(ev.Items) != 1 {
		t.Fatalf("occurrences: %+v", ev)
	}
	var brought struct {
		Items []issueOut
		Known int64
		Since time.Time
	}
	if c.owner.ok("GET", "/v1/deployments/"+c.deployment+"/issues", nil, &brought); len(brought.Items) != 1 || brought.Known != 0 || brought.Since.IsZero() {
		t.Fatalf("new in this deployment: %+v", brought)
	}

	// Resolve, deploy a version that still has it: it comes back, and says where.
	if c.owner.ok("PATCH", path, map[string]any{"status": "resolved"}, &i); i.Status != "resolved" || i.ResolvedIn == nil || i.ResolvedIn.ID != c.deployment {
		t.Fatalf("resolved: %+v", i)
	}
	if pg := c.wait("open ones", "", func(pg issuePage) bool { return true }); len(pg.Items) != 0 || pg.Counts.Resolved != 1 {
		t.Fatalf("a resolved error is listed as open: %+v", pg)
	}
	sock := c.owner.dial()
	if ack := sock.subscribe("project." + c.p.Project.ID + ".issues"); len(ack.Denied) != 0 {
		t.Fatalf("live updates: %+v", ack)
	}
	c.owner.ok("POST", "/v1/resources/"+c.res+"/redeploy", nil, nil)
	back := c.wait("it did not come back", "", func(pg issuePage) bool { return len(pg.Items) == 1 }).Items[0]
	if back.ID != i.ID || back.Count != 2 || back.ReturnedIn == nil || back.ReturnedIn.ID == c.deployment {
		t.Fatalf("back: %+v", back)
	}
	for told := false; !told; { // read fails after ten seconds
		for _, ev := range sock.read().GetBatch().GetEvents() {
			told = told || ev.Kind == "issues.changed" && ev.Id == c.p.Project.ID
		}
	}
	c.owner.ok("GET", "/v1/deployments/"+back.ReturnedIn.ID+"/issues", nil, &brought)
	if len(brought.Items) != 1 {
		t.Fatalf("a returned error is news of the deployment it came back in: %+v", brought)
	}

	// Ignore, and what does not fit together is refused with what to do.
	if c.owner.ok("PATCH", path, map[string]any{"status": "ignored", "ignoreCount": 5}, &i); i.Status != "ignored" || i.IgnoreLeft != 5 {
		t.Fatalf("ignored: %+v", i)
	}
	c.owner.fails(422, "needs_ignored", "PATCH", path, map[string]any{"status": "open", "ignoreCount": 5})
	c.owner.fails(422, "until_is_past", "PATCH", path, map[string]any{"status": "ignored", "ignoreUntil": "2020-01-01T00:00:00Z"})
	c.owner.fails(422, "not_its_deployment", "PATCH", path, map[string]any{"status": "resolved", "resolvedIn": "dep_nope"})
	c.owner.fails(422, "not_a_member", "PATCH", path, map[string]any{"assignee": "usr_nope"})
	c.owner.fails(422, "bad_cursor", "GET", c.base+"?status=all&after=x", nil)
	c.owner.fails(404, "issue_not_found", "GET", c.base+"/iss_nope", nil)
	c.owner.fails(409, "nothing_to_split", "POST", c.base+"/"+split(c, i.ID)+"/split", nil)

	// Several at once, and deleting asks first.
	var list []issueOut
	if c.owner.ok("POST", c.base+"/bulk", map[string]any{"ids": []string{i.ID}, "change": map[string]any{"status": "open", "assignee": "me"}}, &list); len(list) != 1 || list[0].Status != "open" || list[0].Assignee == nil {
		t.Fatalf("bulk: %+v", list)
	}
	c.owner.fails(404, "issue_not_found", "POST", c.base+"/bulk", map[string]any{"ids": []string{i.ID, "iss_nope"}, "change": map[string]any{"status": "resolved"}})
	c.owner.fails(http.StatusPreconditionRequired, "", "DELETE", path, nil)
	c.owner.ok("DELETE", path+"?confirm=true", nil, nil)
	c.owner.fails(404, "issue_not_found", "GET", path, nil)

	// The service goes, and what was found in it.
	c.owner.ok("POST", "/v1/resources/"+c.res+"/redeploy", nil, nil)
	c.one()
	c.owner.ok("POST", "/v1/environments/"+c.p.Environment.ID+"/changeset/changes", map[string]any{"op": "delete", "resourceId": c.res}, nil)
	c.owner.ok("POST", "/v1/environments/"+c.p.Environment.ID+"/changeset/apply", map[string]any{"deploy": true, "confirmDestructive": true}, nil)
	c.wait("errors of a deleted service stay", "?status=all", func(pg issuePage) bool { return len(pg.Items) == 0 })

	// Off for the workspace, on again for the project, off for it.
	for _, r := range []struct {
		scope, id string
		on        bool
	}{{"workspace", c.p.Project.WorkspaceID, false}, {"project", c.p.Project.ID, true}, {"project", c.p.Project.ID, false}} {
		c.owner.ok("PUT", "/v1/config/"+r.scope+"/issues.project?id="+r.id, map[string]any{"value": r.on}, nil)
		if pg := c.wait("list", "", func(issuePage) bool { return true }); pg.Enabled != r.on || (pg.OffBy == "issues.project") == r.on {
			t.Fatalf("%s %v: %+v", r.scope, r.on, pg)
		}
	}
}

// TestIssueFromLog: what the app printed is an error of it, without the values
// of its secrets; what Kild says about it is not.
func TestIssueFromLog(t *testing.T) {
	h := newHarness(t)
	c := h.crashed()
	i := c.one()
	for what, path := range map[string]string{
		"the error": c.base + "/" + i.ID, "its occurrences": c.base + "/" + i.ID + "/events", "the log": "/v1/resources/" + c.res + "/logs", "the deployment": "/v1/deployments/" + c.deployment,
	} {
		if _, got := c.owner.raw("GET", path, nil); bytes.Contains(got, []byte("settings)")) || !bytes.Contains(got, []byte("simulateCrash is on [REDACTED])")) {
			t.Errorf("%s has a sealed value, or not what was printed: %s", what, got)
		}
	}

	// The replica was deleted right after its crash, and what it printed is in the log, once. What Kild says about it quotes it.
	var said []logLine
	c.owner.ok("GET", "/v1/resources/"+c.res+"/logs?streams=stderr&q=simulated", nil, &said)
	if n := len(slices.DeleteFunc(slices.Clone(said), func(l logLine) bool { return !strings.HasPrefix(l.Text, "Error: simulated crash") })); n != 1 {
		t.Errorf("what it printed is there %d times: %+v", n, said)
	}

	h.api.PrintFunctionLog(c.res, c.deployment, functions.LogLine{Text: "RangeError: out of range", Level: "error"}, functions.LogLine{Text: "    at total (/app/cart.ts:7:3)", Level: "error"})
	h.api.PrintLog(c.res, c.deployment, "stderr", false, `The pre-deploy command exited with code 1. Last output: ERROR: relation "users" does not exist`)
	h.api.PrintLog(c.res, c.deployment, "stderr", true, `ERROR: relation "orders" does not exist`)
	var got []string
	for _, i := range c.wait("an error is missing", "", func(pg issuePage) bool { return len(pg.Items) >= 3 }).Items {
		got = append(got, i.Type+" "+i.Message+" "+i.File)
	}
	if all := strings.Join(got, "\n"); len(got) != 3 || strings.Contains(all, "users") || !strings.Contains(all, "orders") || !strings.Contains(all, "RangeError out of range /app/cart.ts") {
		t.Errorf("errors:\n%s", all)
	}
}

// TestLogMasking: masking goes on for a service that is gone, and follows its settings at once.
func TestLogMasking(t *testing.T) {
	h := newHarness(t)
	c := h.crashed()
	if got := h.api.RedactLine("res_gone", "password=hunter2hunter2"); got != "password=[REDACTED]" {
		t.Errorf("a service that is gone: %q", got)
	}
	if got := h.api.RedactLine(c.res, "order-42 "+sealedNote); got != "order-42 [REDACTED]" {
		t.Errorf("before: %q", got)
	}
	h.set("logs.share.redact.patterns", `order-\d+`)
	if got := h.api.RedactLine(c.res, "order-42 "+sealedNote); got != "[REDACTED] [REDACTED]" {
		t.Errorf("after: %q", got)
	}
}

// TestMaskingOfWhatRuns: a service's secrets are those of the deployment that
// runs, not only those its variables have now, and also what Kild fills in.
func TestMaskingOfWhatRuns(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	env := owner.project("shop").Environment.ID
	change := func(body map[string]any) { owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", body, nil) }
	apply := func(deploy bool) {
		owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": deploy}, nil)
	}
	res := deployedService(t, owner, env)
	var dep string
	running := func() string {
		dep = owner.waitStatus(env, res, func(s statusOut) bool { return s.State == "active" && s.DeploymentID != dep }).DeploymentID
		return dep
	}
	running()
	change(map[string]any{"op": "create", "input": map[string]any{"name": "Sessions", "kind": "kv", "config": map[string]any{"compat": map[string]any{"enabled": true}}}})
	give := func(key, token string) {
		change(map[string]any{"op": "update", "resourceId": res, "patch": map[string]any{
			"sealedVariables": map[string]any{"STRIPE": key}, "variables": map[string]any{"REGION": "eu", "APP_TOKEN": "${{ REGION }}-" + token, "CACHE": "${{ Sessions.REDIS_PASSWORD }}"}}})
	}
	give("first-key", "first-token")
	apply(true)
	first := running()
	var kv struct{ Values map[string]string }
	owner.ok("POST", "/v1/compat/"+resourcesOrDraft(owner, env)["Sessions"]+"/reveal", map[string]any{}, &kv)
	password := kv.Values["REDIS_PASSWORD"]
	if len(password) != 40 {
		t.Fatalf("no password: %v", kv.Values)
	}
	masked := func(when string, secrets ...string) {
		t.Helper()
		for _, v := range secrets {
			if got := h.api.RedactLine(res, "it said "+v+"!"); got != "it said [REDACTED]!" {
				t.Errorf("%s: %q", when, got)
			}
		}
	}
	masked("deployed", "first-key", "eu-first-token", password)
	give("second-key", "second-token")
	apply(false)
	masked("changed, and the old version still runs", "first-key", "eu-first-token", "second-key", password)
	owner.ok("POST", "/v1/resources/"+res+"/redeploy", nil, nil)
	running()
	owner.ok("POST", "/v1/deployments/"+first+"/rollback", nil, nil)
	running()
	masked("rolled back", "first-key", "eu-first-token", "second-key")
}

// TestResolvedInNext: an older version that is deployed again is not the next one, and the same one on another machine neither.
func TestResolvedInNext(t *testing.T) {
	h := newHarness(t)
	h.set("issues.flush.interval", 200)
	h.set("issues.join.wait", 200)
	c := &crashed{h: h, owner: h.setupOwner()}
	c.p = c.owner.project("shop")
	c.base = "/v1/projects/" + c.p.Project.ID + "/issues"
	c.res = deployedService(t, c.owner, c.p.Environment.ID)
	running := func() string {
		return c.owner.waitStatus(c.p.Environment.ID, c.res, func(s statusOut) bool { return s.State == "active" && s.DeploymentID != c.deployment }).DeploymentID
	}
	fails := func() string {
		c.deployment = running()
		h.api.PrintLog(c.res, c.deployment, "stderr", true, "ERROR: out of stock")
		return c.deployment
	}
	again := func(path string) string {
		c.owner.ok("POST", path, nil, nil)
		return fails()
	}
	first := running()
	c.deployment = first
	second := again("/v1/resources/" + c.res + "/redeploy")
	again("/v1/deployments/" + first + "/rollback")
	i := c.wait("not found", "", func(pg issuePage) bool { return len(pg.Items) == 1 && pg.Items[0].Count == 2 }).Items[0]
	c.owner.ok("PATCH", c.base+"/"+i.ID, map[string]any{"status": "resolved", "resolvedIn": "next"}, nil)
	again("/v1/deployments/" + second + "/rollback")
	if pg := c.wait("not counted", "?status=all", func(pg issuePage) bool { return len(pg.Items) == 1 && pg.Items[0].Count == 3 }); pg.Items[0].Status != "resolved" {
		t.Errorf("back with an older version: %+v", pg.Items[0])
	}
	if err := h.api.Move(context.Background(), c.deployment); err != nil {
		t.Fatal(err)
	}
	fails()
	if pg := c.wait("not counted", "?status=all", func(pg issuePage) bool { return len(pg.Items) == 1 && pg.Items[0].Count == 4 }); pg.Items[0].Status != "resolved" {
		t.Errorf("back with the same version on another machine: %+v", pg.Items[0])
	}
	again("/v1/resources/" + c.res + "/redeploy")
	c.wait("not back with the next version", "", func(pg issuePage) bool { return len(pg.Items) == 1 && pg.Items[0].Count == 5 })
}

// split tells an error's occurrences apart until nothing is left to tell them by.
func split(c *crashed, id string) string {
	for range 3 {
		if c.owner.do("POST", c.base+"/"+id+"/split", nil, nil).StatusCode != http.StatusOK {
			break
		}
	}
	return id
}

func (h *harness) member(owner *client, p created, email string, role domain.ProjectRole) (*client, string) {
	h.t.Helper()
	u := h.user(owner, email, "user")
	var me struct{ User struct{ ID string } }
	u.ok("GET", "/v1/session", nil, &me)
	if role != "" {
		if err := h.st.PutMembership(store.WithActor(context.Background(), "system"), &domain.Membership{Scope: domain.MemberOfProject, ScopeID: p.Project.ID, UserID: me.User.ID, Role: string(role)}); err != nil {
			h.t.Fatal(err)
		}
	}
	return u, me.User.ID
}

// TestIssueNeedsLogRight: whoever may not read an environment's logs does not
// see its errors, not by id either; and reading is not changing.
func TestIssueNeedsLogRight(t *testing.T) {
	h := newHarness(t)
	c := h.crashed()
	path := c.base + "/" + c.one().ID
	stranger, _ := h.member(c.owner, c.p, "sam@example.com", "")
	for _, u := range []string{c.base, path, path + "/events", "/v1/deployments/" + c.deployment + "/issues"} {
		stranger.fails(404, "", "GET", u, nil)
	}
	stranger.fails(404, "", "PATCH", path, map[string]any{"status": "resolved"})
	if ack := stranger.dial().subscribe("project." + c.p.Project.ID + ".issues"); len(ack.Denied) != 1 {
		t.Fatalf("a stranger's live updates: %+v", ack)
	}

	viewer, _ := h.member(c.owner, c.p, "vera@example.com", domain.ProjectViewer)
	var i issueOut
	if viewer.ok("GET", path, nil, &i); i.CanEdit {
		t.Fatal("a viewer is told they may change it")
	}
	for _, r := range [][2]string{{"PATCH", path}, {"POST", c.base + "/bulk"}, {"DELETE", path + "?confirm=true"}, {"POST", path + "/split"}, {"POST", path + "/merge"}} {
		var in any
		switch {
		case r[0] == "PATCH":
			in = map[string]any{"status": "resolved"}
		case strings.HasSuffix(r[1], "/bulk"):
			in = map[string]any{"ids": []string{i.ID}, "delete": true, "confirm": true}
		case strings.HasSuffix(r[1], "/merge"):
			in = map[string]any{"from": []string{i.ID}}
		}
		viewer.fails(403, "", r[0], r[1], in)
	}

	// A token for another environment of the same project.
	var other struct{ ID string }
	c.owner.ok("POST", "/v1/projects/"+c.p.Project.ID+"/environments", map[string]any{"name": "staging"}, &other)
	var tok apiTok
	c.owner.ok("POST", "/v1/me/tokens", map[string]any{"type": "prj", "name": "staging only", "environmentId": other.ID, "expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, &tok)
	limited := h.bearer(tok.Secret)
	limited.fails(404, "", "GET", path, nil)
	var pg issuePage
	if limited.ok("GET", c.base+"?status=all", nil, &pg); len(pg.Items) != 0 || pg.Counts.Open != 0 {
		t.Fatalf("a token for staging lists production's errors: %+v", pg)
	}
	limited.fails(404, "", "GET", c.base+"?environment="+url.QueryEscape(c.p.Environment.ID), nil)
}

// TestAssigneeRemoved: somebody who left the project is nobody's assignee.
func TestAssigneeRemoved(t *testing.T) {
	h := newHarness(t)
	c := h.crashed()
	path := c.base + "/" + c.one().ID
	_, id := h.member(c.owner, c.p, "eve@example.com", domain.ProjectEditor)
	var i issueOut
	if c.owner.ok("PATCH", path, map[string]any{"assignee": id}, &i); i.Assignee == nil || i.Assignee.ID != id {
		t.Fatalf("assigned: %+v", i)
	}
	c.owner.ok("DELETE", "/v1/projects/"+c.p.Project.ID+"/members/"+id+"?confirm=true", nil, nil)
	i = issueOut{}
	if c.owner.ok("GET", path, nil, &i); i.Assignee != nil {
		t.Fatalf("still assigned: %+v", i.Assignee)
	}
	c.owner.fails(422, "not_a_member", "PATCH", path, map[string]any{"assignee": id})
	if c.owner.ok("PATCH", path, map[string]any{"assignee": ""}, &i); i.Status != "open" {
		t.Fatalf("%+v", i)
	}
}
