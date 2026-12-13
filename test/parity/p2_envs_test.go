package parity

import (
	"crypto/rand"
	"fmt"
	"strings"
	"testing"
	"time"
)

// P2 environments (OXU-640): duplicate, sync, protection, PR environments,
// fork approval, watch paths, root directory and wait for CI, through the
// public API with the dev instance's g/fake source provider.

// envsHook sends a g/fake webhook (unsigned: dev's fake has no secret).
func envsHook(t *testing.T, c *client, event string, body map[string]any) {
	t.Helper()
	code, _, b, err := c.raw("POST", "/webhooks/fake", body, "x-kild-event: "+event, "x-kild-delivery: parity-"+rand.Text())
	if err != nil || code != 202 {
		t.Fatalf("POST /webhooks/fake (%s): %d %s %v", event, code, b, err)
	}
}

// envsSetting overrides an instance setting for this test only.
func envsSetting(t *testing.T, c *client, key string, value any) {
	t.Helper()
	c.ok(t, "PUT", "/v1/config/instance/"+key, map[string]any{"value": value}, nil)
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/config/instance/"+key, nil, nil) })
}

// envsQuiet turns source polling off: g/fake's polled heads move on their
// own, which would deploy followed branches behind the test's back.
func envsQuiet(t *testing.T, c *client) { envsSetting(t, c, "build.poll.enabled", false) }

type pushDeployment struct {
	ID, State, Title, CommitSha, Branch, Message string
}

func pushDeployments(t *testing.T, c *client, id string) []pushDeployment {
	t.Helper()
	var out []pushDeployment
	c.ok(t, "GET", "/v1/resources/"+id+"/deployments", nil, &out)
	return out
}

func deployedCommit(t *testing.T, c *client, id, commit string) bool {
	t.Helper()
	for _, d := range pushDeployments(t, c, id) {
		if d.CommitSha == commit {
			return true
		}
	}
	return false
}

// repoService stages a service following acme/<repo> on branch.
func repoService(t *testing.T, p project, name, repo, branch string, config map[string]any) string {
	t.Helper()
	return p.create(t, map[string]any{"name": name, "kind": "service", "source": map[string]string{"repo": "acme/" + repo, "branch": branch}, "config": config})
}

func sha(prefix byte, n int64, last byte) string {
	return fmt.Sprintf("%c%038x%c", prefix, n, last)
}

func push(t *testing.T, c *client, repo, branch, before, commit, message string) {
	t.Helper()
	envsHook(t, c, "push", map[string]any{"repository": "acme/" + repo, "ref": "refs/heads/" + branch, "commit": commit, "before": before,
		"author": "grace", "message": message})
}

func uniqueBranch(label string) string {
	return fmt.Sprintf("parity-%s-%d-%d", label, time.Now().UnixNano()%1_000_000, seq.Add(1))
}

func byName(v envView) map[string]resourceView {
	out := map[string]resourceView{}
	for _, r := range v.Resources {
		out[r.Name] = r
	}
	return out
}

func headRevision(t *testing.T, c *client, envID string) int64 {
	t.Helper()
	var e struct{ HeadRevision int64 }
	c.ok(t, "GET", "/v1/environments/"+envID, nil, &e)
	return e.HeadRevision
}

// ---- duplicate ----

