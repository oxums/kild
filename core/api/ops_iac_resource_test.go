package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/envs"
	"github.com/lu2000luk/kild/core/store"
	cfake "github.com/lu2000luk/kild/plugins/container/fake"
	vfake "github.com/lu2000luk/kild/plugins/volume/fake"
)

type iacMap = map[string]any

type oneState struct {
	Key, ID  string
	Resource struct {
		Kind      string
		Variables map[string]any
		Volumes   []iacMap
		Bindings  iacMap
		Spec      struct {
			Source, Config iacMap
		}
	}
	Managed *struct{ By string }
}

type oneResult struct {
	Change      string
	Fields      []struct{ Path string }
	State       *oneState
	Revision    int64
	Deployments []iacMap
	Missing     []struct{ Kind, Name string }
	Approval    *struct{ Who, URL string }
	Loses       string
	Warnings    []string
}

type envState struct {
	Revision        int64
	Resources       []oneState
	SharedVariables iacMap
	ProjectFile     string
}

func image(ref string) iacMap { return iacMap{"source": iacMap{"image": ref}} }

func webRes(more iacMap) iacMap {
	r := iacMap{"kind": "service", "spec": image("nginx:1")}
	for k, v := range more {
		r[k] = v
	}
	return iacMap{"resource": r}
}

type oneEnv struct {
	*client
	env string
}

func (o oneEnv) at(key string) string { return "/v1/environments/" + o.env + "/iac/resources/" + key }

func (o oneEnv) put(key string, body iacMap, hdr ...string) (out oneResult) {
	o.h.t.Helper()
	o.ok("PUT", o.at(key), body, &out, hdr...)
	return out
}

func (o oneEnv) patch(key string, body iacMap) (out oneResult) {
	o.h.t.Helper()
	o.ok("PATCH", o.at(key), body, &out)
	return out
}

func (o oneEnv) state() (out envState) {
	o.h.t.Helper()
	o.ok("GET", "/v1/environments/"+o.env+"/iac/resources", nil, &out)
	return out
}

func (o oneEnv) editor(p created) oneEnv {
	o.h.t.Helper()
	dev := o.h.user(o.client, "dev@example.com", "user")
	var u struct{ User struct{ ID string } }
	dev.ok("GET", "/v1/session", nil, &u)
	if err := o.h.st.PutMembership(store.WithActor(context.Background(), "system"), &domain.Membership{Scope: domain.MemberOfProject, ScopeID: p.Project.ID,
		UserID: u.User.ID, Role: string(domain.ProjectEditor)}); err != nil {
		o.h.t.Fatal(err)
	}
	return oneEnv{dev, o.env}
}

func (o oneEnv) protect() {
	o.h.t.Helper()
	o.ok("PATCH", "/v1/environments/"+o.env, iacMap{"protected": true, "protection": iacMap{"roles": []string{"editor"}, "requireApproval": true}}, nil)
}

func (o oneEnv) token(scopes ...string) oneEnv {
	o.h.t.Helper()
	var tok struct{ Secret string }
	o.ok("POST", "/v1/me/tokens", iacMap{"type": "pat", "name": strings.Join(scopes, "-"), "scopes": scopes, "expiresAt": inAnHour()}, &tok)
	return oneEnv{o.h.bearer(tok.Secret), o.env}
}

func inAnHour() string { return time.Now().Add(time.Hour).UTC().Format(time.RFC3339) }

func oneHarness(t *testing.T) (oneEnv, created) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("shop")
	return oneEnv{owner, p.Environment.ID}, p
}

// Eight changes of eight resources at once all land, each as a revision (edge case 1).
func TestOneResourceParallel(t *testing.T) {
	o, _ := oneHarness(t)
	var wg sync.WaitGroup
	errs := make([]string, 8)
	for i := range errs {
		wg.Go(func() {
			res := o.do("PUT", o.at(fmt.Sprintf("web-%d", i)), webRes(nil), nil)
			if res.StatusCode != 200 {
				b, _ := io.ReadAll(res.Body)
				errs[i] = string(b)
			}
		})
	}
	wg.Wait()
	st := o.state()
	if strings.Join(errs, "") != "" || len(st.Resources) != 8 || st.Revision != 9 {
		t.Fatalf("%v: %d resources at revision %d", errs, len(st.Resources), st.Revision)
	}
}

// Domains of one service made at once do not undo each other.
func TestOneResourceDomainsParallel(t *testing.T) {
	o, _ := oneHarness(t)
	o.put("web", webRes(nil))
	var wg sync.WaitGroup
	for i := range 5 {
		wg.Go(func() {
			o.do("PATCH", o.at("web"), iacMap{"domains": iacMap{fmt.Sprintf("s%d.example.com", i): iacMap{"kind": "custom"}}}, nil)
		})
	}
	wg.Wait()
	domains := func() []any { d, _ := o.state().Resources[0].Resource.Spec.Config["domains"].([]any); return d }
	if len(domains()) != 5 {
		t.Fatalf("domains %v", domains())
	}
	o.patch("web", iacMap{"domains": iacMap{"S1.example.com": nil, "s2.example.com": iacMap{"kind": "custom", "targetPort": 81}}})
	if got := fmt.Sprint(domains()); len(domains()) != 4 || strings.Contains(got, "s1.") || !strings.Contains(got, "targetPort:81") {
		t.Errorf("domains %v", got)
	}
	o.put("api", webRes(nil))
	o.fails(409, "domain_taken", "PATCH", o.at("api"), iacMap{"domains": iacMap{"s2.example.com": iacMap{"kind": "custom"}}})
	o.fails(422, "iac_invalid", "PATCH", o.at("api"), iacMap{"domains": iacMap{"s9.example.com": "x"}})
}

// Somebody's draft stays, and is not applied (edge case 2).
func TestOneResourceLeavesDrafts(t *testing.T) {
	o, _ := oneHarness(t)
	id, before := o.stageService(o.env, "Mine")
	if r := o.put("web", webRes(nil)); r.Change != "added" || r.State == nil || r.State.ID == "" || r.Revision != 2 {
		t.Fatalf("result %+v", r)
	}
	var cs changeset
	o.ok("GET", "/v1/environments/"+o.env+"/changeset", nil, &cs)
	if len(cs.Changes) != len(before.Changes) || cs.Changes[0].ResourceID != id {
		t.Errorf("draft %+v, was %+v", cs, before)
	}
	if st := o.state(); len(st.Resources) != 1 || st.Resources[0].Key != "web" {
		t.Errorf("the draft was applied too: %+v", st)
	}
}

