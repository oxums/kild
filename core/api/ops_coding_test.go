package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/ai/gateway"
	"github.com/lu2000luk/kild/core/coding"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Code in a coding sandbox can read the token that fx asks its model with
// (D459). To Kild's API it is a word like any other, and there is no address
// here where it would buy a model's turn.
func TestTokenOfFxOpensNothing(t *testing.T) {
	h := newHarness(t)
	h.setupOwner()
	c := h.bearer(gateway.New(t.Context(), nil, "fake-1", gateway.Options{}).Token)
	for _, path := range []string{"/v1/me", "/v1/projects", "/v1/ai/status", "/v1/ai/providers", "/v1/instance/store"} {
		c.fails(401, "", "GET", path, nil)
	}
	for _, path := range []string{gateway.Path, "/v1/ai" + gateway.Path} {
		if res := c.do("POST", path, map[string]any{"model": "fake-1", "stream": true, "messages": []any{}}, nil); res.StatusCode < 400 {
			t.Errorf("POST %s: %d", path, res.StatusCode)
		}
	}
}

// Whoever may only read sees what waits in a workspace, and says nothing there,
// stops nothing and removes nothing. A stranger does not see the workspace.
func TestCodingChatRights(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("web")
	viewer, _ := h.member(owner, p, "vera@example.com", domain.ProjectViewer)
	editor, _ := h.member(owner, p, "ed@example.com", domain.ProjectEditor)
	stranger, _ := h.member(owner, p, "sam@example.com", "")

	put := func(kind, id string, v any) {
		t.Helper()
		data, _ := json.Marshal(v)
		if err := h.st.PutRecord(context.Background(), &store.Record{Kind: kind, ID: id, Scope: "environment", ScopeID: p.Environment.ID, Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	put(coding.RecordKind, "code_1", coding.CodingTask{ID: "code_1", EnvironmentID: p.Environment.ID, ProjectID: p.Project.ID, State: coding.StateIdle})
	put("coding.queue", "code_1", []coding.QueuedMessage{{ID: "msg_1", Text: "and the docs"}})

	const path = "/v1/coding-tasks/code_1"
	calls := map[string][2]string{"stop": {"POST", path + "/stop"}, "send": {"POST", path + "/messages"}, "remove": {"DELETE", path + "/messages/msg_1"}}
	body := func(name string) any {
		if name == "send" {
			return map[string]any{"text": "go on"}
		}
		return nil
	}
	for name, c := range calls {
		viewer.fails(403, "", c[0], c[1], body(name))
		stranger.fails(404, "", c[0], c[1], body(name))
	}
	var v struct{ Queue []coding.QueuedMessage }
	if viewer.ok("GET", path, nil, &v); len(v.Queue) != 1 || v.Queue[0].Text != "and the docs" {
		t.Errorf("queue %+v", v.Queue)
	}
	editor.ok("POST", path+"/stop", nil, nil) // idle already
	editor.ok("DELETE", path+"/messages/msg_1", nil, nil)
	editor.fails(404, "", "DELETE", path+"/messages/msg_1", nil)
	if viewer.ok("GET", path, nil, &v); v.Queue == nil || len(v.Queue) != 0 {
		t.Errorf("queue %+v", v.Queue)
	}
}

// Who may only read sees what a sandbox asks for, and answers nothing. An editor answers for the task. For the whole
// project does only who may change the setting: another one gets a no before anything is open.
func TestCodingAccessRights(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	h.api.CodingLookup(func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.215.14")}, nil
	})
	owner := h.setupOwner()
	p := owner.project("web")
	viewer, _ := h.member(owner, p, "vera@example.com", domain.ProjectViewer)
	editor, _ := h.member(owner, p, "ed@example.com", domain.ProjectEditor)
	stranger, _ := h.member(owner, p, "sam@example.com", "")
	allow := []string{"github.com"}
	var sb struct{ ID, State string }
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/sandboxes?wait=true", map[string]any{"name": "code", "image": "example/dev", "network": "isolated"}, &sb)
	limited, err := h.st.GetRecord(context.Background(), "sandbox", sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	limited.Data = append([]byte(`{"egressAllow":["github.com"],`), limited.Data[1:]...) // as core/coding makes one
	if err := h.st.PutRecord(context.Background(), limited); err != nil {
		t.Fatal(err)
	}

	put := func(kind string, v any) {
		t.Helper()
		data, _ := json.Marshal(v)
		if err := h.st.PutRecord(context.Background(), &store.Record{Kind: kind, ID: "code_1", Scope: "environment", ScopeID: p.Environment.ID, Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	put(coding.RecordKind, map[string]any{"id": "code_1", "environmentId": p.Environment.ID, "projectId": p.Project.ID, "workspaceId": p.Project.WorkspaceID, "sandboxId": sb.ID, "allow": allow, "state": coding.StateIdle})
	put("coding.access", []coding.AccessAsk{
		{ID: "ask_1", Host: "one.example.com", State: coding.AccessWaiting, Command: "curl one.example.com"},
		{ID: "ask_2", Host: "two.example.com", State: coding.AccessWaiting},
		{ID: "ask_3", Host: "three.example.com", State: coding.AccessWaiting},
	})

	const path = "/v1/coding-tasks/code_1"
	say := func(how string) any { return map[string]any{"answer": how} }
	for _, how := range []string{"allow", "deny", "always", "revoke"} {
		viewer.fails(403, "", "POST", path+"/access/ask_1", say(how))
		stranger.fails(404, "", "POST", path+"/access/ask_1", say(how))
	}
	stranger.fails(404, "", "GET", path+"/access", nil)
	editor.fails(403, "", "POST", path+"/access/ask_1", say("always"))
	editor.fails(422, "", "POST", path+"/access/ask_1", say("maybe"))
	editor.fails(404, "", "POST", path+"/access/ask_9", say("deny"))

	type access struct {
		Items                []coding.AccessAsk
		MayAnswer, MayAlways bool
	}
	for name, c := range map[string]struct {
		*client
		answer, always bool
	}{"viewer": {viewer, false, false}, "editor": {editor, true, false}, "owner": {owner, true, true}} {
		var a access
		var v struct{ Access access }
		c.ok("GET", path+"/access", nil, &a)
		c.ok("GET", path, nil, &v)
		if len(a.Items) != 3 || a.Items[0].State != coding.AccessWaiting || a.MayAnswer != c.answer || a.MayAlways != c.always || v.Access.MayAnswer != c.answer || len(v.Access.Items) != 3 {
			t.Errorf("%s: %+v, %+v", name, a, v)
		}
	}

	var said coding.AccessAsk
	if editor.ok("POST", path+"/access/ask_1", say("allow"), &said); said.State != coding.AccessAllowed || said.By == "" || said.Always {
		t.Errorf("%+v", said)
	}
	if f := viewer.fails(403, "", "POST", path+"/access/ask_1", say("deny")); f.Status == 409 {
		t.Error("who may not answer is told who did")
	}
	editor.ok("POST", path+"/access/ask_2", say("deny"), nil)
	editor.fails(409, "conflict", "POST", path+"/access/ask_2", say("allow"))
	reach := func() (list []string) {
		for _, v := range h.cfg.Resolve("coding.egress.allow", config.Chain{{Scope: config.ScopeProject, ID: p.Project.ID}}).Value.([]any) {
			list = append(list, v.(string))
		}
		return list
	}
	was := reach()
	if owner.ok("POST", path+"/access/ask_3", say("always"), &said); said.State != coding.AccessAllowed || !said.Always {
		t.Errorf("%+v", said)
	}
	if now := reach(); slices.Contains(was, "three.example.com") || !slices.Equal(now, append(was, "three.example.com")) {
		t.Errorf("the list was %v and is %v", was, now)
	}
	for action, n := range map[string]int{"allow": 1, "deny": 1, "always": 1} {
		if l := owner.audited("action=coding.access." + action); len(l) != n {
			t.Errorf("%s stands %d times in the audit log", action, len(l))
		}
	}
	// Who may answer may take back what anybody allowed, and nobody else may. What a model may decide is an admin's to say.
	for _, c := range []*client{viewer, stranger} {
		if f := c.fails(map[*client]int{viewer: 403, stranger: 404}[c], "", "POST", path+"/access/ask_1", say("revoke")); f.Status == 409 {
			t.Error("who may not answer is told what is open")
		}
	}
	if editor.ok("POST", path+"/access/ask_1", say("revoke"), &said); said.State != coding.AccessDenied || !said.TakenBack {
		t.Errorf("%+v", said)
	}
	editor.fails(409, "conflict", "POST", path+"/access/ask_1", say("revoke"))
	if l := owner.audited("action=coding.access.revoke"); len(l) != 1 {
		t.Errorf("taken back stands %d times in the audit log", len(l))
	}
	manager, _ := h.member(owner, p, "max@example.com", domain.ProjectOwner)
	for _, key := range []string{"mode", "instance", "model", "instructions", "model_max"} {
		at, v := "/v1/config/project/coding.access."+key+"?id="+p.Project.ID, map[string]any{"value": map[string]any{"mode": "model", "model_max": 9}[key]}
		if v["value"] == nil {
			v["value"] = "x"
		}
		for _, c := range []*client{viewer, editor, manager} {
			c.fails(403, "", "PUT", at, v)
		}
	}
	// An agent over MCP can list the questions of its own sandbox, and answer none.
	if said, err := owner.mcpAsks("tools=operations&groups=all", "answer-coding-access", map[string]any{"id": "code_1", "askId": "ask_1", "answer": "allow"}); !strings.Contains(fmt.Sprint(err), "no tool") {
		t.Errorf("over MCP: %s, %v", said, err)
	}
	if said := owner.mcp("tools=operations&groups=all", "list-coding-access", map[string]any{"id": "code_1"}); !strings.Contains(said, "two.example.com") {
		t.Errorf("over MCP: %s", said)
	}
}

// Names that lead to this Kild, which no sandbox may ask for.
func TestCodingOwnNames(t *testing.T) {
	h := newHarness(t)
	h.set("server.public_url", "https://kild.example.net")
	h.set("ui.forms.domains.base", "apps.example.org")
	for host, own := range map[string]bool{"kild.example.net": true, "apps.example.org": true, "shop.apps.example.org": true, "example.net": false, "notapps.example.org": false, "example.com": false} {
		if got := h.api.CodingOwnName(host); got != own {
			t.Errorf("%s: %v", host, got)
		}
	}
}