func TestEnvsDuplicate(t *testing.T) {
	c := item(t, "envs.duplicate")
	p := newProject(t, c)
	host := fmt.Sprintf("dup-%d.kild.localhost", seq.Add(1))
	web := p.live(t, "web", map[string]any{"domains": []any{map[string]any{"kind": "generated", "host": host, "port": 8080}}}, map[string]string{"MODE": "prod"})
	p.update(t, web, map[string]any{"sealedVariables": map[string]string{"SIGNING_KEY": "s3cr3t"}})
	p.apply(t, false, "base")

	var dup struct {
		Environment struct{ ID, Name string }
		Changeset   *changeset
		Notes       []struct{ Kind, Key, Resource, Detail string }
	}
	c.ok(t, "POST", p.envPath()+"/duplicate", map[string]any{"name": "staging"}, &dup)
	if dup.Environment.Name != "staging" || dup.Environment.ID == "" || dup.Environment.ID == p.Env {
		t.Fatalf("duplicate answered environment %+v", dup.Environment)
	}
	staging := project{ID: p.ID, Env: dup.Environment.ID, c: c}
	notes := map[string]bool{}
	for _, n := range dup.Notes {
		notes[n.Kind] = true
		if n.Detail == "" {
			t.Errorf("note %+v explains nothing", n)
		}
	}
	if !notes["sealed_variable"] || !notes["domain_renamed"] {
		t.Errorf("notes %+v: want sealed_variable (SIGNING_KEY is not copied) and domain_renamed (%s)", dup.Notes, host)
	}

	// The copy arrives staged: the draft creates web, nothing is applied yet.
	var cs changeset
	c.ok(t, "GET", staging.envPath()+"/changeset", nil, &cs)
	creates := 0
	for _, ch := range cs.Changes {
		if ch.Op == "create" && strings.Contains(ch.Summary, "web") {
			creates++
		}
	}
	if creates != 1 {
		t.Fatalf("staged changes %+v: want one create of web", cs.Changes)
	}
	before := headRevision(t, c, staging.Env)
	staging.apply(t, false, "take the copy")
	if after := headRevision(t, c, staging.Env); after <= before {
		t.Fatalf("applying the duplicate's draft did not add a revision (%d to %d): the copy was not staged", before, after)
	}
	copied := byName(staging.view(t))["web"]
	if copied.ID == "" || copied.ID == web {
		t.Fatalf("staging's web: %+v (want a new resource id)", copied)
	}
	got, _ := staging.resolved(t, copied.ID)
	if got["MODE"].Value != "prod" {
		t.Errorf("the copy's MODE is %q, want prod", got["MODE"].Value)
	}
	if _, ok := got["SIGNING_KEY"]; ok {
		t.Error("a sealed value was copied into the duplicate")
	}
	if strings.Contains(toJSON(copied.Config["domains"]), `"`+host+`"`) {
		t.Errorf("the copy kept production's generated domain %s: %s", host, toJSON(copied.Config["domains"]))
	}

	// Production is untouched; mode apply skips the review.
	if n := len(p.view(t).Resources); n != 1 {
		t.Fatalf("production has %d resources after duplicating", n)
	}
	var applied struct {
		Environment struct{ ID string }
		Revision    int64
	}
	c.ok(t, "POST", p.envPath()+"/duplicate", map[string]any{"name": "qa", "mode": "apply"}, &applied)
	qa := project{ID: p.ID, Env: applied.Environment.ID, c: c}
	if applied.Revision == 0 || byName(qa.view(t))["web"].ID == "" {
		t.Fatalf("mode apply: revision %d, resources %+v", applied.Revision, qa.view(t).Resources)
	}
	c.fails(t, 409, "", "POST", p.envPath()+"/duplicate", map[string]any{"name": "qa"})
}

// ---- sync ----