// Repeating a change asks for one approval, and goes on once it is there (edge case 3).
func TestOneResourceNeedsApproval(t *testing.T) {
	o, p := oneHarness(t)
	o.put("old", webRes(nil))
	dev := o.editor(p)
	o.protect()
	type req struct {
		ID, State string
		Changes   int
		Author    struct{ Name string }
	}
	open := func() (l []req) {
		t.Helper()
		o.ok("GET", "/v1/environments/"+o.env+"/change-requests?state=open", nil, &l)
		return l
	}
	only := "If-None-Match: *"
	body := webRes(iacMap{"variables": iacMap{"TOKEN": iacMap{"secret": true}}})
	body["secrets"], body["managedBy"] = iacMap{"TOKEN": "hunter2"}, "terraform"

	for range 3 {
		pb := dev.fails(409, "approval_required", "PUT", dev.at("web"), body, only)
		if !strings.Contains(pb.Detail, "run this again") || !strings.Contains(pb.Detail, "/p/"+p.Project.ID+"/e/"+o.env) {
			t.Fatalf("detail %q", pb.Detail)
		}
	}
	l := open()
	if len(l) != 1 || l[0].Changes != 1 || len(o.state().Resources) != 1 {
		t.Fatalf("requests %+v", l)
	}
	// A second resource joins the request, and the dashboard shows it as nobody's own draft.
	dev.fails(409, "approval_required", "DELETE", dev.at("old")+"?confirmDestructive=true", nil)
	if l = open(); len(l) != 1 || l[0].Changes != 2 {
		t.Fatalf("requests %+v", l)
	}
	var cs changeset
	if dev.ok("GET", "/v1/environments/"+o.env+"/changeset", nil, &cs); len(cs.Changes) != 0 {
		t.Errorf("it became the caller's own draft: %+v", cs)
	}
	dev.fails(403, "", "POST", "/v1/change-requests/"+l[0].ID+"/approve", iacMap{})
	o.ok("POST", "/v1/change-requests/"+l[0].ID+"/approve", iacMap{"confirmDestructive": true}, nil)
	st := o.state()
	if len(st.Resources) != 1 || st.Resources[0].Key != "web" {
		t.Fatalf("after the approval: %+v", st)
	}
	// The same create goes on from there; anybody else's finds the key taken.
	o.fails(409, "already_exists", "PUT", o.at("web"), body, only)
	if r := dev.put("web", body, only); r.State == nil || r.State.ID != st.Resources[0].ID {
		t.Errorf("not taken over: %+v", r)
	}
	if m := o.state().Resources[0].Managed; m == nil || m.By != "terraform" {
		t.Errorf("managed %+v", m)
	}
	dev.fails(409, "already_exists", "PUT", dev.at("web"), body, only)

	// Rejected: said once, with the reason, and asked again only when run again.
	change := iacMap{"resource": iacMap{"spec": image("nginx:2")}}
	dev.fails(409, "approval_required", "PATCH", dev.at("web"), change)
	o.ok("POST", "/v1/change-requests/"+open()[0].ID+"/reject", iacMap{"reason": "Not on a Friday"}, nil)
	if pb := dev.fails(409, "approval_rejected", "PATCH", dev.at("web"), change); !strings.Contains(pb.Detail, "Not on a Friday") || len(open()) != 0 {
		t.Errorf("detail %q, open %+v", pb.Detail, open())
	}
	dev.fails(409, "approval_required", "PATCH", dev.at("web"), change)
	if len(open()) != 1 {
		t.Error("not asked again")
	}
	// What was rejected is nobody's pending change.
	o.ok("POST", "/v1/change-requests/"+open()[0].ID+"/reject", iacMap{"reason": "Still not"}, nil)
	var view struct{ OtherDrafts []iacMap }
	if o.ok("GET", "/v1/environments/"+o.env+"/view", nil, &view); len(view.OtherDrafts) != 0 {
		t.Errorf("a rejected change is shown as pending: %+v", view.OtherDrafts)
	}
	// Whoever may approve needs no approval, as with a draft.
	if r := o.patch("web", iacMap{"resource": iacMap{"spec": image("nginx:3")}}); r.Change != "changed" {
		t.Errorf("owner: %+v", r)
	}
}

// A deploy approval names what it lets start, and one that others joined since is another one.
func TestDeployApprovalIsForWhatWasSeen(t *testing.T) {
	o, _ := oneHarness(t)
	o.h.fakes()
	env := "/v1/environments/" + o.env
	o.ok("PUT", env+"/gates", iacMap{"approval": iacMap{"enabled": true, "required": 1, "allowSelf": true, "triggers": []string{"manual"}}, "confirmWeaken": true}, nil)
	web, _ := o.stageService(o.env, "web")
	api, _ := o.stageService(o.env, "api")
	o.ok("POST", env+"/changeset/apply", iacMap{"deploy": false}, nil)
	add := func(id string) { t.Helper(); o.ok("POST", "/v1/resources/"+id+"/redeploy", nil, nil) }
	type request struct {
		ID, Kind, Version string
		Services          []string
	}
	open := func(n int) request {
		t.Helper()
		var l []request
		eventually(t, "its approval is asked for", func() bool {
			o.ok("GET", env+"/change-requests?state=open", nil, &l)
			if len(l) != 1 {
				return false
			}
			o.ok("GET", "/v1/change-requests/"+l[0].ID, nil, &l[0])
			return len(l[0].Services) == n
		})
		return l[0]
	}
	add(web)
	seen := open(1)
	if seen.Kind != "deploy" || seen.Services[0] != "web" || seen.Version == "" {
		t.Fatalf("%+v", seen)
	}
	add(api)
	now := open(2)
	at := "/v1/change-requests/" + seen.ID + "/approve"
	if now.ID != seen.ID {
		t.Fatalf("a request for each: %+v, %+v", seen, now)
	}
	o.fails(409, "request_changed", "POST", at, iacMap{"version": seen.Version})
}

