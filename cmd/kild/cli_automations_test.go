package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/iac"
)

// Transcripts and events carry text from strangers: none of it steers the terminal.
func TestPlainText(t *testing.T) {
	got := plainText("ok\x1b[2J\x1b]0;owned\x07 a\u202eb\r\n\tc\x00")
	if got != "ok ab\n\tc" {
		t.Fatalf("%q", got)
	}
	if s := oneLine("a\n\n b", 10); s != "a b" {
		t.Fatalf("%q", s)
	}
}

func TestTriggerSays(t *testing.T) {
	name := func(id string) string { return map[string]string{"env_1": "production"}[id] }
	for want, tr := range map[string]apiTrigger{
		"when deployment.failed or alert.firing in production": {Type: "event", Events: []string{"deployment.failed", "alert.firing"}, Environments: []string{"env_1"}},
		"at 0 9 * * 1 (UTC)":             {Type: "schedule", Schedule: "0 9 * * 1"},
		"when a signed request comes in": {Type: "incoming"},
	} {
		if got := tr.says(name); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

// follows plays a task as the server answers for it, one look after the other, and returns what following it printed.
func follows(t *testing.T, since string, looks ...string) (*apiCodingTask, string) {
	t.Helper()
	n := 0
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(looks[min(n, len(looks)-1)]))
		n++
	})
	var b bytes.Buffer
	was, ewas := stdout, stderr
	stdout, stderr = &tw{w: &b, width: 100}, &tw{w: &b, width: 100}
	defer func() { stdout, stderr = was, ewas }()
	from, _ := time.Parse(time.RFC3339, since)
	got, err := followTask(context.Background(), c, "code_1", time.Millisecond, from)
	if err != nil || n != len(looks) {
		t.Fatalf("%v after %d looks", err, n)
	}
	return got, b.String()
}

// kild agent task run follows the task, also when the server drops old events, and stops where it stops moving.
func TestFollowTask(t *testing.T) {
	got, out := follows(t, "",
		`{"task":{"id":"code_1","state":"working","message":"Working."},"events":[{"type":"tool_call","tool":"look","at":"2026-12-28T12:00:01Z"},{"type":"tool_call","tool":"read","at":"2026-12-28T12:00:02Z"}]}`,
		`{"task":{"id":"code_1","state":"working","message":"Working."},"events":[{"type":"tool_call","tool":"read","at":"2026-12-28T12:00:02Z"},{"type":"tool_call","tool":"write","at":"2026-12-28T12:00:03Z"}]}`,
		`{"task":{"id":"code_1","state":"done","message":"Opened.","pullRequest":{"number":7,"url":"https://git.example.org/7"}},"events":[]}`)
	if got.State != "done" || got.PR == nil || got.PR.Number != 7 {
		t.Fatalf("%+v", got)
	}
	for _, once := range []string{"look", "read", "write", "Working.", "Opened."} {
		if strings.Count(out, once) != 1 {
			t.Errorf("%q is not there once in\n%s", once, out)
		}
	}
	for state, code := range map[string]string{"failed": "task_failed", "cancelled": "cancelled", "held": "", "done": "", "idle": ""} {
		err := taskEnd(&apiCodingTask{ID: "code_1", State: state, Message: "why"})
		if (err == nil) != (code == "") || err != nil && !strings.Contains(err.Error(), "coding task") {
			t.Errorf("%s: %v", state, err)
		}
	}
	var b bytes.Buffer
	was := stderr
	stderr = &tw{w: &b, width: 400}
	err := taskEnd(&apiCodingTask{State: "failed", Reason: "no_change", Message: "the agent changed no files"})
	if stderr = was; err != nil || !strings.Contains(b.String(), "No pull request: the agent changed no files") {
		t.Errorf("nothing to change is said, and is no failure: %v, %q", err, b.String())
	}
}