func TestEnvsSync(t *testing.T) {
	c := item(t, "envs.sync")
	p := newProject(t, c)
	web := p.live(t, "web", nil, map[string]string{"MODE": "v1"})
	p.apply(t, false, "v1")
	var dup struct{ Environment struct{ ID string } }
	c.ok(t, "POST", p.envPath()+"/duplicate", map[string]any{"name": "staging", "mode": "apply"}, &dup)
	staging := project{ID: p.ID, Env: dup.Environment.ID, c: c}
	stagingWeb := byName(staging.view(t))["web"].ID

	// Production moves on: web changes, a worker appears.
	p.setVars(t, web, map[string]string{"MODE": "v2"})
	p.service(t, "worker", nil, nil)
	p.apply(t, false, "v2")

	var prev struct {
		Diff struct {
			Resources []struct{ ID, Name, Change string }
		}
		Removes []string
	}
	c.ok(t, "GET", staging.envPath()+"/sync?from="+p.Env, nil, &prev)
	changes := map[string]string{}
	ids := map[string]string{}
	for _, r := range prev.Diff.Resources {
		changes[r.Name], ids[r.Name] = r.Change, r.ID
	}
	if changes["web"] != "changed" || changes["worker"] != "added" || len(prev.Removes) != 0 {
		t.Fatalf("comparing production with staging: %+v (want web changed, worker added, nothing removed)", prev)
	}

	// Stage only the worker.
	head := headRevision(t, c, staging.Env)
	var cs changeset
	c.ok(t, "POST", staging.envPath()+"/sync", map[string]any{"from": p.Env, "resources": []string{ids["worker"]}}, &cs)
	for _, ch := range cs.Changes {
		if ch.ResourceID == stagingWeb || strings.Contains(ch.Summary, "MODE") {
			t.Fatalf("syncing only the worker staged a change to web: %+v", ch)
		}
	}
	if len(cs.Changes) == 0 {
		t.Fatal("syncing the worker staged nothing")
	}
	if h := headRevision(t, c, staging.Env); h != head {
		t.Fatalf("sync applied by itself: staging's head revision moved %d to %d before apply", head, h)
	}
	staging.apply(t, false, "take the worker")
	names := byName(staging.view(t))
	if names["worker"].ID == "" {
		t.Fatalf("after applying the sync staging has %v", names)
	}
	if got, _ := staging.resolved(t, stagingWeb); got["MODE"].Value != "v1" {
		t.Fatalf("web was not chosen but its MODE became %q", got["MODE"].Value)
	}

	// Everything else (web) now.
	c.ok(t, "POST", staging.envPath()+"/sync", map[string]any{"from": p.Env}, nil)
	staging.apply(t, false, "the rest")
	if got, _ := staging.resolved(t, stagingWeb); got["MODE"].Value != "v2" {
		t.Fatalf("after a full sync staging's MODE is %q, want v2", got["MODE"].Value)
	}
	if code, _, _, _ := c.raw("POST", staging.envPath()+"/sync", map[string]any{"from": p.Env}); code != 204 && code != 200 {
		t.Fatalf("syncing identical environments answered %d, want 204 (nothing to sync)", code)
	}
}

// ---- protected environments ----

