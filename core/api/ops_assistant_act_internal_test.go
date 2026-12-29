package api

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/assistant"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

// actFixture: one project with a plain environment and a protected one,
// each with a service "api" that is not running.
func actFixture(t *testing.T) (*Server, *assistantTools, map[bool]string, map[bool]string) {
	t.Helper()
	s, st := newInternal(t)
	ctx := context.Background()
	ws := &domain.Workspace{Name: "Team"}
	must(t, st.CreateWorkspace(ctx, ws, ""))
	pr := &domain.Project{WorkspaceID: ws.ID, Name: "shop"}
	must(t, st.CreateProject(ctx, pr))
	envs, res := map[bool]string{}, map[bool]string{}
	for _, prod := range []bool{false, true} {
		doc := domain.NewDocument()
		id := "res_api_staging"
		name := "staging"
		if prod {
			id, name = "res_api_prod", "production"
		}
		doc.Resources[id] = &domain.Resource{Kind: domain.KindService, Name: "api"}
		e := &domain.Environment{ProjectID: pr.ID, Name: name, Protected: prod}
		must(t, st.CreateEnvironment(ctx, e, doc))
		envs[prod], res[prod] = e.ID, id
	}
	p := &auth.Principal{User: &domain.User{ID: "usr_me", Name: "Me", Role: domain.InstanceOwner}}
	return s, &assistantTools{s: s, p: p, ids: append(slices.Clone(assistantActs), assistantConfirm...), pr: pr}, envs, res
}

func actCall(t *testing.T, tools *assistantTools, name, input string) (string, bool) {
	t.Helper()
	return tools.Call(context.Background(), "conv_test", callBlock(name, input))
}

func mustArgs(t *testing.T, op *opTool, input string) map[string]json.RawMessage {
	t.Helper()
	in, _, err := callArgs(op, json.RawMessage(input))
	must(t, err)
	return in
}

func callBlock(name, input string) *aiv1.Block {
	return &aiv1.Block{Id: "toolu_" + name, Name: name, Input: []byte(input)}
}

// Outside production a lifecycle action runs at once (here it reaches the
// handler, which answers that nothing runs); in production it becomes an
// approval card bound to the exact call, single use.
func TestAssistantActTiers(t *testing.T) {
	s, tools, _, res := actFixture(t)
	ctx := context.Background()
	as := s.aiState().assistant

	out, isErr := actCall(t, tools, "restart-resource", `{"id":"`+res[false]+`"}`)
	if !isErr || !strings.Contains(out, "Not running") {
		t.Fatalf("staging restart should run directly: %v %s", isErr, out)
	}
	if list, _ := as.Approvals(ctx, "usr_me", ""); len(list) != 0 {
		t.Fatalf("no approval outside production, got %d", len(list))
	}

	out, isErr = actCall(t, tools, "restart-resource", `{"id":"`+res[true]+`"}`)
	var pending struct{ Status, ApprovalID string }
	if isErr || json.Unmarshal([]byte(out), &pending) != nil || pending.Status != "awaiting_approval" {
		t.Fatalf("production restart should wait for approval: %v %s", isErr, out)
	}
	a, err := as.Approval(ctx, "usr_me", pending.ApprovalID)
	if err != nil || a.State != assistant.ApprovalPending || !a.Production || a.Operation != "restart-resource" || a.Title != "Restart api" {
		t.Fatalf("approval %+v %v", a, err)
	}
	if _, err := as.Approval(ctx, "usr_other", a.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("someone else's approval must not be found: %v", err)
	}
	if _, err := as.Decide(ctx, "usr_other", a.ID, true, s.runApproved(tools.p, nil)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("someone else cannot approve it: %v", err)
	}

	got, err := as.Decide(ctx, "usr_me", a.ID, true, s.runApproved(tools.p, nil))
	if err != nil || got.State != assistant.ApprovalFailed || !strings.Contains(got.Result, "Not running") {
		t.Fatalf("approve should run the exact call as the user: %+v %v", got, err)
	}
	if _, err := as.Decide(ctx, "usr_me", a.ID, true, s.runApproved(tools.p, nil)); !errors.Is(err, store.ErrConflict) || !errors.Is(err, assistant.ErrApprovalUsed) {
		t.Fatalf("an approval runs once: %v", err)
	}
	if o := as.Outcomes(ctx, "usr_me", "conv_test"); !strings.Contains(o, "Restart api") || !strings.Contains(o, "failed") {
		t.Fatalf("outcome for the model: %q", o)
	}
	if o := as.Outcomes(ctx, "usr_me", "conv_test"); o != "" {
		t.Fatalf("an outcome is told once: %q", o)
	}

	// assistant.approvals.everywhere makes staging ask too.
	must(t, s.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "assistant.approvals.everywhere", true, ""))
	if out, _ := actCall(t, tools, "wake-resource", `{"id":"`+res[false]+`"}`); !strings.Contains(out, "awaiting_approval") {
		t.Fatalf("everywhere: %s", out)
	}
}

