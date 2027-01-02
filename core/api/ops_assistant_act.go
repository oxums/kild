package api

// The assistant's actions beyond read and stage (D158): lifecycle actions
// and commands run with the user's own permissions outside protected
// environments; inside them, and for coding tasks always, the call becomes an
// approval card that runs only when the person clicks Approve. Applying a
// changeset stays out of reach (D106).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/assistant"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/sandbox"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

var (
	setAssistantExecTimeout = config.NewDuration("assistant.exec.timeout", time.Minute, config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment),
		config.UnitOf("ms"), config.Range(1000, 3_600_000), config.StepOf(1000), config.GroupOf("AI"),
		config.Desc("Assistant command timeout", "A command the assistant runs (in a sandbox or a service's replica) is stopped after this long unless it asks for less. The assistant cannot ask for more."))
	setAssistantExecMax = config.NewInt("assistant.exec.max_output_bytes", 32<<10, config.Range(1024, 4<<20), config.UnitOf("B"), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Assistant command output", "How much of a command's output the assistant streams into the tool row and reads back. Longer output is cut (the model is told so)."))
	setAssistantFullScreen = config.NewString("assistant.exec.interactive_programs", "vi,vim,nvim,nano,emacs,pico,less,more,most,htop,btop,tmux,screen,watch,man,mc",
		config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Programs that need a terminal", "Comma-separated programs the assistant may never start: editors, pagers and full-screen programs need a terminal it does not have."))
	setAssistantREPLs = config.NewString("assistant.exec.repl_programs", "sh,bash,ash,zsh,dash,fish,python,python3,node,irb,ruby,php,psql,mysql,mariadb,redis-cli,mongosh,mongo,sqlite3,top,ssh,telnet,ftp",
		config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Programs that wait for input", "Comma-separated shells, clients and REPLs the assistant may start only with something to do (psql -c, python script.py, top -b -n 1): alone they would wait for input that never comes."))
)

// The assistant's action tiers: assistantActs run free outside protected
// environments and need an approval card inside them; assistantConfirm
// always need one.
var (
	assistantActs = []string{"restart-resource", "redeploy-resource", "rollback-deployment", "wake-resource", "sleep-resource", "act-rollout", "exec-sandbox", "exec-resource",
		"pause-resource", "resume-resource", "sleep-environment", "wake-environment", "take-volume-snapshot", "restore-volume-snapshot", "test-function", "update-issue"}
	assistantConfirm = append([]string{"create-coding-task"}, assistantManage...)
	assistantExecs   = []string{"exec-sandbox", "exec-resource"}
)

// actTarget is what an action acts on.
type actTarget struct {
	env     *domain.Environment // nil: it belongs to a project, or is a new one
	pr      *domain.Project     // nil: a new project
	title   string
	detail  string
	confirm string   // what a delete asks for
	shown   []string // arguments title and detail tell already; the card lists the others
	all     bool     // they tell all of them
}

// callArgs reads a tool call the way invokeOp runs it: path and query
// parameters from the top level alone, everything else from the body (toolBody).
// in has both side by side, for the target, the checks and the card; run is the
// call made of just those. What the card shows is so what runs, also when a
// call names a thing twice.
func callArgs(t *opTool, raw json.RawMessage) (in map[string]json.RawMessage, run json.RawMessage, err error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); len(raw) > 0 && err != nil {
		return nil, nil, fmt.Errorf("the arguments are not a JSON object: %w", err)
	}
	in = map[string]json.RawMessage{}
	out := map[string]json.RawMessage{}
	if b := toolBody(t, top); b != nil {
		var body map[string]json.RawMessage
		if err := json.Unmarshal(b, &body); err != nil {
			return nil, nil, fmt.Errorf("the body is not a JSON object: %w", err)
		}
		seen := map[string]string{} // encoding/json takes "Name" for name too
		for k := range body {
			if o, ok := seen[strings.ToLower(k)]; ok {
				return nil, nil, fmt.Errorf("the body has both %s and %s: send one", min(o, k), max(o, k))
			}
			seen[strings.ToLower(k)] = k
		}
		in = maps.Clone(body)
		out["body"], _ = json.Marshal(body)
	}
	for _, p := range t.params {
		delete(in, p.Name)
		if v, ok := top[p.Name]; ok && string(v) != "null" {
			in[p.Name], out[p.Name] = v, v
		}
	}
	run, err = json.Marshal(out)
	return in, run, err
}

func argString(in map[string]json.RawMessage, k string) string {
	var s string
	if json.Unmarshal(in[k], &s) != nil {
		return ""
	}
	return s
}

// actTargetOf resolves the environment an action touches (read access is
// enough here; the operation checks its own role when it runs).
func (s *Server) actTargetOf(ctx context.Context, p *auth.Principal, op string, in map[string]json.RawMessage) (*actTarget, error) {
	if t, err := s.manageTarget(ctx, p, op, in); t != nil || err != nil {
		return t, err
	}
	id := argString(in, "id")
	if id == "" {
		return nil, fmt.Errorf("id is required")
	}
	verb := map[string]string{"restart-resource": "Restart", "redeploy-resource": "Redeploy", "wake-resource": "Wake", "sleep-resource": "Put to sleep", "exec-resource": "Run a command in",
		"pause-resource": "Pause", "resume-resource": "Resume", "test-function": "Run a test of"}
	switch op {
	case "rollback-deployment":
		d, err := s.deployment(ctx, p, authz.Read, id)
		if err != nil {
			return nil, err
		}
		e, pr, err := s.Authz.Env(ctx, p, authz.Read, d.EnvironmentID)
		if err != nil {
			return nil, err
		}
		name := d.ResourceID
		if head, err := s.st.GetRevision(ctx, e.ID, 0); err == nil && head.Document.Resources[d.ResourceID] != nil {
			name = head.Document.Resources[d.ResourceID].Name
		}
		return &actTarget{env: e, pr: pr, title: "Roll " + name + " back", detail: "To " + deploymentView(d).Title + " (" + d.ID + ")"}, nil
	case "act-rollout": // a release's promote, pause, abort or switch (ops_release.go, D196)
		d, err := s.deployment(ctx, p, authz.Read, id)
		if err != nil {
			return nil, err
		}
		e, pr, err := s.Authz.Env(ctx, p, authz.Read, d.EnvironmentID)
		if err != nil {
			return nil, err
		}
		name := d.ResourceID
		if head, err := s.st.GetRevision(ctx, e.ID, 0); err == nil && head.Document.Resources[d.ResourceID] != nil {
			name = head.Document.Resources[d.ResourceID].Name
		}
		act := argString(in, "action")
		return &actTarget{env: e, pr: pr, shown: []string{"action"}, title: upperFirst(strings.ReplaceAll(act, "-", " ")) + " the release of " + name, detail: "Deployment " + d.ID}, nil
	case "exec-sandbox":
		sb, e, pr, err := s.sandboxAccess(ctx, p, authz.Read, id)
		if err != nil {
			return nil, err
		}
		return &actTarget{env: e, pr: pr, all: true, title: "Run a command in sandbox " + sb.Name}, nil
	case "create-coding-task":
		e, pr, err := s.Authz.Env(ctx, p, authz.Read, id)
		if err != nil {
			return nil, err
		}
		t := argString(in, "title")
		if t == "" {
			t = "a fix"
		}
		return &actTarget{env: e, pr: pr, shown: []string{"title", "prompt"}, title: "Start a coding task: " + t, detail: argString(in, "prompt")}, nil
	}
	e, pr, _, r, err := s.resource(ctx, p, authz.Read, id)
	if err != nil {
		return nil, err
	}
	return &actTarget{env: e, pr: pr, all: op == "exec-resource", title: verb[op] + " " + r.Name}, nil
}

// execCheck refuses a command that needs a terminal, saying why and what to
// run instead, and caps its timeout at assistant.exec.timeout. It returns the
// arguments to send.
func execCheck(cfg *config.Resolver, chain config.Chain, in map[string]json.RawMessage) (json.RawMessage, string) {
	cmd := strings.TrimSpace(argString(in, "command"))
	var argv []string
	if cmd != "" {
		argv = strings.Fields(cmd)
	} else if json.Unmarshal(in["args"], &argv) != nil || len(argv) == 0 {
		return nil, `Send the command as "command" (a shell line).`
	}
	if msg := interactive(cfg, argv); msg != "" {
		return nil, msg
	}
	limit := setAssistantExecTimeout.Get(cfg, chain)
	var ms int64
	_ = json.Unmarshal(in["timeoutMs"], &ms)
	if ms <= 0 || time.Duration(ms)*time.Millisecond > limit {
		ms = limit.Milliseconds()
	}
	in["timeoutMs"], _ = json.Marshal(ms)
	out, _ := json.Marshal(in)
	return out, ""
}

// interactive says why argv needs a terminal ("" when it does not). It looks
// at the first program of the line (after env assignments, sudo and the like).
func interactive(cfg *config.Resolver, argv []string) string {
	list := func(s string) []string { return strings.Split(strings.ReplaceAll(s, " ", ""), ",") }
	i := 0
	for i < len(argv) && (strings.Contains(argv[i], "=") || slices.Contains([]string{"sudo", "exec", "nice", "nohup", "env", "time"}, argv[i])) {
		i++
	}
	if i >= len(argv) {
		return ""
	}
	prog := path.Base(argv[i])
	rest := 0
	for _, a := range argv[i+1:] {
		if a == "|" || a == "&&" || a == ";" || a == "||" {
			break
		}
		rest++
	}
	why := " Commands run without a terminal and with stdin closed, so it would hang or print nothing useful."
	switch {
	case slices.Contains(list(setAssistantFullScreen.Get(cfg, config.Instance)), prog):
		return prog + " needs a terminal (an editor, pager or full-screen program) and cannot run here." + why +
			" Use a non-interactive equivalent (cat, head, sed -n, grep, ps aux, top -b -n 1), or ask the user to open the Shell tab (assistant.exec.interactive_programs)."
	case rest == 0 && slices.Contains(list(setAssistantREPLs.Get(cfg, config.Instance)), prog):
		return prog + " with nothing to do waits for input." + why +
			" Give it the work on the command line (sh -c '…', psql -c 'select 1', python -c '…', redis-cli PING, top -b -n 1) (assistant.exec.repl_programs)."
	}
	return ""
}

// act runs, or asks approval for, one action tool call.
func (t *assistantTools) act(ctx context.Context, convID string, call *aiv1.Block, op *opTool) (string, bool) {
	in, args, err := callArgs(op, call.Input)
	if err != nil {
		return err.Error(), true
	}
	tg, err := t.s.actTargetOf(ctx, t.p, call.Name, in)
	if err != nil {
		var pr *Problem
		if errors.As(t.s.fail(err), &pr) {
			return pr.Title + ": " + pr.Detail, true
		}
		return err.Error(), true
	}
	var chain config.Chain
	var projectID, envID, envName string
	protected := false
	if tg.pr != nil {
		projectID = tg.pr.ID
		chain = config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: tg.pr.WorkspaceID}, {Scope: config.ScopeProject, ID: tg.pr.ID}}
	}
	if tg.env != nil {
		chain = t.s.envChain(ctx, tg.env)
		envID, envName, protected = tg.env.ID, tg.env.Name, tg.env.Protected
	}
	if !tg.all {
		tg.detail = strings.TrimPrefix(tg.detail+"\n"+restText(in, tg.shown), "\n")
		tg.detail = strings.TrimSuffix(tg.detail, "\n")
	}
	if tg.confirm != "" {
		args = withConfirm(args, tg.confirm)
	}
	if slices.Contains(assistantExecs, call.Name) {
		checked, why := execCheck(t.s.cfg, chain, in)
		if why != "" {
			return why, true
		}
		args, tg.detail = checked, strings.TrimSpace(argString(in, "command"))
		if tg.detail == "" {
			var argv []string
			_ = json.Unmarshal(in["args"], &argv)
			tg.detail = strings.Join(argv, " ")
		}
	}
	reason := ""
	switch {
	case op.method == http.MethodDelete && call.Name != "unsilence-monitor":
		reason = "It can't be undone."
	case slices.Contains(assistantManage, call.Name):
		reason = "It has no draft: it changes at once."
	case slices.Contains(assistantConfirm, call.Name):
		reason = "Starting a coding task spends tokens and a sandbox, so it always asks."
	case call.Name == "redeploy-resource" && len(in["confirm"]) > 0 && string(in["confirm"]) != "false": // what the answer 428 asks for (buildOn)
		reason = "It builds on a machine that is for services only."
	case protected:
		reason = envName + " is a protected environment."
	case assistant.SetApproveEverywhere.Get(t.s.cfg, chain):
		reason = "assistant.approvals.everywhere is on."
	}
	if reason != "" {
		a, err := t.s.aiState().assistant.Propose(ctx, chain, &assistant.Approval{UserID: t.p.User.ID, ConversationID: convID, ToolID: call.Id, Operation: call.Name,
			Input: args, Title: tg.title, Detail: tg.detail, Reason: reason, ProjectID: projectID, EnvironmentID: envID, EnvironmentName: envName, Production: protected})
		if err != nil {
			return "Could not ask for approval: " + err.Error(), true
		}
		out, _ := json.Marshal(map[string]any{"status": "awaiting_approval", "approvalId": a.ID, "expiresAt": a.ExpiresAt, "reason": reason,
			"message": "The user sees an approval card for exactly this call. Stop here: tell them what it does and why, and do not call it again. The outcome arrives in a later message's context block."})
		return string(out), false
	}
	tee := ai.ToolOutput(ctx)
	if slices.Contains(assistantExecs, call.Name) && tee != nil {
		ctx = sandbox.WithOutput(ctx, capTee(tee, setAssistantExecMax.Get(t.s.cfg, chain)))
	}
	res, isErr := t.s.runAct(ctx, assistantPrincipal(t.p, convID, call.Name), t.outer, convID, op, args, call.Name)
	if slices.Contains(assistantExecs, call.Name) {
		res = clipExec(res, setAssistantExecMax.Get(t.s.cfg, chain))
	}
	return res, isErr
}