func TestEnvsProtected(t *testing.T) {
	c := item(t, "envs.protected")
	p := newProject(t, c)
	web := p.service(t, "web", nil, nil)
	p.deployOne(t, web)
	ed := newTeamsUser(t, c, "protected-editor")
	c.ok(t, "PUT", "/v1/projects/"+p.ID+"/members/"+ed.ID, map[string]string{"role": "editor"}, nil)
	stage := map[string]any{"op": "update", "resourceId": web, "patch": map[string]any{"variables": map[string]string{"N": "1"}}}
	ed.c.ok(t, "POST", p.envPath()+"/changeset/changes", stage, nil) // unprotected: an editor edits
	ed.c.ok(t, "DELETE", p.envPath()+"/changeset", nil, nil)

	// Protected, naming nobody: only owners change, deploy or open a shell.
	denied(t, ed.c, "an editor protecting the environment", "PATCH", p.envPath(), map[string]any{"protected": true})
	var env struct {
		Protected  bool
		Protection struct{ Roles, Users []string }
	}
	c.ok(t, "PATCH", p.envPath(), map[string]any{"protected": true, "protection": map[string]any{"roles": []string{}, "users": []string{}}}, &env)
	if !env.Protected {
		t.Fatalf("PATCH protected=true answered %+v", env)
	}
	ed.c.ok(t, "GET", p.envPath()+"/view", nil, nil) // still readable
	denied(t, ed.c, "an editor staging in a protected environment", "POST", p.envPath()+"/changeset/changes", stage)
	denied(t, ed.c, "an editor redeploying in a protected environment", "POST", "/v1/resources/"+web+"/redeploy", nil)
	if msg := accessShellRefused(t, ed.c, web); msg == "" {
		t.Fatal("an editor opened a shell in a protected environment")
	}
	c.ok(t, "POST", p.envPath()+"/changeset/changes", stage, nil) // the owner still can
	c.ok(t, "DELETE", p.envPath()+"/changeset", nil, nil)

	// Naming the editor role lets editors in again.
	c.ok(t, "PATCH", p.envPath(), map[string]any{"protection": map[string]any{"roles": []string{"editor"}}}, nil)
	ed.c.ok(t, "POST", p.envPath()+"/changeset/changes", stage, nil)
	ed.c.ok(t, "POST", p.envPath()+"/changeset/apply", map[string]any{"deploy": false, "message": "allowed by role"}, nil)

	// Require approval: the editor's draft becomes a change request an owner approves.
	c.ok(t, "PATCH", p.envPath(), map[string]any{"protection": map[string]any{"roles": []string{"editor"}, "requireApproval": true}}, nil)
	ed.c.ok(t, "POST", p.envPath()+"/changeset/changes", map[string]any{"op": "update", "resourceId": web,
		"patch": map[string]any{"variables": map[string]string{"N": "2"}}}, nil)
	ed.c.fails(t, 409, "approval_required", "POST", p.envPath()+"/changeset/apply", map[string]any{"deploy": false, "message": "sneak"})
	var cr struct{ ID, State string }
	ed.c.ok(t, "POST", p.envPath()+"/change-requests", map[string]any{"message": "bump N"}, &cr)
	if cr.State != "open" {
		t.Fatalf("change request %+v", cr)
	}
	denied(t, ed.c, "the author approving their own change request", "POST", "/v1/change-requests/"+cr.ID+"/approve", map[string]any{})
	var open []struct {
		ID        string
		CanDecide bool
	}
	c.ok(t, "GET", p.envPath()+"/change-requests?state=open", nil, &open)
	if len(open) != 1 || open[0].ID != cr.ID || !open[0].CanDecide {
		t.Fatalf("the owner's open change requests: %+v", open)
	}
	c.ok(t, "POST", "/v1/change-requests/"+cr.ID+"/approve", map[string]any{}, nil)
	if got, _ := p.resolved(t, web); got["N"].Value != "2" {
		t.Fatalf("after approval N is %q, want 2", got["N"].Value)
	}
}

// ---- PR environments ----

type previewItem struct {
	EnvironmentID, Name, State, HeadSha, ApprovedSha string
	Number                                           int
	Fork                                             bool
	URLs                                             []struct{ ResourceID, Name, URL string }
}

func previews(t *testing.T, c *client, projectID string) []previewItem {
	t.Helper()
	var out struct{ Previews []previewItem }
	c.ok(t, "GET", "/v1/projects/"+projectID+"/previews", nil, &out)
	return out.Previews
}

func waitPreviews(t *testing.T, c *client, projectID, what string, ok func([]previewItem) bool) []previewItem {
	t.Helper()
	var last []previewItem
	eventually(t, func() string { return fmt.Sprintf("%s; previews: %+v", what, last) }, func() bool {
		last = previews(t, c, projectID)
		return ok(last)
	})
	return last
}

func previewProject(t *testing.T, c *client, repo string) (project, string) {
	t.Helper()
	envsQuiet(t, c)
	envsSetting(t, c, "previews.teardown.grace", 0)
	envsSetting(t, c, "previews.comment.debounce", 0)
	p := newProject(t, c)
	host := fmt.Sprintf("%s-%d.kild.localhost", repo, seq.Add(1))
	web := repoService(t, p, "Web", repo, "main", map[string]any{"domains": []any{map[string]any{"kind": "generated", "host": host, "port": 8080}}})
	p.setVars(t, web, map[string]string{"MODE": "base", "API_TOKEN": "tok-123"})
	p.update(t, web, map[string]any{"sealedVariables": map[string]string{"SECRET_SAUCE": "s3cr3t"}})
	p.service(t, "Cache", nil, nil)
	p.apply(t, false, "base")
	c.ok(t, "PUT", "/v1/config/project/previews.enabled?id="+p.ID, map[string]any{"value": true}, nil)
	return p, host
}