func TestAssistantApprovalExpiryAndDeny(t *testing.T) {
	s, tools, envs, res := actFixture(t)
	ctx := context.Background()
	as := s.aiState().assistant
	now := time.Now()
	as.Now = func() time.Time { return now }

	out, _ := actCall(t, tools, "sleep-resource", `{"id":"`+res[true]+`"}`)
	var p struct{ ApprovalID string }
	must(t, json.Unmarshal([]byte(out), &p))
	now = now.Add(11 * time.Minute) // assistant.approvals.ttl is 10 min
	a, _ := as.Approval(ctx, "usr_me", p.ApprovalID)
	if a.State != assistant.ApprovalExpired {
		t.Fatalf("state %s, want expired", a.State)
	}
	ran := false
	if _, err := as.Decide(ctx, "usr_me", a.ID, true, func(context.Context, *assistant.Approval) (string, bool) { ran = true; return "", false }); !errors.Is(err, assistant.ErrApprovalExpired) || ran {
		t.Fatalf("an expired approval never runs: %v ran=%v", err, ran)
	}

	// A coding task always asks, even outside production; deny runs nothing.
	out, _ = actCall(t, tools, "create-coding-task", `{"id":"`+envs[false]+`","body":{"title":"fix checkout","prompt":"null check","headless":true}}`)
	must(t, json.Unmarshal([]byte(out), &p))
	got, err := as.Decide(ctx, "usr_me", p.ApprovalID, false, func(context.Context, *assistant.Approval) (string, bool) { ran = true; return "", false })
	if err != nil || got.State != assistant.ApprovalDenied || ran || got.Title != "Start a coding task: fix checkout" {
		t.Fatalf("deny: %+v %v ran=%v", got, err, ran)
	}
}

// Commands that need a terminal are refused before anything is asked or run.
func TestAssistantExecRefusesInteractive(t *testing.T) {
	s, tools, _, res := actFixture(t)
	for _, cmd := range []string{"vim /etc/hosts", "psql", "FOO=1 sudo top", "less app.log | head"} {
		out, isErr := actCall(t, tools, "exec-resource", `{"id":"`+res[true]+`","command":"`+cmd+`"}`)
		if !isErr || !strings.Contains(out, "terminal") {
			t.Errorf("%s: want a refusal, got %v %s", cmd, isErr, out)
		}
	}
	if list, _ := s.aiState().assistant.Approvals(context.Background(), "usr_me", ""); len(list) != 0 {
		t.Fatalf("refused commands ask for nothing, got %d approvals", len(list))
	}
	for _, argv := range [][]string{{"psql", "-c", "select 1"}, {"top", "-b", "-n", "1"}, {"python", "manage.py", "check"}, {"ls", "-la"}} {
		if msg := interactive(s.cfg, argv); msg != "" {
			t.Errorf("%v should be allowed: %s", argv, msg)
		}
	}
	// The timeout is capped at assistant.exec.timeout.
	in := mustArgs(t, s.opTools()["exec-resource"], `{"id":"x","body":{"command":"ls","timeoutMs":99999999}}`)
	args, why := execCheck(s.cfg, config.Instance, in)
	if why != "" || !strings.Contains(string(args), `"timeoutMs":60000`) {
		t.Fatalf("args %s (%s)", args, why)
	}
}

