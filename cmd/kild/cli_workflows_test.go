package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Following a run prints each step and each failed try once, and the command fails when the run does.
func TestFollowWorkflow(t *testing.T) {
	b := quietly(t)
	const try = `{"at":"2026-12-28T10:00:01Z","error":{"message":"no answer from the bank"}}`
	polls := []string{
		`{"id":"run_1","status":"running","timeline":[]}`,
		`{"id":"run_1","status":"running","timeline":[{"position":1,"name":"charge","kind":"run","state":"open","tries":[` + try + `]}]}`,
		`{"id":"run_1","status":"running","timeline":[{"position":1,"name":"charge","kind":"run","state":"open","tries":[` + try + `]}]}`,
		`{"id":"run_1","status":"running","timeline":[{"position":1,"name":"charge","kind":"run","state":"done","result":{"id":7},"tries":[` + try + `]}]}`,
		`{"id":"run_1","status":"failed","endedAt":"2026-12-28T10:00:09Z","error":{"name":"TypeError","message":"no address"},"timeline":[
			{"position":1,"name":"charge","kind":"run","state":"done","result":{"id":7},"tries":[` + try + `]},
			{"position":2,"name":"send","kind":"run","state":"failed","error":{"name":"TypeError","message":"no address"},"tries":[{"at":"2026-12-28T10:00:08Z","error":{"name":"TypeError","message":"no address"}}]}]}`,
	}
	n := 0
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/projects/prj_1/workflows/runs/run_1" {
			t.Errorf("asked for %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(polls[min(n, len(polls)-1)]))
		n++
	})
	err := (&scope{c: c}).followToEnd(t.Context(), "prj_1", "run_1", time.Millisecond)
	if errCode(err) != "run_failed" || !strings.Contains(err.Error(), "TypeError: no address") {
		t.Errorf("it ends with %v", err)
	}
	for _, want := range []string{"no answer from the bank", `{"id":7}`, "TypeError: no address"} {
		if got := strings.Count(b.String(), want); got != 1 {
			t.Errorf("%d times %q in\n%s", got, want, b)
		}
	}
}

func TestWorkflowArguments(t *testing.T) {
	file := filepath.Join(t.TempDir(), "data.json")
	if err := os.WriteFile(file, []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ arg, want, why string }{
		{"", "", ""}, {`{"b":2}`, `{"b":2}`, ""}, {"-", `"piped"`, ""}, {"@" + file, `{"a":1}`, ""},
		{"{b:2}", "", "Shells take quotes away"}, {"@" + file + "x", "", "data.jsonx"},
	} {
		got, err := workflowData(c.arg, strings.NewReader(`"piped"`))
		if string(got) != c.want || (err == nil) != (c.why == "") || err != nil && !strings.Contains(err.(*cliError).Why, c.why) {
			t.Errorf("--data %s: %s, %v", c.arg, got, err)
		}
	}
	r := apiWorkflowRunView{Timeline: []apiWorkflowStep{{Position: 1, Name: "a"}, {Position: 2, Name: "7"}, {Position: 5, Name: "last"}}}
	for step, want := range map[string]int{"a": 1, "7": 2, "2": 2, "0": 0, "5": 5} { // a name comes before a number, and after a retry there are holes
		if got, err := r.position(step); got != want || err != nil {
			t.Errorf("step %s is number %d, want %d (%v)", step, got, want, err)
		}
	}
	for _, step := range []string{"b", "3"} {
		if _, err := r.position(step); err == nil || !strings.Contains(err.(*cliError).Why, "1 a, 2 7, 5 last") {
			t.Errorf("a step that is not there: %v", err)
		}
	}
}

// --limit is not held to one page of the API, and says when there is more.
func TestWorkflowRunPages(t *testing.T) {
	const have = 450
	var asked []string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		asked = append(asked, q.Get("limit")+" "+q.Get("before"))
		n, from := 50, have
		if q.Get("limit") != "" {
			_, _ = fmt.Sscan(q.Get("limit"), &n)
		}
		if q.Get("before") != "" {
			_, _ = fmt.Sscan(strings.TrimPrefix(q.Get("before"), "run_"), &from)
		}
		out := map[string]any{}
		var items []map[string]any
		for i := from - 1; i >= 0 && len(items) < n; i-- {
			items = append(items, map[string]any{"id": fmt.Sprintf("run_%d", i)})
		}
		if out["items"] = items; from-n > 0 {
			out["next"] = items[len(items)-1]["id"]
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	for _, x := range []struct {
		limit, want int
		next, asked string
	}{
		{0, 50, "run_400", " "},
		{10, 10, "run_440", "10 "},
		{420, 420, "run_30", "200 ,200 run_250,20 run_50"},
		{1000, 450, "", "200 ,200 run_250,200 run_50"},
	} {
		asked = nil
		l, next, err := (&scope{c: c}).workflowRuns(t.Context(), "prj_1", url.Values{}, x.limit)
		if err != nil || len(l) != x.want || next != x.next || strings.Join(asked, ",") != x.asked {
			t.Errorf("--limit %d: %d runs, next %q, asked %q, %v", x.limit, len(l), next, asked, err)
		}
		if n := len(l); !strings.Contains(string(l[n-1]), fmt.Sprintf(`"run_%d"`, have-n)) {
			t.Errorf("--limit %d ends with %s", x.limit, l[n-1])
		}
	}
}