func prHook(number int, action, commit string, fork bool, repo string) map[string]any {
	return map[string]any{"repository": "acme/" + repo, "ref": "feature/parity", "commit": commit, "author": "grace", "message": "Parity change",
		"pr": map[string]any{"number": number, "action": action, "fromFork": fork}}
}

func TestEnvsPrEnvironments(t *testing.T) {
	c := item(t, "envs.pr-environments")
	p, host := previewProject(t, c, "worker")
	n := 3000 + int(seq.Add(1))
	envsHook(t, c, "pull_request", prHook(n, "opened", sha('c', int64(n), '7'), false, "worker"))
	pv := waitPreviews(t, c, p.ID, "a PR environment for the opened pull request", func(l []previewItem) bool { return len(l) == 1 })[0]
	if pv.Name != fmt.Sprintf("pr-%d", n) || pv.Number != n || pv.Fork || pv.State != "active" {
		t.Fatalf("preview %+v", pv)
	}
	label, zone, _ := strings.Cut(host, ".")
	want := fmt.Sprintf("https://%s-pr-%d.%s", label, n, zone)
	if len(pv.URLs) != 1 || pv.URLs[0].URL != want {
		t.Fatalf("the PR environment's URLs %+v, want its own %s", pv.URLs, want)
	}
	prev := project{ID: p.ID, Env: pv.EnvironmentID, c: c}
	res := byName(prev.view(t))
	base := byName(p.view(t))
	if res["Web"].ID == "" || res["Web"].ID == base["Web"].ID || res["Cache"].ID == "" {
		t.Fatalf("PR environment resources %v (base %v): want its own copies", res, base)
	}
	eventually(t, func() string { return "the PR environment's services never went live" }, func() bool {
		w, ch := pushDeployments(t, c, res["Web"].ID), pushDeployments(t, c, res["Cache"].ID)
		return len(w) > 0 && w[0].State == "active" && len(ch) > 0 && ch[0].State == "active"
	})
	if d := pushDeployments(t, c, res["Web"].ID)[0]; d.CommitSha != pv.HeadSha {
		t.Fatalf("the PR environment deployed %q, want the PR's head %q", d.CommitSha, pv.HeadSha)
	}
	if len(pushDeployments(t, c, base["Web"].ID)) != 0 {
		t.Fatal("the pull request deployed the base environment")
	}

	// A new push to the PR moves it; merging removes it.
	envsHook(t, c, "pull_request", prHook(n, "synchronize", sha('c', int64(n), '8'), false, "worker"))
	waitPreviews(t, c, p.ID, "the PR environment to follow the new head", func(l []previewItem) bool { return len(l) == 1 && strings.HasSuffix(l[0].HeadSha, "8") })
	envsHook(t, c, "pull_request", prHook(n, "closed", "", false, "worker"))
	waitPreviews(t, c, p.ID, "the PR environment to be removed on merge", func(l []previewItem) bool { return len(l) == 0 })
	eventually(t, func() string { return "the merged PR's environment still exists" }, func() bool {
		code, _, _, _ := c.raw("GET", "/v1/environments/"+pv.EnvironmentID, nil)
		return code == 404
	})
}