// A text that grows between two looks is printed whole, once.
func TestFollowTaskGrowingText(t *testing.T) {
	const first, call = `{"type":"text","text":"I will look at the log.","at":"2026-12-28T12:00:01Z"}`, `{"type":"tool_call","tool":"run","at":"2026-12-28T12:00:02Z"}`
	_, out := follows(t, "",
		`{"task":{"id":"code_1","state":"working"},"events":[{"type":"text","text":"I will","at":"2026-12-28T12:00:01Z"}]}`,
		`{"task":{"id":"code_1","state":"working"},"events":[`+first+`]}`,
		`{"task":{"id":"code_1","state":"working"},"events":[`+first+`,`+call+`,{"type":"text","text":"Fou","at":"2026-12-28T12:00:03Z"}]}`,
		`{"task":{"id":"code_1","state":"done"},"events":[`+first+`,`+call+`,{"type":"text","text":"Found it.","at":"2026-12-28T12:00:03Z"}]}`)
	if strings.Count(out, "I will") != 1 || !strings.Contains(out, "I will look at the log.") || !strings.Contains(out, "Found it.") || strings.Contains(out, "Fou\n") {
		t.Errorf("%q", out)
	}
}

// Only what comes after a message is printed, and how it failed is said once: by the command.
func TestFollowTaskSince(t *testing.T) {
	const old = `{"type":"text","text":"An old answer.","at":"2026-12-28T12:00:01Z"},{"type":"user","text":"And now?","at":"2026-12-28T12:00:05Z"}`
	got, out := follows(t, "2026-12-28T12:00:05Z",
		`{"task":{"id":"code_1","state":"working"},"events":[`+old+`,{"type":"tool_call","tool":"look","at":"2026-12-28T12:00:06Z"}]}`,
		`{"task":{"id":"code_1","state":"idle","message":"the key is not valid any more"},"events":[`+old+`,{"type":"tool_call","tool":"look","at":"2026-12-28T12:00:06Z"},{"type":"error","text":"the key is not valid any more","at":"2026-12-28T12:00:07Z"}]}`)
	if strings.Contains(out, "old answer") || strings.Count(out, "look") != 1 || strings.Contains(out, "not valid") {
		t.Errorf("%s", out)
	}
	if err := taskEnd(got); err == nil || !strings.Contains(err.Error(), "not valid") || !strings.Contains(err.(*cliError).Cmd, "kild agent task send code_1") {
		t.Errorf("%v", err)
	}
}

