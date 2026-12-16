package parity

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// P3 AI (docs/10, ai agent; D105–D108): the assistant stages but can never
// apply, a stage-scoped token is refused apply over HTTP and over MCP, and a
// headless coding task opens a pull request whose preview environment
// deploys. ai/fake replays scripted tool calls and g/fake stands in for the
// forge, so no model API or GitHub is called. Public API only.

type assistantView struct {
	ID    string
	Items []struct {
		Role, Text string
		Tools      []struct {
			Name, Result string
			IsError      bool
		}
	}
}

func stagedPostgres(t *testing.T, c *client, p project) bool {
	t.Helper()
	code, _, body, err := c.raw("GET", p.envPath()+"/changeset", nil)
	if err != nil || code == 204 {
		return false
	}
	var cs changeset
	_ = json.Unmarshal(body, &cs)
	for _, ch := range cs.Changes {
		if ch.Op == "create" && strings.Contains(strings.ToLower(ch.Summary), "postgres") {
			return true
		}
	}
	return false
}

func TestAIAssistantStagesNeverApplies(t *testing.T) {
	c := item(t, "ai.assistant-changeset")
	p := newProject(t, c)
	before := headRevision(t, c, p.Env)

	var st struct {
		Assistant bool
		Provider  string
		Problem   string
	}
	c.ok(t, "GET", "/v1/ai/status?environmentId="+p.Env, nil, &st)
	if !st.Assistant || st.Provider == "" || st.Problem != "" {
		t.Fatalf("ai status %+v: want the assistant on with ai/fake", st)
	}

	var v assistantView
	c.ok(t, "POST", "/v1/assistant/messages", map[string]any{"environmentId": p.Env, "text": "Please add a database for the app."}, &v)
	var tools []string
	staged, refused := false, false
	for _, it := range v.Items {
		for _, tc := range it.Tools {
			tools = append(tools, fmt.Sprintf("%s(error=%v)", tc.Name, tc.IsError))
			staged = staged || (tc.Name == "deploy-template" && !tc.IsError)
			refused = refused || (tc.Name == "apply-changeset" && tc.IsError)
		}
	}
	if !staged || !refused {
		t.Fatalf("tool calls %v: want deploy-template to stage and apply-changeset to be refused", tools)
	}
	if last := v.Items[len(v.Items)-1]; last.Role != "assistant" || !strings.Contains(last.Text, "can't apply") {
		t.Fatalf("last item %+v", last)
	}

	// The change waits in the owner's draft for review; nothing was applied.
	if !stagedPostgres(t, c, p) {
		t.Fatal("the assistant's Postgres is not in the owner's draft changeset")
	}
	if after := headRevision(t, c, p.Env); after != before {
		t.Fatalf("head revision moved %d → %d: the assistant applied something", before, after)
	}

	// The conversation is kept, private to its author.
	var list struct{ Items []struct{ ID string } }
	c.ok(t, "GET", "/v1/assistant/conversations", nil, &list)
	found := false
	for _, it := range list.Items {
		found = found || it.ID == v.ID
	}
	if !found {
		t.Fatalf("conversation %s not listed: %+v", v.ID, list)
	}
	c.ok(t, "DELETE", "/v1/assistant/conversations/"+v.ID, nil, nil)
}