func TestEnvsForkPrApproval(t *testing.T) {
	c := item(t, "envs.fork-pr-approval")
	p, _ := previewProject(t, c, "api")
	n := 4000 + int(seq.Add(1))
	head := sha('f', int64(n), '7')
	envsHook(t, c, "pull_request", prHook(n, "opened", head, true, "api"))
	pv := waitPreviews(t, c, p.ID, "a fork PR environment", func(l []previewItem) bool { return len(l) == 1 })[0]
	if !pv.Fork || pv.State != "awaiting_approval" {
		t.Fatalf("fork preview %+v: want awaiting_approval", pv)
	}
	prev := project{ID: p.ID, Env: pv.EnvironmentID, c: c}
	res := byName(prev.view(t))
	time.Sleep(time.Second)
	if len(pushDeployments(t, c, res["Web"].ID)) != 0 || len(pushDeployments(t, c, res["Cache"].ID)) != 0 {
		t.Fatal("a fork PR environment deployed before anyone approved it")
	}
	// No secrets: sealed values and secret-looking plain ones stay behind.
	got, _ := prev.resolved(t, res["Web"].ID)
	if got["MODE"].Value != "base" {
		t.Errorf("the fork preview lost the plain MODE variable: %+v", got["MODE"])
	}
	for _, k := range []string{"SECRET_SAUCE", "API_TOKEN"} {
		if v, ok := got[k]; ok && v.Value != "" {
			t.Errorf("the fork preview received %s (%+v): fork PRs get no secrets", k, v)
		}
	}

	// Approval builds without cache (needs a bc/none instance).
	var comps []struct{ ID, Component string }
	c.ok(t, "GET", "/v1/components", nil, &comps)
	hasNone := false
	for _, ci := range comps {
		hasNone = hasNone || ci.Component == "bc/none"
	}
	if !hasNone {
		c.ok(t, "POST", "/v1/components", map[string]any{"component": "bc/none", "name": "No cache"}, nil)
	}
	c.fails(t, 409, "stale_commit", "POST", prev.envPath()+"/preview/approve", map[string]any{"commit": "deadbeef"})
	c.ok(t, "POST", prev.envPath()+"/preview/approve", map[string]any{"commit": head}, nil)
	eventually(t, func() string { return "the approved fork PR environment never deployed" }, func() bool {
		d := pushDeployments(t, c, res["Web"].ID)
		return len(d) > 0 && d[0].CommitSha == head && d[0].State == "active"
	})
	got, _ = prev.resolved(t, res["Web"].ID)
	if v, ok := got["SECRET_SAUCE"]; ok && v.Value != "" {
		t.Error("approving the fork preview gave it the base's sealed SECRET_SAUCE")
	}

	// Every new push to the fork needs a new approval.
	envsHook(t, c, "pull_request", prHook(n, "synchronize", sha('f', int64(n), '8'), true, "api"))
	waitPreviews(t, c, p.ID, "a new approval to be needed after a fork push", func(l []previewItem) bool {
		return len(l) == 1 && l[0].State == "awaiting_approval" && l[0].ApprovedSha == head
	})
	plain := newTeamsUser(t, c, "fork-viewer")
	c.ok(t, "PUT", "/v1/projects/"+p.ID+"/members/"+plain.ID, map[string]string{"role": "viewer"}, nil)
	denied(t, plain.c, "a viewer approving a fork PR", "POST", prev.envPath()+"/preview/approve", map[string]any{})
	c.fails(t, 428, "confirmation_required", "DELETE", prev.envPath()+"/preview", nil)
	c.ok(t, "DELETE", prev.envPath()+"/preview?confirm="+pv.Name, nil, nil)
	waitPreviews(t, c, p.ID, "the fork preview to be removed", func(l []previewItem) bool { return len(l) == 0 })
}

// ---- push triggers: watch paths, root directory, wait for CI ----

func TestEnvsWatchPaths(t *testing.T) {
	c := item(t, "envs.watch-paths")
	envsQuiet(t, c)
	p := newProject(t, c)
	br := uniqueBranch("watch")
	never := repoService(t, p, "never", "docs", br, map[string]any{"watchPaths": []string{"nothing-here/**"}})
	all := repoService(t, p, "all", "docs", br, map[string]any{"watchPaths": []string{"**"}})
	none := repoService(t, p, "unfiltered", "docs", br, nil)
	p.apply(t, false, "follow "+br)
	if wp := byName(p.view(t))["never"].Config["watchPaths"]; toJSON(wp) != `["nothing-here/**"]` {
		t.Fatalf("watchPaths config reads back as %s", toJSON(wp))
	}

	commit := sha('a', seq.Add(1), '9')
	push(t, c, "docs", br, sha('b', 1, '1'), commit, "Touch some files")
	eventually(t, func() string { return "the push never deployed the services whose watch paths match (** and none)" }, func() bool {
		return deployedCommit(t, c, all, commit) && deployedCommit(t, c, none, commit)
	})
	// One event decides every target in turn: the non-matching one has been decided by now.
	time.Sleep(500 * time.Millisecond)
	if d := pushDeployments(t, c, never); len(d) != 0 {
		t.Fatalf("a push that changed no file under nothing-here/** deployed: %+v", d)
	}
	// Pushes to other branches deploy nothing.
	other := sha('a', seq.Add(1), '9')
	push(t, c, "docs", br+"-other", sha('b', 2, '1'), other, "Elsewhere")
	time.Sleep(time.Second)
	if deployedCommit(t, c, all, other) {
		t.Fatal("a push to another branch deployed a service that follows " + br)
	}
}