// Terraform adds its changes to one request, one after another: approving
// applies what was looked at, and of two decisions at once only one counts.
func TestApprovalIsForWhatWasSeen(t *testing.T) {
	o, p := oneHarness(t)
	dev := o.editor(p)
	o.protect()
	dev.fails(409, "approval_required", "PUT", dev.at("web"), webRes(nil))
	var l []struct{ ID string }
	o.ok("GET", "/v1/environments/"+o.env+"/change-requests?state=open", nil, &l)
	at := "/v1/change-requests/" + l[0].ID
	var seen struct{ Version string }
	o.ok("GET", at, nil, &seen)
	dev.fails(409, "approval_required", "PUT", dev.at("api"), webRes(nil))
	if pb := o.fails(409, "request_changed", "POST", at+"/approve", iacMap{"version": seen.Version}); seen.Version == "" || !strings.Contains(pb.Detail, "Nothing was approved") || len(o.state().Resources) != 0 {
		t.Fatalf("version %q, %q, %d resources", seen.Version, pb.Detail, len(o.state().Resources))
	}

	ctx := store.WithActor(context.Background(), "system")
	r, err := envs.GetRequest(ctx, o.h.st, l[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	o.ok("GET", at, nil, &seen)
	o.ok("POST", at+"/approve", iacMap{"version": seen.Version}, nil)
	if n := len(o.state().Resources); n != 2 {
		t.Errorf("%d resources", n)
	}
	r.State = envs.RequestRejected // by somebody who read it before that
	if err := o.h.st.Tx(ctx, func(tx store.Tx) error { return envs.SaveRequest(ctx, tx, r) }); !errors.Is(err, store.ErrConflict) {
		t.Errorf("rejected after it was applied: %v", err)
	}
}

// Approval is switched off while a request waits: it says so, and its author applies it.
func TestRequestAfterApprovalIsOff(t *testing.T) {
	o, p := oneHarness(t)
	dev := o.editor(p)
	o.protect()
	dev.fails(409, "approval_required", "PUT", dev.at("web"), webRes(nil))
	type req struct {
		ID                     string
		ApprovalOff, CanDecide bool
	}
	list := func(who oneEnv) []req {
		t.Helper()
		var l []req
		who.ok("GET", "/v1/environments/"+o.env+"/change-requests?state=open", nil, &l)
		return l
	}
	l := list(dev)
	if len(l) != 1 || l[0].ApprovalOff || l[0].CanDecide {
		t.Fatalf("%+v", l)
	}
	at := "/v1/change-requests/" + l[0].ID
	dev.fails(403, "", "POST", at+"/approve", iacMap{})
	o.ok("PATCH", "/v1/environments/"+o.env, iacMap{"protected": true, "protection": iacMap{"roles": []string{"editor"}, "requireApproval": false}}, nil)
	if l = list(dev); !l[0].ApprovalOff || !l[0].CanDecide {
		t.Fatalf("%+v", l)
	}
	if read := o.token("read"); list(read)[0].CanDecide {
		t.Error("a token that may only read may apply it")
	} else {
		read.fails(403, "forbidden", "POST", at+"/approve", iacMap{})
	}
	dev.ok("POST", at+"/approve", iacMap{}, nil)
	if n := len(o.state().Resources); n != 1 || len(list(dev)) != 0 {
		t.Errorf("%d resources, open %+v", n, list(dev))
	}
}

// The answer with a new token got lost: the repeat replaces it, unless somebody has it.
func TestTokenAnswerLost(t *testing.T) {
	o, _ := oneHarness(t)
	type made struct {
		Token  struct{ ID string }
		Secret string
	}
	in := iacMap{"type": "pat", "name": "ci", "scopes": []string{"read"}, "expiresAt": inAnHour()}
	live := func() (n int) {
		t.Helper()
		var l []struct{ RevokedAt *time.Time }
		o.ok("GET", "/v1/me/tokens", nil, &l)
		for _, x := range l {
			if x.RevokedAt == nil {
				n++
			}
		}
		return n
	}
	var a, b, c, d made
	o.ok("POST", "/v1/me/tokens", in, &a, "Idempotency-Key: one")
	o.ok("POST", "/v1/me/tokens", in, &b, "Idempotency-Key: one")
	if a.Token.ID == b.Token.ID || live() != 1 {
		t.Fatalf("%+v %+v, %d live", a.Token, b.Token, live())
	}
	oneEnv{o.h.bearer(a.Secret), o.env}.fails(401, "", "GET", "/v1/projects", nil)
	oneEnv{o.h.bearer(b.Secret), o.env}.ok("GET", "/v1/projects", nil, nil)
	o.ok("POST", "/v1/me/tokens", in, &c, "Idempotency-Key: one") // somebody works with it, so its answer did arrive
	if c.Token.ID == b.Token.ID || live() != 2 {
		t.Errorf("%d live", live())
	}
	o.ok("POST", "/v1/me/tokens", in, &d) // no key, no repeat
	if live() != 3 {
		t.Errorf("%d live", live())
	}
	in["name"] = "other"
	o.fails(422, "idempotency_key_reused", "POST", "/v1/me/tokens", in, "Idempotency-Key: one")
}

// Shared variables of one rejected request are answered for one by one.
func TestRejectedSharedVariables(t *testing.T) {
	o, p := oneHarness(t)
	dev := o.editor(p)
	o.protect()
	at := "/v1/environments/" + o.env + "/iac/shared-variables/"
	for _, n := range []string{"A", "B"} {
		dev.fails(409, "approval_required", "PUT", at+n, iacMap{"value": "1"})
	}
	var l []struct{ ID string }
	o.ok("GET", "/v1/environments/"+o.env+"/change-requests?state=open", nil, &l)
	o.ok("POST", "/v1/change-requests/"+l[0].ID+"/reject", iacMap{"reason": "No"}, nil)
	for _, n := range []string{"A", "B"} {
		dev.fails(409, "approval_rejected", "PUT", at+n, iacMap{"value": "1"})
	}
	dev.fails(409, "approval_required", "PUT", at+"A", iacMap{"value": "1"})
}

// Dry runs change nothing and say what would happen, read access is enough.
func TestOneResourceDryRun(t *testing.T) {
	o, p := oneHarness(t)
	dev := o.editor(p)
	read := o.token("read")
	b := webRes(nil)
	b["dryRun"], b["deploy"] = true, true
	if r := read.put("web", b); r.Change != "added" || r.State == nil || r.Approval != nil {
		t.Errorf("dry run %+v", r)
	}
	if st := o.state(); st.Revision != 1 || len(st.Resources) != 0 {
		t.Errorf("it changed something: %+v", st)
	}
	read.fails(403, "forbidden", "PUT", read.at("web"), webRes(nil))
	o.protect()
	if r := dev.put("web", b); r.Approval == nil || r.Approval.Who == "" || !strings.Contains(r.Approval.URL, o.env) {
		t.Errorf("protected: %+v", r)
	}
	var l []iacMap
	if o.ok("GET", "/v1/environments/"+o.env+"/change-requests", nil, &l); len(l) != 0 {
		t.Error("a dry run asked for approval")
	}
	// Somebody who may only read learns nothing about a stored secret by guessing it.
	sec := webRes(iacMap{"variables": iacMap{"S": iacMap{"secret": true}}})
	sec["secrets"] = iacMap{"S": "hunter2"}
	o.put("sec", sec)
	sec["dryRun"] = true
	if mine, other := o.put("sec", sec), read.put("sec", sec); mine.Change != "none" || other.Change != "changed" {
		t.Errorf("the owner sees %s, a reader %s", mine.Change, other.Change)
	}
	h := webRes(iacMap{"variables": iacMap{"DB": "${{ db.DATABASE_URL }}"}, "volumes": []iacMap{{"volume": "data", "mountPath": "/data"}}})
	h["dryRun"] = true
	if r := read.put("web", h); len(r.Missing) != 2 {
		t.Errorf("missing %+v", r.Missing)
	}
}

// A token that may only stage is refused before anything is written (edge case 4).
func TestOneResourceStageOnly(t *testing.T) {
	o, _ := oneHarness(t)
	bot := o.token("read", "stage")
	if pb := bot.fails(403, "forbidden", "PUT", bot.at("web"), webRes(nil)); !strings.Contains(pb.Detail, "kild tokens create") {
		t.Errorf("detail %q", pb.Detail)
	}
	noDeploy := o.token("read", "edit")
	b := webRes(nil)
	b["deploy"] = true
	noDeploy.fails(403, "forbidden", "PUT", noDeploy.at("web"), b)
	if st := o.state(); st.Revision != 1 {
		t.Error("written before it was refused")
	}
	if r := noDeploy.put("web", webRes(nil)); r.Change != "added" {
		t.Errorf("without deploy: %+v", r)
	}
}

// Secrets: sealed, never sent back, kept when not sent, gone when taken away (edge case 5).
func TestOneResourceSecrets(t *testing.T) {
	o, _ := oneHarness(t)
	b := webRes(iacMap{"variables": iacMap{"PLAIN": "1"}})
	b["secrets"] = iacMap{"KEY": "hunter2", "GEN": "${{ secret(24) }}"}
	res := o.do("PUT", o.at("web"), b, nil)
	raw, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 || strings.Contains(string(raw), "hunter2") {
		t.Fatalf("%d %s", res.StatusCode, raw)
	}
	head := func() map[string]domain.Variable {
		t.Helper()
		r, err := o.h.st.GetRevision(context.Background(), o.env, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range r.Document.Resources {
			return x.Variables
		}
		return nil
	}
	was := head()
	if !was["KEY"].Sealed || !was["GEN"].Sealed || strings.Contains(was["KEY"].Value, "hunter2") {
		t.Fatalf("not sealed: %+v", was)
	}
	if r := o.patch("web", iacMap{"resource": iacMap{"variables": iacMap{"PLAIN": "2"}}}); r.Change != "changed" || head()["KEY"] != was["KEY"] || head()["GEN"] != was["GEN"] {
		t.Errorf("secrets moved: %+v", r)
	}
	if r := o.patch("web", iacMap{"resource": iacMap{"variables": iacMap{"KEY": nil}}}); r.Change != "changed" || len(head()) != 2 {
		t.Errorf("not taken away: %+v %+v", r, head())
	}
	if pb := o.fails(422, "iac_invalid", "PATCH", o.at("web"), iacMap{"resource": iacMap{"variables": iacMap{"NEW": iacMap{"secret": true}}}}); !strings.Contains(pb.Detail, "NEW") {
		t.Errorf("detail %q", pb.Detail)
	}
	// A shared one, and a variable that keeps its scope.
	at := "/v1/environments/" + o.env + "/iac/shared-variables/API_KEY"
	o.ok("PUT", at, iacMap{"value": "s3cret", "secret": true, "scope": "run"}, nil)
	var v iacMap
	if o.ok("GET", at, nil, &v); v["value"] != nil || v["secret"] != true {
		t.Errorf("shared %+v", v)
	}
	o.fails(409, "already_exists", "PUT", at, iacMap{"value": "x"}, "If-None-Match: *")
	o.patch("web", iacMap{"resource": iacMap{"sharedVariables": []string{"API_KEY"}}})
	o.fails(422, "iac_invalid", "DELETE", at, nil)
	o.patch("web", iacMap{"resource": iacMap{"sharedVariables": nil}})
	o.ok("DELETE", at, nil, nil)
	o.fails(404, "", "GET", at, nil)
}

// Edge case 7: naming what is not there changes nothing and says what.
func TestOneResourceReferenceToMissing(t *testing.T) {
	o, _ := oneHarness(t)
	pb := o.fails(422, "reference_missing", "PUT", o.at("web"), webRes(iacMap{"variables": iacMap{"DB": "${{ db.DATABASE_URL }}"}}))
	if !strings.Contains(pb.Detail, "db") || !strings.Contains(pb.Detail, "depends_on") || o.state().Revision != 1 {
		t.Errorf("detail %q", pb.Detail)
	}
}

// Edge cases 8 and 9: what holds data goes only when that is said, and never while in use.
func TestVolumeInUse(t *testing.T) {
	o, _ := oneHarness(t)
	o.put("data", iacMap{"resource": iacMap{"kind": "volume", "spec": iacMap{"config": iacMap{"sizeBytes": 1 << 30}}}})
	o.put("web", webRes(iacMap{"volumes": []iacMap{{"volume": "data", "mountPath": "/data"}}, "variables": iacMap{"A": "1"}}))
	o.put("api", webRes(iacMap{"variables": iacMap{"W": "${{ web.A }}"}}))
	pb := o.fails(409, "volume_attached", "DELETE", o.at("data")+"?confirmDestructive=true", nil)
	if !strings.Contains(pb.Detail, "web") {
		t.Errorf("detail %q", pb.Detail)
	}
	// Smaller would cut data off, as when it is staged.
	if pb := o.fails(422, "volume_shrink", "PATCH", o.at("data"), iacMap{"resource": iacMap{"spec": iacMap{"config": iacMap{"sizeBytes": 256 << 20}}}}); !strings.Contains(pb.Detail, "“data” has 1.0 GiB") {
		t.Error(pb.Detail)
	}
	o.fails(422, "iac_invalid", "PATCH", o.at("data"), iacMap{"resource": iacMap{"kind": "service"}})
	o.fails(428, "confirmation_required", "DELETE", o.at("web"), nil)
	var r oneResult
	if o.ok("DELETE", o.at("web")+"?dryRun=true", nil, &r); r.Change != "removed" || len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "api") || r.Loses != "" {
		t.Errorf("dry run %+v", r)
	}
	o.ok("DELETE", o.at("web")+"?confirmDestructive=true", nil, &r)
	if pb := o.fails(428, "confirmation_required", "DELETE", o.at("data"), nil); !strings.Contains(pb.Detail, "every file") {
		t.Errorf("detail %q", pb.Detail)
	}
	o.ok("DELETE", o.at("data")+"?confirmDestructive=true", nil, nil)
	o.fails(404, "", "DELETE", o.at("data")+"?confirmDestructive=true", nil)
}

// Edge case 10: another key is another hostname, not another resource.
func TestRenameKey(t *testing.T) {
	o, _ := oneHarness(t)
	id := o.put("db", iacMap{"resource": iacMap{"kind": "database", "name": "Main", "spec": image("postgres:17"), "variables": iacMap{"A": "1"}}}).State.ID
	o.put("web", webRes(iacMap{"variables": iacMap{"BY_KEY": "${{ db.A }}", "BY_NAME": "${{ Main.A }}"}}))
	r := o.patch("db", iacMap{"key": "main-db", "dryRun": true})
	if r.Change != "changed" || len(r.Fields) != 1 || r.Fields[0].Path != "/key" || len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], ": web.BY_KEY.") {
		t.Errorf("dry run %+v", r)
	}
	for i := range 2 {
		r = o.patch("db", iacMap{"key": "main-db", "resource": iacMap{"variables": iacMap{"A": "2"}}})
		if want := []string{"changed", "none"}[i]; r.Change != want || r.State.ID != id || r.State.Key != "main-db" {
			t.Errorf("%d: %+v", i, r)
		}
	}
	o.fails(422, "iac_invalid", "PATCH", o.at("web"), iacMap{"key": "main-db"})
	o.fails(404, "", "GET", o.at("db"), nil)
}

