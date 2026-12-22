package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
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

func TestAgentTaskCommand(t *testing.T) {
	for _, path := range [][]string{{"agent", "task", "run"}, {"agent", "task", "release"}, {"automations", "create"}, {"automations", "secret"}, {"automations", "events"}} {
		c, rest, err := root.Find(path)
		if err != nil || len(rest) != 0 || c.Name() != path[len(path)-1] || c.Short == "" {
			t.Errorf("%v: %v %v", path, c, err)
		}
	}
}