func TestEnvsRootDirectory(t *testing.T) {
	c := item(t, "envs.root-directory")
	envsQuiet(t, c)
	p := newProject(t, c)
	br := uniqueBranch("root")
	monorepo := repoService(t, p, "elsewhere", "docs", br, map[string]any{"rootDirectory": "/services/none"})
	watched := repoService(t, p, "watched", "docs", br, map[string]any{"rootDirectory": "/services/none", "watchPaths": []string{"**"}})
	ctl := repoService(t, p, "whole-repo", "docs", br, nil)
	p.apply(t, false, "follow "+br)
	if rd := byName(p.view(t))["elsewhere"].Config["rootDirectory"]; rd != "/services/none" {
		t.Fatalf("rootDirectory reads back as %v", rd)
	}

	commit := sha('d', seq.Add(1), '9')
	push(t, c, "docs", br, sha('e', 1, '1'), commit, "Change outside services/none")
	eventually(t, func() string { return "the push never deployed the whole-repo service and the one with watch paths" }, func() bool {
		return deployedCommit(t, c, ctl, commit) && deployedCommit(t, c, watched, commit)
	})
	time.Sleep(500 * time.Millisecond)
	if d := pushDeployments(t, c, monorepo); len(d) != 0 {
		t.Fatalf("a service rooted at /services/none deployed for a push that changed nothing there: %+v", d)
	}
	// With build.trigger.root_directory_filter off, every push to the branch deploys it.
	c.ok(t, "PUT", "/v1/config/project/build.trigger.root_directory_filter?id="+p.ID, map[string]any{"value": false}, nil)
	next := sha('d', seq.Add(1), '9')
	push(t, c, "docs", br, commit, next, "Another change")
	eventually(t, func() string { return "with the root directory filter off the rooted service never deployed" }, func() bool {
		return deployedCommit(t, c, monorepo, next)
	})
}

func TestEnvsWaitForCi(t *testing.T) {
	c := item(t, "envs.wait-for-ci")
	envsQuiet(t, c)
	envsSetting(t, c, "build.ci.poll_interval", 1000)
	p := newProject(t, c)
	green, red := uniqueBranch("ci-green"), uniqueBranch("ci-red")
	waits := repoService(t, p, "waits", "web", green, map[string]any{"waitForCi": true})
	eager := repoService(t, p, "eager", "web", green, nil)
	failing := repoService(t, p, "failing", "web", red, map[string]any{"waitForCi": true})
	p.apply(t, false, "follow "+green+" and "+red)

	// g/fake: CI stays pending for ciSeconds, then commits ending in 0-3 fail and the rest pass.
	bad := sha('9', seq.Add(1), '1')
	good := sha('9', seq.Add(1), '9')
	push(t, c, "web", red, sha('8', 1, '7'), bad, "Breaks the tests")
	push(t, c, "web", green, sha('8', 2, '7'), good, "Passes the tests")
	eventually(t, func() string { return "the service without wait for CI never deployed the push" }, func() bool { return deployedCommit(t, c, eager, good) })
	if deployedCommit(t, c, waits, good) {
		t.Fatal("a service with wait for CI deployed while CI was still pending")
	}
	eventually(t, func() string { return "the push never deployed after its CI passed" }, func() bool { return deployedCommit(t, c, waits, good) })
	time.Sleep(3 * time.Second) // both commits' CI finished together; the red one has been decided
	if d := pushDeployments(t, c, failing); len(d) != 0 {
		t.Fatalf("a push whose CI failed was deployed: %+v", d)
	}
}