// Nor does a new key take the private name that a connection string answers at.
func TestKeyOfConnectionString(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	o := oneEnv{owner, owner.project("names").Environment.ID}
	o.put("cache", iacMap{"resource": iacMap{"kind": "kv"}})
	o.patch("cache", iacMap{"resource": iacMap{"spec": iacMap{"config": iacMap{"compat": iacMap{"enabled": true}}}}})
	o.put("web", webRes(nil))
	o.fails(409, "hostname_taken", "PUT", o.at("kv-cache"), webRes(nil))
	o.fails(409, "hostname_taken", "PATCH", o.at("web"), iacMap{"key": "kv-cache"})
}

// Edge case 15: a change that is there already makes no revision, and a repeated request is one request.
func TestRepeatedPut(t *testing.T) {
	o, _ := oneHarness(t)
	key := []string{"If-None-Match: *", "Idempotency-Key: k1"}
	a := o.put("web", webRes(nil), key...)
	res := o.do("PUT", o.at("web"), webRes(nil), nil, key...)
	if a.Change != "added" || res.StatusCode != 200 || res.Header.Get("Idempotent-Replayed") != "true" {
		t.Errorf("%+v, then %d", a, res.StatusCode)
	}
	if r := o.put("web", webRes(nil)); r.Change != "none" || r.Revision != 2 || len(r.Fields) != 0 {
		t.Errorf("again: %+v", r)
	}
	pb := o.fails(409, "already_exists", "PUT", o.at("web"), webRes(nil), "If-None-Match: *")
	if !strings.Contains(pb.Detail, "service") {
		t.Errorf("detail %q", pb.Detail)
	}
}