// capTee passes output on until max bytes, then once says it stopped.
func capTee(tee func(string), maxBytes int) func(string, []byte) {
	sent := 0
	return func(_ string, b []byte) {
		if sent >= maxBytes {
			return
		}
		if room := maxBytes - sent; len(b) > room {
			b = b[:room]
			tee(string(b) + fmt.Sprintf("\n… output cut at %d bytes (assistant.exec.max_output_bytes)\n", maxBytes))
			sent = maxBytes
			return
		}
		sent += len(b)
		tee(string(b))
	}
}

func clipExec(res string, maxBytes int) string {
	if len(res) <= maxBytes {
		return res
	}
	return res[:maxBytes] + fmt.Sprintf("\n… cut at %d bytes (assistant.exec.max_output_bytes): ask for less output (head, tail, grep).", maxBytes)
}

// runAct invokes an action operation as p and audits it.
func (s *Server) runAct(ctx context.Context, p *auth.Principal, outer *http.Request, convID string, op *opTool, args json.RawMessage, name string) (string, bool) {
	ua := "Kild assistant (conversation " + convID + ")"
	if outer != nil {
		ua += "; " + outer.UserAgent()
	}
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	code, body, err := s.invokeOp(ctx, p, outer, ua, op, args)
	if err != nil {
		return err.Error(), true
	}
	e := audit.Entry{Action: "assistant.tool", TargetKind: "conversation", TargetID: convID, TargetName: name,
		Meta: map[string]any{"operation": name, "status": code, "method": op.method, "path": op.path}}
	if err := audit.RecordWith(context.WithoutCancel(ctx), s.cfg, s.st, e); err != nil {
		s.log.Warn("audit", "action", e.Action, "err", err)
	}
	res := opResult(code, body, 1<<30)
	return forModel(res.Text), res.IsError
}