// A workspace from the terminal: a message, one that is read at once, a stop, and the pull request.
func TestAgentTaskChat(t *testing.T) {
	const at, post = "/v1/coding-tasks/code_1", "POST /v1/coding-tasks/code_1"
	idle := `{"id":"code_1","state":"idle","updatedAt":"2026-12-28T12:00:00Z"}`
	f := newFakeKild(t, map[string]http.HandlerFunc{
		post + "/messages":            rawReply(`{"id":"code_1","state":"working","updatedAt":"2026-12-28T12:00:00Z"}`),
		post + "/stop":                rawReply(idle),
		post + "/propose":             rawReply(`{"id":"code_1","state":"proposing","updatedAt":"2026-12-28T12:00:09Z"}`),
		"GET /v1/coding-tasks/code_2": rawReply(`{"task":{"id":"code_2","state":"failed"},"events":[],"queue":[{"id":"msg_1","text":"And the tests?"}]}`),
		"GET " + at: func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"task":{"id":"code_1","state":"idle","message":"Waiting for your next message, or Open pull request."},"events":[{"type":"text","text":"Before.","at":"2026-12-28T11:00:00Z"},{"type":"user","text":"Where is it?","at":"2026-12-28T12:00:02Z"},{"type":"text","text":"It is in login.go.","at":"2026-12-28T12:00:03Z"}],"queue":[{"id":"msg_1","text":"And the tests?"}]}`))
		},
	})
	out, err := runCmd(t, taskCommand(), f, false, "send", "code_1", "--now", "Where", "is it?")
	if err != nil || !strings.Contains(out, "> Where is it?\nIt is in login.go.") || strings.Contains(out, "Before.") || !strings.Contains(out, "kild agent task send code_1") {
		t.Errorf("%s %v", out, err)
	}
	if b := f.body(t, post+"/messages"); b["text"] != "Where is it?" || b["now"] != true {
		t.Errorf("sent %v", b)
	}
	if out, err = runCmd(t, taskCommand(), f, false, "send", "code_1", "--no-wait", "Go on"); err != nil || strings.Contains(out, "login.go") || !strings.Contains(out, "Sent") {
		t.Errorf("%s %v", out, err)
	}
	if out, err = runCmd(t, taskCommand(), f, false, "send", "code_1", "--now", "--no-wait"); err != nil || f.body(t, post+"/messages")["text"] != "" {
		t.Errorf("what waits, now: %s %v", out, err)
	}
	if _, err = runCmd(t, taskCommand(), f, false, "send", "code_1"); err == nil {
		t.Error("it sent nothing")
	}
	if out, err = runCmd(t, taskCommand(), f, false, "stop", "code_1"); err != nil || !strings.Contains(out, "waits already") {
		t.Errorf("%s %v", out, err)
	}
	if out, err = runCmd(t, taskCommand(), f, false, "show", "code_1"); err != nil || !strings.Contains(out, "Before.") || !strings.Contains(out, "And the tests?") || !strings.Contains(out, "not read") {
		t.Errorf("%s %v", out, err)
	}
	if out, err = runCmd(t, taskCommand(), f, false, "show", "code_2"); err != nil || !strings.Contains(out, "not sent") || !strings.Contains(out, "And the tests?") {
		t.Errorf("%s %v", out, err)
	}
	if _, err = runCmd(t, taskCommand(), f, false, "pr", "code_1"); err != nil || f.count(post+"/propose") != 1 {
		t.Errorf("%v", err)
	}
	for reason, cmd := range map[string]string{"": "kild agent task pr code_1", "no_change": "kild agent task send code_1 \"…\""} { // it does not open, and the agent was not asked
		f := newFakeKild(t, map[string]http.HandlerFunc{
			post + "/propose": rawReply(`{"id":"code_1","state":"proposing","updatedAt":"2026-12-28T12:00:09Z"}`),
			"GET " + at:       rawReply(`{"task":{"id":"code_1","state":"idle","message":"the forge is away","reason":"` + reason + `"},"events":[{"type":"error","code":"pull_request","text":"the forge is away","at":"2026-12-28T12:00:12Z"}]}`),
		})
		_, err := runCmd(t, taskCommand(), f, false, "pr", "code_1")
		if e := (*cliError)(nil); !errors.As(err, &e) || e.What != "The pull request did not open" || e.Why != "the forge is away" || e.Cmd != cmd {
			t.Errorf("%s: %+v", reason, err)
		}
	}
}

func TestAgentTaskCommand(t *testing.T) {
	for _, path := range [][]string{{"agent", "task", "run"}, {"agent", "task", "send"}, {"agent", "task", "stop"}, {"agent", "task", "pr"}, {"agent", "task", "release"}, {"automations", "create"}, {"automations", "secret"}, {"automations", "events"}} {
		c, rest, err := root.Find(path)
		if err != nil || len(rest) != 0 || c.Name() != path[len(path)-1] || c.Short == "" {
			t.Errorf("%v: %v %v", path, c, err)
		}
	}
}

// What the flags make of the triggers: a new one, a starting point's, or those that are there.
func TestAutomationFlags(t *testing.T) {
	s := &scope{tree: &apiTree{Projects: []apiProject{{ID: "prj_1", Name: "shop"}}, Environments: []apiEnv{{ID: "env_1", ProjectID: "prj_1", Name: "production"}}}}
	monday := apiTrigger{Type: "schedule", Schedule: "0 9 * * 1"}
	failed := apiTrigger{Type: "event", Events: []string{"deployment.failed"}}
	old := &apiAutomation{ID: "auto_1", Triggers: []apiTrigger{{ID: "atr_1", Type: "event", Events: []string{"alert.firing"}, Environments: []string{"env_1"}}, {ID: "atr_2", Type: "schedule", Schedule: "@daily"}}}
	for _, c := range []struct {
		name  string
		old   *apiAutomation
		start []apiTrigger
		args  []string
		want  string // the triggers sent, as JSON; "": an error; "none": none are sent
	}{
		{"a starting point in a time zone", nil, []apiTrigger{monday}, []string{"--timezone", "Europe/Rome"}, `[{"type":"schedule","schedule":"0 9 * * 1","timezone":"Europe/Rome"}]`},
		{"a starting point in an environment", nil, []apiTrigger{failed}, []string{"--in", "production"}, `[{"type":"event","events":["deployment.failed"],"environments":["env_1"]}]`},
		{"flags take a starting point's place", nil, []apiTrigger{failed}, []string{"--every", "@daily"}, `[{"type":"schedule","schedule":"@daily"}]`},
		{"a time zone and no schedule", nil, []apiTrigger{failed}, []string{"--timezone", "Europe/Rome"}, ""},
		{"an environment and no event", nil, nil, []string{"--in", "production"}, ""},
		{"edit: the time zone", old, nil, []string{"--timezone", "Europe/Rome"}, `[{"id":"atr_1","type":"event","events":["alert.firing"],"environments":["env_1"]},{"id":"atr_2","type":"schedule","schedule":"@daily","timezone":"Europe/Rome"}]`},
		{"edit: any environment", old, nil, []string{"--in", ""}, `[{"id":"atr_1","type":"event","events":["alert.firing"]},{"id":"atr_2","type":"schedule","schedule":"@daily"}]`},
		{"edit: something else", old, nil, []string{"--budget", "20"}, "none"},
	} {
		var f automationFlags
		cmd := &cobra.Command{}
		f.register(cmd)
		if err := cmd.ParseFlags(c.args); err != nil {
			t.Fatal(err)
		}
		s.cmd = cmd
		body, err := f.input(cmd, s, c.old, c.start)
		if err != nil {
			if c.want != "" {
				t.Errorf("%s: %v", c.name, err)
			}
			continue
		}
		got := "none"
		if v, ok := body["triggers"]; ok {
			b, _ := json.Marshal(v)
			got = string(b)
		}
		if got != c.want {
			t.Errorf("%s: %s", c.name, got)
		}
	}
	if old.Triggers[1].Timezone != "" {
		t.Error("the automation that was read is changed")
	}
}

// The plan shows what an automation will do, whole, before anyone lets it run with their rights.
func TestPlanShowsAutomations(t *testing.T) {
	on, budget := true, 10.0
	prompt := "Fix what failed. " + strings.Repeat("Look closely. ", 10) + "Then add a workflow."
	p := iac.NewPlan("prj_1", nil, nil)
	p.AddAutomations(iac.PlanAutomations(nil, map[string]iac.AutomationSpec{"Fix it": {Environment: "production", Enabled: &on, BudgetUSD: &budget, Prompt: prompt,
		Triggers: []iac.AutomationStart{{Type: "event", Events: []string{"deployment.failed"}}}, Workspace: iac.AutomationCheckout{Repository: "acme/web"}}}))
	var b bytes.Buffer
	renderPlan(&tw{w: &b, width: 100}, "shop", p)
	if i := slices.IndexFunc([]string{"+ Fix it", prompt, "enabled: true", "deployment.failed", "acme/web", "run as you"}, func(want string) bool { return !strings.Contains(b.String(), want) }); i >= 0 {
		t.Errorf("part %d is missing:\n%s", i, b.String())
	}
}

// What a sandbox asks for, and the answers to it.
func TestAgentTaskAccess(t *testing.T) {
	const at = "/v1/coding-tasks/code_1"
	asks := `{"items":[{"id":"ask_1","host":"one.example.com","command":"npm ci","state":"waiting"},{"id":"ask_2","host":"two.example.com","state":"waiting"},{"id":"ask_3","host":"10.0.0.1","state":"refused","why":"it is an address"},{"id":"ask_4","host":"old.example.com","state":"allowed","always":true,"byName":"Ada"}],"mayAnswer":true,"mayAlways":true}`
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET " + at + "/access":              rawReply(asks),
		"POST " + at + "/access/ask_1":       rawReply(`{"id":"ask_1","host":"one.example.com","state":"allowed","always":true,"byName":"Ada"}`),
		"POST " + at + "/access/ask_2":       rawReply(`{"id":"ask_2","host":"two.example.com","state":"denied","byName":"Ada"}`),
		"GET " + at:                          rawReply(`{"task":{"id":"code_1","state":"asking","message":"Waiting for you: it wants to reach one.example.com and 1 more."},"events":[],"queue":[],"access":` + asks + `}`),
		"GET /v1/coding-tasks/code_2/access": rawReply(`{"items":[],"mayAnswer":true,"mayAlways":false}`),
	})
	out, err := runCmd(t, taskCommand(), f, false, "access", "code_1")
	for _, want := range []string{"one.example.com", "npm ci", "Not allowed: 10.0.0.1", "it is an address", "Allowed old.example.com for the project, by Ada", "kild agent task allow code_1 one.example.com"} {
		if err != nil || !strings.Contains(out, want) {
			t.Errorf("no %q: %s %v", want, out, err)
		}
	}
	if out, err = runCmd(t, taskCommand(), f, false, "show", "code_1"); err != nil || !strings.Contains(out, "one.example.com") || !strings.Contains(out, "kild agent task allow code_1") {
		t.Errorf("%s %v", out, err)
	}
	if out, err = runCmd(t, taskCommand(), f, false, "allow", "code_1", "ONE.example.com", "--always"); err != nil || !strings.Contains(out, "Allowed one.example.com for the project, by Ada") || f.body(t, "POST "+at+"/access/ask_1")["answer"] != "always" {
		t.Errorf("%s %v", out, err)
	}
	if out, err = runCmd(t, taskCommand(), f, false, "deny", "code_1", "two.example.com"); err != nil || !strings.Contains(out, "Not allowed: two.example.com") || f.body(t, "POST "+at+"/access/ask_2")["answer"] != "deny" {
		t.Errorf("%s %v", out, err)
	}
	for want, args := range map[string][]string{"Which host?": {"allow", "code_1"}, "It does not ask for x.example.com": {"allow", "code_1", "x.example.com"}, "Nothing waits for an answer": {"deny", "code_2"}} {
		_, err := runCmd(t, taskCommand(), f, false, args...)
		if e := (*cliError)(nil); !errors.As(err, &e) || e.What != want || e.Cmd == "" {
			t.Errorf("%v: %+v", args, err)
		}
	}
	// Without a terminal nobody can be asked: it says how to answer, and ends.
	run := newFakeKild(t, map[string]http.HandlerFunc{
		"POST " + at + "/messages": rawReply(`{"id":"code_1","state":"working","updatedAt":"2026-12-28T12:00:00Z"}`),
		"GET " + at:                rawReply(`{"task":{"id":"code_1","state":"asking"},"events":[],"queue":[],"access":` + asks + `}`),
	})
	if out, err := runCmd(t, taskCommand(), run, false, "send", "code_1", "go on"); err != nil || !strings.Contains(out, "kild agent task access code_1") {
		t.Errorf("%s %v", out, err)
	}
}