// The same PUT twice is one change, whatever the server fills in, cleans or takes away: for a
// resource made in the dashboard, which has every default setting, and for a new one. A project
// file that says the same agrees.
func TestSamePutTwice(t *testing.T) {
	const disk = 8 << 30 // above the default size: a volume only grows
	config := func(kind string, cfg iacMap) iacMap { return iacMap{"kind": kind, "spec": iacMap{"config": cfg}} }
	rows := []struct {
		key     string
		res     iacMap
		secrets iacMap
	}{
		{"web", iacMap{"kind": "service", "name": "web", "spec": image("nginx:1"), "variables": iacMap{"GREETING": "hallo"}}, iacMap{"KEY": "hunter2", "GEN": "${{ secret(24) }}"}},
		{"empty", iacMap{"kind": "service", "spec": iacMap{"source": iacMap{}, "config": iacMap{"domains": []any{}, "watchPaths": []any{}, "egressAllow": []any{}}},
			"variables": iacMap{}, "sharedVariables": []any{}, "volumes": []any{}, "files": []any{}, "bindings": iacMap{}}, nil},
		{"meant", config("service", iacMap{"access": iacMap{}, "analytics": iacMap{"presets": []any{}}}), nil},
		{"ports", config("service", iacMap{"domains": []iacMap{{"kind": "generated"}, {"kind": "generated", "targetPort": 81}, {"kind": "custom", "host": "Shop.Example.com."}, {"kind": "tcp", "port": 5432}, {"kind": "tcp", "port": 5432}, {"kind": "udp", "port": 5432}}}), nil},
		{"disk", config("volume", iacMap{"sizeBytes": disk}), nil},
		{"grouped", iacMap{"kind": "volume", "volumeGroup": "media", "spec": iacMap{"config": iacMap{"sizeBytes": disk}}}, nil},
		{"plain", iacMap{"kind": "volume"}, nil},
		{"mounts", iacMap{"kind": "service", "volumes": []iacMap{{"volume": "disk", "mountPath": "/data//x/", "readOnly": true}},
			"files": []iacMap{{"path": "/etc//app.conf", "content": "a"}, {"path": "/etc//tls.key", "sealed": true, "fromEnv": "TLS"}}}, iacMap{"TLS": "pem"}},
		{"db", iacMap{"kind": "database", "spec": image("postgres:17"), "variables": iacMap{"POSTGRES_USER": "app"}}, nil},
		{"job", iacMap{"kind": "cron", "spec": iacMap{"source": iacMap{"image": "busybox"}, "config": iacMap{"cronSchedule": "0 6 * * *"}}}, nil},
		{"fn", iacMap{"kind": "function", "spec": iacMap{"function": iacMap{"entry": "index.ts", "files": []iacMap{{"path": "index.ts", "content": "x"}}}}}, nil},
		{"docs", iacMap{"kind": "static", "spec": iacMap{"source": iacMap{"repo": "acme/docs"}, "config": iacMap{"proxy": []any{}}}}, nil},
		{"media", config("bucket", iacMap{"publicPrefixes": []any{}, "cors": []any{}}), nil},
		{"mail", config("queue", iacMap{"maxAttempts": 3, "push": []any{}}), nil},
		{"cache", config("kv", iacMap{"compat": iacMap{"enabled": true}}), nil},
	}
	for _, dashboard := range []bool{true, false} {
		h := newHarness(t)
		h.fakes()
		owner := h.setupOwner()
		p := owner.project("shop")
		o := oneEnv{owner, p.Environment.ID}
		stage := func(change iacMap) { o.ok("POST", "/v1/environments/"+o.env+"/changeset/changes", change, nil) }
		stage(iacMap{"op": "group", "group": iacMap{"name": "Media", "maxBytes": 50 << 30}})
		for _, r := range rows {
			if dashboard {
				stage(iacMap{"op": "create", "input": iacMap{"name": r.key, "kind": r.res["kind"], "source": iacMap{}}})
			}
		}
		o.ok("POST", "/v1/environments/"+o.env+"/changeset/apply", iacMap{"deploy": false}, nil)
		file := iacMap{}
		for _, r := range rows {
			body := iacMap{"resource": r.res, "managedBy": "terraform"}
			if r.secrets != nil {
				body["secrets"] = r.secrets
			}
			first := o.put(r.key, body)
			if again := o.put(r.key, body); again.Change != "none" || again.Revision != first.Revision {
				t.Errorf("%s (dashboard %v): the same again is %+v", r.key, dashboard, again)
			}
			var got struct{ Resource iacMap }
			o.ok("GET", o.at(r.key), nil, &got)
			if again := o.put(r.key, iacMap{"resource": got.Resource}); again.Change != "none" {
				t.Errorf("%s (dashboard %v): what it is now is %+v", r.key, dashboard, again)
			}
			if spec, _ := got.Resource["spec"].(iacMap); r.key == "meant" && fmt.Sprint(spec["config"]) != "map[access:map[] analytics:map[presets:[]]]" {
				t.Errorf("an empty one that means something is gone: %v", spec)
			}
			if r.key == "web" || r.key == "empty" { // written out in the file
				spec, _ := got.Resource["spec"].(iacMap)
				if spec == nil {
					spec = iacMap{"source": iacMap{}}
				}
				spec["config"], got.Resource["spec"] = iacMap{"domains": []any{}}, spec
			}
			file[r.key] = got.Resource
		}
		content, _ := json.Marshal(iacMap{"version": 1, "volumeGroups": iacMap{"media": iacMap{"name": "Media", "maxBytes": 50 << 30}}, "resources": file, "environments": iacMap{"production": iacMap{}}})
		var plan struct {
			Changes      bool
			Environments []struct{ Resources []iacMap }
		}
		if o.ok("POST", "/v1/projects/"+p.Project.ID+"/iac/plan", iacMap{"content": string(content)}, &plan); plan.Changes {
			t.Errorf("kild plan (dashboard %v): %+v", dashboard, plan.Environments)
		}
		for _, v := range []iacMap{{"value": "eu"}, {"value": "", "scope": "run"}, {"value": "s3cret", "secret": true}} {
			var first, again oneResult
			at := "/v1/environments/" + o.env + "/iac/shared-variables/REGION"
			o.ok("PUT", at, v, &first)
			if o.ok("PUT", at, v, &again); first.Change == "none" || again.Change != "none" || again.Revision != first.Revision {
				t.Errorf("shared variable %v: %+v, then %+v", v, first, again)
			}
		}
		// Out of the group it has the size it says.
		for _, want := range []string{"changed", "none"} {
			if r := o.put("grouped", iacMap{"resource": config("volume", iacMap{"sizeBytes": disk})}); r.Change != want || r.State.Resource.Spec.Config["sizeBytes"] != float64(disk) {
				t.Errorf("out of the group: %+v", r)
			}
		}
	}
}

