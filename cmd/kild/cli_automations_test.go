package main

import (
	"bytes"
	"context"
	"encoding/json"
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

// kild agent task run follows the task, also when the server drops old events, and stops where it stops moving.
func TestFollowTask(t *testing.T) {
	answers := []string{
		`{"task":{"id":"code_1","state":"working","message":"Working."},"events":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}`,
		`{"task":{"id":"code_1","state":"working","message":"Working."},"events":[{"type":"text","text":"b"}]}`,
		`{"task":{"id":"code_1","state":"done","message":"Opened.","pullRequest":{"number":7,"url":"https://git.example.org/7"}},"events":[]}`,
	}
	n := 0
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(answers[min(n, len(answers)-1)]))
		n++
	})
	got, err := followTask(context.Background(), c, "code_1", time.Millisecond)
	if err != nil || got.State != "done" || got.PR == nil || got.PR.Number != 7 || n != 3 {
		t.Fatalf("%+v %v after %d", got, err, n)
	}
	for state, code := range map[string]string{"failed": "task_failed", "cancelled": "cancelled", "held": "", "done": ""} {
		err := taskEnd(&apiCodingTask{ID: "code_1", State: state, Message: "why"})
		if (err == nil) != (code == "") || err != nil && !strings.Contains(err.Error(), "coding task") {
			t.Errorf("%s: %v", state, err)
		}
	}
	if err := taskEnd(&apiCodingTask{State: "failed", Reason: "no_change"}); err != nil {
		t.Errorf("nothing to change is not a failure: %v", err)
	}
}

// A text that grows between two looks is printed whole, once.
func TestFollowTaskGrowingText(t *testing.T) {
	answers := []string{
		`{"task":{"id":"code_1","state":"working"},"events":[{"type":"text","text":"I will"}]}`,
		`{"task":{"id":"code_1","state":"working"},"events":[{"type":"text","text":"I will look at the log."}]}`,
		`{"task":{"id":"code_1","state":"working"},"events":[{"type":"text","text":"I will look at the log."},{"type":"tool_call","tool":"run"},{"type":"text","text":"Fou"}]}`,
		`{"task":{"id":"code_1","state":"done"},"events":[{"type":"text","text":"I will look at the log."},{"type":"tool_call","tool":"run"},{"type":"text","text":"Found it."}]}`,
	}
	n := 0
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(answers[min(n, len(answers)-1)]))
		n++
	})
	var b bytes.Buffer
	was := stdout
	stdout = &tw{w: &b, width: 100}
	defer func() { stdout = was }()
	if _, err := followTask(context.Background(), c, "code_1", time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); strings.Count(got, "I will") != 1 || !strings.Contains(got, "I will look at the log.") || !strings.Contains(got, "Found it.") || strings.Contains(got, "Fou\n") {
		t.Errorf("%q", got)
	}
}

func TestAgentTaskCommand(t *testing.T) {
	for _, path := range [][]string{{"agent", "task", "run"}, {"agent", "task", "release"}, {"automations", "create"}, {"automations", "secret"}, {"automations", "events"}} {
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
