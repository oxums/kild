package api_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lu2000luk/kild/core/ai/gateway"
	"github.com/lu2000luk/kild/core/coding"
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