// The checks of staging are these: every value the dashboard refuses, this refuses.
func TestOneResourceSameChecks(t *testing.T) {
	o, _ := oneHarness(t)
	o.put("web", webRes(nil))
	base := "/v1/environments/" + o.env + "/changeset/changes"
	id := o.state().Resources[0].ID
	for name, cfg := range map[string]iacMap{
		"range":      {"replicas": -1},
		"enum":       {"restartPolicy": "sometimes"},
		"cron":       {"release": iacMap{"strategy": "nonsense"}},
		"bad domain": {"domains": []iacMap{{"kind": "custom", "host": "not a host"}}},
	} {
		staged := o.do("POST", base, iacMap{"op": "update", "resourceId": id, "patch": iacMap{"config": cfg}}, nil)
		var pb problem
		one := o.do("PATCH", o.at("web"), iacMap{"resource": iacMap{"spec": iacMap{"config": cfg}}}, &pb)
		if staged.StatusCode < 400 || one.StatusCode != staged.StatusCode {
			raw, _ := io.ReadAll(staged.Body)
			t.Errorf("%s: %d %s, staged %d %s", name, one.StatusCode, pb.Detail, staged.StatusCode, raw)
		}
	}
	// Mounted files, too.
	o.put("data", iacMap{"resource": iacMap{"kind": "volume"}})
	for _, c := range []struct {
		status int
		file   iacMap
	}{{422, iacMap{"path": "etc/a", "content": "x"}}, {422, iacMap{"path": "/etc/../a", "content": "x"}}, {422, iacMap{"path": "/proc/a", "content": "x"}}, {409, iacMap{"path": "/data/a", "content": "x"}},
		{422, iacMap{"path": "/a", "content": "not base64!", "encoding": "base64"}}, {422, iacMap{"path": "/a", "content": "x", "variable": "A"}}, {422, iacMap{"path": "/a", "shared": "nope"}}} {
		o.fails(c.status, "", "PUT", o.at("web"), webRes(iacMap{"volumes": []iacMap{{"volume": "data", "mountPath": "/data"}}, "files": []iacMap{c.file}}))
	}
	// Generated names and ports are filled in as when staged, and stay.
	gen := iacMap{"resource": iacMap{"spec": iacMap{"config": iacMap{"domains": []iacMap{{"kind": "generated"}, {"kind": "tcp", "port": 25565}}}}}}
	r := o.patch("web", gen)
	first, _ := json.Marshal(r.State.Resource.Spec.Config["domains"])
	if !strings.Contains(string(first), "publicPort") || !strings.Contains(string(first), `"host"`) {
		t.Fatalf("not filled in: %s", first)
	}
	if again := o.patch("web", gen); again.Change != "none" {
		b, _ := json.Marshal(again.State.Resource.Spec.Config["domains"])
		t.Errorf("another address: %s, was %s", b, first)
	}
}