// runApproved runs an approved action as the person who clicked, with their
// own permissions (not the assistant's credential).
func (s *Server) runApproved(p *auth.Principal, outer *http.Request) func(context.Context, *assistant.Approval) (string, bool) {
	return func(ctx context.Context, a *assistant.Approval) (string, bool) {
		op := s.opTools()[a.Operation]
		if op == nil {
			return "The operation " + a.Operation + " no longer exists in this Kild.", true
		}
		// A change replaces what is there, and a build list says where code is built: only if that is still what the card showed.
		if strings.HasPrefix(a.Operation, "update-") || strings.HasSuffix(a.Operation, "-build-list") {
			in, _, err := callArgs(op, a.Input)
			if err != nil {
				return err.Error(), true
			}
			if tg, err := s.actTargetOf(ctx, p, a.Operation, in); err != nil || tg.title != a.Title || tg.detail != a.Detail {
				return "Not done: it was changed or deleted after this card was made. Read it again and ask again.", true
			}
		}
		return s.runAct(ctx, p, outer, a.ConversationID, op, a.Input, a.Operation)
	}
}

// ApprovalList is a conversation's approvals.
type ApprovalList struct {
	Items []*assistant.Approval `json:"items"`
}

func (s *Server) registerAssistantApprovals() {
	tags := []string{"Assistant"}
	st := s.aiState()
	huma.Register(s.api, huma.Operation{OperationID: "list-assistant-approvals", Method: http.MethodGet, Path: "/v1/assistant/conversations/{id}/approvals", Tags: tags,
		Summary: "A conversation's approval cards", Description: "Actions the assistant asked you to approve in this conversation, oldest first, with their state (pending, running, done, failed, denied, expired) and what they answered."},
		func(ctx context.Context, in *idPath) (*struct{ Body ApprovalList }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := st.assistant.Get(ctx, p.User.ID, in.ID); err != nil {
				return nil, s.fail(err)
			}
			items, err := st.assistant.Approvals(ctx, p.User.ID, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if items == nil {
				items = []*assistant.Approval{}
			}
			return &struct{ Body ApprovalList }{ApprovalList{Items: items}}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "get-assistant-approval", Method: http.MethodGet, Path: "/v1/assistant/approvals/{id}", Tags: tags,
		Summary: "Get an approval card"},
		func(ctx context.Context, in *idPath) (*struct{ Body *assistant.Approval }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			a, err := st.assistant.Approval(ctx, p.User.ID, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *assistant.Approval }{a}, nil
		})
	decide := func(approve bool) func(context.Context, *idPath) (*struct{ Body *assistant.Approval }, error) {
		return func(ctx context.Context, in *idPath) (*struct{ Body *assistant.Approval }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			outer, _ := ctx.Value(reqKey{}).(*http.Request)
			a, err := st.assistant.Decide(ctx, p.User.ID, in.ID, approve, s.runApproved(p, outer))
			if err != nil {
				return nil, s.fail(err)
			}
			act := "assistant.approval.denied"
			if approve {
				act = "assistant.approval.approved"
			}
			e := audit.Entry{Action: act, TargetKind: "conversation", TargetID: a.ConversationID, TargetName: a.Title, ProjectID: a.ProjectID,
				Meta: map[string]any{"approval": a.ID, "operation": a.Operation, "environmentId": a.EnvironmentID, "production": a.Production, "state": a.State}}
			if err := audit.RecordWith(context.WithoutCancel(ctx), s.cfg, s.st, e); err != nil {
				s.log.Warn("audit", "action", act, "err", err)
			}
			return &struct{ Body *assistant.Approval }{a}, nil
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "approve-assistant-action", Method: http.MethodPost, Path: "/v1/assistant/approvals/{id}/approve", Tags: tags,
		Summary: "Approve an action the assistant asked for",
		Description: "Runs the exact operation and arguments of the card once, as you, with your own permissions, and answers the card with what it returned. " +
			"409 when it already ran, was denied or expired (assistant.approvals.ttl): ask the assistant again."}, decide(true))
	huma.Register(s.api, huma.Operation{OperationID: "deny-assistant-action", Method: http.MethodPost, Path: "/v1/assistant/approvals/{id}/deny", Tags: tags,
		Summary: "Decline an action the assistant asked for", Description: "Nothing runs; the assistant hears it with your next message."}, decide(false))
}