// The card and the checks read the arguments that run: a second id in the body, which the call would ignore, changes nothing.
func TestAssistantActSeesWhatRuns(t *testing.T) {
	s, tools, envs, res := actFixture(t)
	for op, ids := range map[string]map[bool]string{"restart-resource": res, "sleep-environment": envs} {
		if out, _ := actCall(t, tools, op, `{"id":"`+ids[true]+`","body":{"id":"`+ids[false]+`"}}`); !strings.Contains(out, "awaiting_approval") {
			t.Errorf("%s in production without a card: %s", op, out)
		}
	}
	list, err := s.aiState().assistant.Approvals(t.Context(), "usr_me", "")
	must(t, err)
	for _, a := range list {
		if strings.Contains(string(a.Input), res[false]) || strings.Contains(string(a.Input), envs[false]) {
			t.Errorf("the stored call: %s", a.Input)
		}
	}
	if _, _, err := callArgs(s.opTools()["update-monitor"], json.RawMessage(`{"id":"p","monitorId":"m","body":{"threshold":80,"Threshold":0}}`)); err == nil {
		t.Error("one field twice")
	}
	in, run, err := callArgs(s.opTools()["update-monitor"], json.RawMessage(`{"id":"p","monitorId":"m","threshold":80,"body":{"id":"mon_1","enabled":true}}`))
	if err != nil || string(run) != `{"body":{"enabled":true,"id":"mon_1"},"id":"p","monitorId":"m"}` || in["threshold"] != nil || argString(in, "id") != "p" {
		t.Errorf("%v %s %v", in, run, err)
	}
}

// A user without access to the environment gets an error, not an approval.
func TestAssistantActChecksAccess(t *testing.T) {
	s, tools, _, res := actFixture(t)
	tools.p = &auth.Principal{User: &domain.User{ID: "usr_stranger", Role: domain.InstanceUser}}
	if out, isErr := actCall(t, tools, "restart-resource", `{"id":"`+res[true]+`"}`); !isErr || strings.Contains(out, "awaiting_approval") {
		t.Fatalf("a stranger: %v %s", isErr, out)
	}
	if !assistantMay(s.opTools()["exec-resource"], "exec-resource") || assistantMay(s.opTools()["apply-changeset"], "apply-changeset") {
		t.Fatal("exec-resource is an action tool; apply-changeset never is")
	}
	// Actions run with the user's own scopes, not the stage-only credential.
	editor := domain.Roles{Project: domain.ProjectEditor}
	proj := authz.Resource{Kind: authz.KindProject, ID: "prj_x"}
	if !authz.Decide(editor, assistantPrincipal(tools.p, "c", "restart-resource"), authz.Edit, proj) {
		t.Fatal("restart-resource runs with the user's permissions")
	}
}

func TestExecOutputCaps(t *testing.T) {
	var got strings.Builder
	tee := capTee(func(s string) { got.WriteString(s) }, 10)
	tee("stdout", []byte("123456"))
	tee("stdout", []byte("789012345"))
	tee("stderr", []byte("more"))
	if !strings.HasPrefix(got.String(), "1234567890\n… output cut at 10 bytes") || strings.Contains(got.String(), "more") {
		t.Fatalf("streamed %q", got.String())
	}
	if c := clipExec(strings.Repeat("x", 20), 10); !strings.HasPrefix(c, strings.Repeat("x", 10)+"\n… cut at 10 bytes") {
		t.Fatalf("clip %q", c)
	}
}

// The router rule tools (read the format, try a draft, read hits) are in the
// default list and allowed, even though try-router-rules is a POST: it only evaluates.
func TestAssistantRouterTools(t *testing.T) {
	s, _ := newInternal(t)
	def := strings.Split(assistant.SetTools.Get(s.cfg, config.Instance), ",")
	for _, id := range []string{"get-router-format", "try-router-rules", "router-rule-hits"} {
		if !slices.Contains(def, id) {
			t.Errorf("%s is not in assistant.tools by default", id)
		}
		if !assistantMay(s.opTools()[id], id) {
			t.Errorf("%s is not allowed for the assistant", id)
		}
	}
	if assistantMay(s.opTools()["set-maintenance"], "set-maintenance") {
		t.Error("only reading and trying router rules is free, not changing the router")
	}
}