// A change through the API never makes tokens valid again that "Rotate tokens" ended.
func TestRotationStays(t *testing.T) {
	o, _ := oneHarness(t)
	kv := func(cfg iacMap) iacMap {
		return iacMap{"resource": iacMap{"kind": "kv", "spec": iacMap{"config": cfg}}}
	}
	o.put("cache", kv(iacMap{"tokenGeneration": 2}))
	o.put("cache", kv(iacMap{"defaultTtl": 60000}))
	o.patch("cache", kv(iacMap{"tokenGeneration": 1}))
	if got := o.patch("cache", kv(iacMap{"tokenGeneration": nil})).State.Resource.Spec.Config["tokenGeneration"]; got != 2.0 {
		t.Errorf("generation %v", got)
	}
	app := func(cfg iacMap) iacMap {
		return webRes(iacMap{"spec": iacMap{"source": image("nginx:1")["source"], "config": cfg}})
	}
	o.put("app", app(iacMap{"workflows": true, "tokenGeneration": 2}))
	if r := o.put("app", app(iacMap{"workflows": true})); r.Change != "none" || r.State.Resource.Spec.Config["tokenGeneration"] != 2.0 {
		t.Errorf("a service with workflows: %+v", r)
	}
}

// A volume has a size, said or not: the default one, or its size group's when it leaves that. It keeps it when the
// same is said again.
func TestVolumeSizeLeftOut(t *testing.T) {
	o, _ := oneHarness(t)
	if r := o.put("new", iacMap{"resource": iacMap{"kind": "volume"}}); r.State.Resource.Spec.Config["sizeBytes"] != float64(5<<30) {
		t.Errorf("a new one: %+v", r)
	}
	id := o.put("data", iacMap{"resource": iacMap{"kind": "volume", "spec": iacMap{"config": iacMap{"sizeBytes": 1 << 30}}}}).State.ID
	changes := "/v1/environments/" + o.env + "/changeset/changes"
	var cs struct{ Changes []struct{ ID string } }
	o.ok("POST", changes, iacMap{"op": "group", "group": iacMap{"name": "Media", "maxBytes": 7 << 30}}, &cs)
	gid := cs.Changes[0].ID[strings.LastIndex(cs.Changes[0].ID, "/")+1:]
	for name, leave := range map[string]func() oneResult{
		"PATCH": func() oneResult { return o.patch("data", iacMap{"resource": iacMap{"volumeGroup": nil}}) },
		"PUT":   func() oneResult { return o.put("data", iacMap{"resource": iacMap{"kind": "volume"}}) },
	} {
		o.ok("POST", changes, iacMap{"op": "update", "resourceId": id, "patch": iacMap{"volumeGroup": gid}}, nil)
		o.ok("POST", "/v1/environments/"+o.env+"/changeset/apply", iacMap{"deploy": false}, nil)
		for _, want := range []string{"changed", "none"} {
			if r := leave(); r.Change != want || r.State.Resource.Spec.Config["sizeBytes"] != float64(7<<30) {
				t.Errorf("%s: want %s and 7 GiB, got %+v", name, want, r)
			}
		}
	}
}

// A backend for microVMs brings the volume driver it needs, as when it is staged, and takes it away again.
func TestOneResourceVolumeDriver(t *testing.T) {
	h := newHarness(t)
	h.as("c/disks", cfake.New, "netns", "volume.block")
	h.as("v/disks", vfake.New, "volume.block")
	h.fakes()
	ctx := store.WithActor(context.Background(), "system")
	add := func(id string) string {
		sn, err := h.host.Create(ctx, component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: id, Name: id})
		if err != nil {
			t.Fatal(err)
		}
		return sn.ID
	}
	vms, disks := add("c/disks"), add("v/disks")
	owner := h.setupOwner()
	o := oneEnv{owner, owner.project("vols").Environment.ID}
	o.put("data", iacMap{"resource": iacMap{"kind": "volume"}})
	o.put("db", webRes(iacMap{"volumes": []iacMap{{"volume": "data", "mountPath": "/data"}}}))
	bindings := func(r oneResult) iacMap { return r.State.Resource.Bindings }
	microVM := iacMap{"resource": iacMap{"bindings": iacMap{"backend": vms}}}
	if b := bindings(o.patch("db", microVM)); b["backend"] != vms || b["volumeDriver"] != disks {
		t.Fatalf("the driver did not follow the microVM: %v", b)
	}
	if r := o.patch("db", microVM); r.Change != "none" {
		t.Errorf("the same again: %+v", r)
	}
	if b := bindings(o.patch("db", iacMap{"resource": iacMap{"bindings": iacMap{"backend": nil}}})); len(b) != 0 {
		t.Fatalf("back on containers with a driver of disk images: %v", b)
	}
	o.fails(422, "binding_unsupported", "PATCH", o.at("db"), iacMap{"resource": iacMap{"bindings": iacMap{"builder": vms}}})
}

// Two tools on one environment: each says so (edge case 13).
func TestFileAndProviderTogether(t *testing.T) {
	o, p := oneHarness(t)
	b := webRes(nil)
	b["managedBy"] = "terraform"
	id := o.put("web", b).State.ID
	base := "/v1/projects/" + p.Project.ID + "/iac/"
	file := "version: 1\nresources:\n  api:\n    kind: service\n    spec: { source: { image: nginx } }\nenvironments: { production: {} }\n"
	var plan struct {
		Hash     string
		Warnings []string
	}
	o.ok("POST", base+"plan", iacMap{"content": file}, &plan)
	if !slices.ContainsFunc(plan.Warnings, func(w string) bool { return strings.Contains(w, "Terraform manages web") }) {
		t.Errorf("warnings %v", plan.Warnings)
	}
	if o.state().ProjectFile != "" {
		t.Error("a plan is no project file")
	}
	var items struct{ Items []struct{ ID, By string } }
	if o.ok("GET", "/v1/environments/"+o.env+"/iac/managed", nil, &items); len(items.Items) != 1 || items.Items[0].ID != id || items.Items[0].By != "terraform" {
		t.Errorf("managed %+v", items)
	}
	o.ok("POST", base+"apply", iacMap{"content": file, "hash": plan.Hash, "confirmDestructive": true}, nil)
	if o.state().ProjectFile == "" {
		t.Error("nothing says that a file manages this environment")
	}
	b2 := webRes(nil)
	b2["managedBy"] = "terraform"
	id = o.put("web", b2).State.ID
	o.ok("DELETE", "/v1/environments/"+o.env+"/iac/managed/"+id, nil, nil)
	if o.ok("GET", "/v1/environments/"+o.env+"/iac/managed", nil, &items); len(items.Items) != 0 {
		t.Errorf("still managed: %+v", items)
	}
}