func mcpCall(t *testing.T, c *client, method, name string, params map[string]any) map[string]any {
	t.Helper()
	headers := []string{"MCP-Protocol-Version: 2026-07-28", "Mcp-Method: " + method}
	if name != "" {
		headers = append(headers, "Mcp-Name: "+name)
	}
	code, _, body, err := c.raw("POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}, headers...)
	if err != nil || code != 200 {
		t.Fatalf("MCP %s: %d %s %v", method, code, body, err)
	}
	var out struct {
		Result map[string]any
		Error  map[string]any
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Error != nil {
		t.Fatalf("MCP %s: %s", method, body)
	}
	return out.Result
}

func TestAIStageScopeCannotApply(t *testing.T) {
	c := item(t, "ai.stage-scope")
	p := newProject(t, c)
	before := headRevision(t, c, p.Env)
	var tok struct{ Secret string }
	c.ok(t, "POST", "/v1/me/tokens", map[string]any{"type": "pat", "name": "agent", "scopes": []string{"read", "stage"},
		"expiresAt": time.Now().Add(time.Hour)}, &tok)
	agent := c.withToken(tok.Secret)

	// It stages…
	agent.ok(t, "POST", p.envPath()+"/templates/deploy", map[string]any{"templateId": "postgres"}, nil)
	if !stagedPostgres(t, c, p) {
		t.Fatal("the stage-scoped token's change is not in the owner's draft")
	}
	// …but never applies, over HTTP…
	agent.fails(t, 403, "forbidden", "POST", p.envPath()+"/changeset/apply", map[string]any{"deploy": true})

	// …or over MCP.
	disc := mcpCall(t, agent, "server/discover", "", nil)
	if disc["resultType"] != "complete" {
		t.Fatalf("server/discover: %v", disc)
	}
	list := mcpCall(t, agent, "tools/list", "", nil)
	names := map[string]bool{}
	for _, tl := range list["tools"].([]any) {
		names[tl.(map[string]any)["name"].(string)] = true
	}
	if !names["stage-change"] || !names["apply-changeset"] || names["create-token"] {
		t.Fatalf("MCP tools: want stage-change and apply-changeset, never token tools; got %d tools", len(names))
	}
	res := mcpCall(t, agent, "tools/call", "apply-changeset", map[string]any{"name": "apply-changeset", "arguments": map[string]any{"id": p.Env, "body": map[string]any{"deploy": true}}})
	text := fmt.Sprint(res["content"])
	if res["isError"] != true || !strings.Contains(text, "403") {
		t.Fatalf("MCP apply-changeset with a stage-scoped token: %v", res)
	}
	if after := headRevision(t, c, p.Env); after != before {
		t.Fatalf("head revision moved %d → %d", before, after)
	}

	// The owner applies it.
	p.apply(t, false, "reviewed")
}

type codingTask struct {
	ID, State, Message, Branch, Repository string
	Changed                                []string
	PullRequest                            *struct {
		Number int
		Commit string
	}
}

func TestAICodingTaskOpensPRWithPreview(t *testing.T) {
	c := item(t, "ai.coding-task-pr")
	p, _ := previewProject(t, c, "docs")

	var task codingTask
	c.ok(t, "POST", p.envPath()+"/coding-tasks", map[string]any{"prompt": "Add a health endpoint that answers ok.", "repository": "acme/docs", "headless": true}, &task)
	eventually(t, func() string { return "the coding task never finished: " + task.State + " " + task.Message }, func() bool {
		var v struct{ Task codingTask }
		c.ok(t, "GET", "/v1/coding-tasks/"+task.ID, nil, &v)
		task = v.Task
		return task.State == "done" || task.State == "failed"
	})
	if task.State != "done" || task.PullRequest == nil || task.PullRequest.Number == 0 || strings.Join(task.Changed, ",") != "health.js" {
		var v struct{ Events []map[string]any }
		c.ok(t, "GET", "/v1/coding-tasks/"+task.ID, nil, &v)
		t.Fatalf("task %+v: want done with a pull request changing health.js; transcript %v", task, v.Events)
	}

	// The forge tells Kild about the pull request; its preview environment deploys.
	n := task.PullRequest.Number
	hook := prHook(n, "opened", task.PullRequest.Commit, false, "docs")
	hook["ref"] = task.Branch
	envsHook(t, c, "pull_request", hook)
	pv := waitPreviews(t, c, p.ID, "a preview for the task's pull request", func(l []previewItem) bool { return len(l) == 1 && l[0].Number == n })[0]
	res := byName(project{ID: p.ID, Env: pv.EnvironmentID, c: c}.view(t))
	eventually(t, func() string { return "the preview's Web never deployed the task's commit" }, func() bool {
		d := pushDeployments(t, c, res["Web"].ID)
		return len(d) > 0 && d[0].State == "active" && d[0].CommitSha == task.PullRequest.Commit
	})
	var v struct{ PreviewEnvironmentID string }
	c.ok(t, "GET", "/v1/coding-tasks/"+task.ID, nil, &v)
	if v.PreviewEnvironmentID != pv.EnvironmentID {
		t.Fatalf("the task shows preview %q, want %q", v.PreviewEnvironmentID, pv.EnvironmentID)
	}
	c.ok(t, "DELETE", "/v1/coding-tasks/"+task.ID, nil, nil)
}