// The export of one environment says nothing about the others. The first one
// belongs to the project: for a token that cannot read it no other one takes its place.
func TestTerraformExportOfOneEnvironment(t *testing.T) {
	o, p := oneHarness(t)
	o.protect()
	var st struct{ ID string }
	o.ok("POST", "/v1/projects/"+p.Project.ID+"/environments", iacMap{"name": "staging"}, &st)
	var tok struct{ Secret string }
	o.ok("POST", "/v1/me/tokens", iacMap{"type": "prj", "name": "staging", "environmentId": st.ID, "expiresAt": inAnHour()}, &tok)
	pull := func(c *client, more string) string {
		t.Helper()
		var out struct{ Content string }
		c.ok("GET", "/v1/projects/"+p.Project.ID+"/iac/pull?format=terraform"+more, nil, &out)
		return out.Content
	}
	if got := pull(o.client, ""); !strings.Contains(got, `resource "kild_project" "shop"`) || !strings.Contains(got, "  protected   = true\n") || !strings.Contains(got, "project = kild_project.shop.id") {
		t.Error(got)
	}
	for _, got := range []string{pull(o.client, "&environment=staging"), pull(o.h.bearer(tok.Secret), "")} {
		if strings.Contains(got, "kild_project") || strings.Contains(got, "production") || !strings.Contains(got, `project = "`+p.Project.ID+`"`) {
			t.Error(got)
		}
	}
}

// A project file is no way around the approval of a protected environment.
func TestProjectFileNeedsApproval(t *testing.T) {
	o, p := oneHarness(t)
	dev := o.editor(p)
	o.protect()
	base := "/v1/projects/" + p.Project.ID + "/iac/"
	file := "version: 1\nresources:\n  api:\n    kind: service\n    spec: { source: { image: nginx } }\nenvironments: { production: {} }\n"
	var plan struct{ Hash string }
	dev.ok("POST", base+"plan", iacMap{"content": file}, &plan)
	dev.fails(409, "approval_required", "POST", base+"apply", iacMap{"content": file, "hash": plan.Hash})
	if o.state().Revision != 1 {
		t.Error("applied")
	}
	o.ok("POST", base+"apply", iacMap{"content": file, "hash": plan.Hash}, nil)
}

// Nor is it, or a whole document, a way to the domain or the port of another
// project. From one environment of the file to another both may move.
func TestProjectFileTakesNoDomain(t *testing.T) {
	o, p := oneHarness(t)
	q := oneEnv{o.client, o.project("other").Environment.ID}
	q.put("web", webRes(iacMap{"spec": iacMap{"source": iacMap{"image": "nginx:1"}, "config": iacMap{"domains": []iacMap{{"kind": "custom", "host": "taken.example.com"}, {"kind": "tcp", "port": 5432, "publicPort": 23456}}}}}))
	base := "/v1/projects/" + p.Project.ID + "/iac/"
	warned := "" // the plan says it before
	says := func(what string) {
		t.Helper()
		if what == "" && warned != "" || !strings.Contains(warned, what) {
			t.Errorf("the plan should say %q, and says %q", what, warned)
		}
	}
	apply := func(production, staging string) iacMap {
		t.Helper()
		web := func(domain string) string {
			return "resources: { web: { kind: service, spec: { source: { image: nginx }, config: { domains: [" + domain + "] } } } }"
		}
		in := iacMap{"content": "version: 1\nenvironments:\n  production: { " + web(production) + " }\n  staging: { " + web(staging) + " }\n"}
		var plan struct {
			Hash     string
			Warnings []string
		}
		o.ok("POST", base+"plan", in, &plan)
		warned = strings.Join(plan.Warnings, "\n")
		in["hash"], in["createEnvironments"] = plan.Hash, true
		return in
	}
	const theirs, port, ours = "{ kind: custom, host: Taken.Example.com. }", "{ kind: tcp, port: 80, publicPort: 23456 }", "{ kind: custom, host: ours.example.com }"
	if pb := o.fails(409, "domain_taken", "POST", base+"apply", apply("", theirs)); !strings.Contains(pb.Detail, "“web” in staging has taken.example.com, which already belongs to a service in another project") {
		t.Error(pb.Detail)
	}
	says("“web” in staging has taken.example.com")
	o.fails(409, "port_taken", "POST", base+"apply", apply(port, ""))
	says("tcp port 23456")
	o.fails(409, "domain_taken", "POST", base+"apply", apply(ours, ours))
	says("“web” in staging has ours.example.com, which already belongs to “web” in the production environment")
	if n := o.state().Revision; n != 1 {
		t.Errorf("applied: revision %d", n)
	}
	o.ok("POST", base+"apply", apply("", ours), nil)
	says("")
	o.ok("POST", base+"apply", apply(ours, ""), nil)
	says("")

	for _, code := range []string{"port_taken", "domain_taken"} {
		var doc struct{ Document iacMap }
		o.ok("GET", "/v1/environments/"+q.env+"/document", nil, &doc)
		o.fails(409, code, "PUT", "/v1/environments/"+o.env+"/document", iacMap{"document": doc.Document, "confirmDestructive": true}, fmt.Sprintf(`If-Match: "r%d"`, o.state().Revision))
		q.patch("web", iacMap{"resource": iacMap{"spec": iacMap{"config": iacMap{"domains": []iacMap{{"kind": "custom", "host": "taken.example.com"}}}}}})
	}
}

// Deploying what changed, and stopping what was deleted.
func TestOneResourceDeploys(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	o := oneEnv{owner, owner.project("shop").Environment.ID}
	b := webRes(nil)
	b["deploy"] = true
	r := o.put("web", b)
	if len(r.Deployments) != 1 {
		t.Fatalf("deployments %+v", r)
	}
	if r = o.put("web", b); len(r.Deployments) != 0 || r.Change != "none" {
		t.Errorf("deployed without a change: %+v", r)
	}
}
