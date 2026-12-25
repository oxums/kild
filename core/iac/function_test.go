package iac

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

const fnFile = `version: 1
environments: { production: {} }
resources:
  hello:
    kind: function
    spec:
      function:
        entry: index.js
        files: [{ path: index.js, content: "export default {}" }]
`

// saved is what Kild has after the runner planned the function of fnFile.
func saved(t *testing.T) *domain.Document {
	t.Helper()
	doc := domain.NewDocument()
	doc.Resources["res_1"] = &domain.Resource{Kind: domain.KindFunction, Name: "hello", Bindings: map[string]string{"runner": "cmp_1"},
		Variables: map[string]domain.Variable{"PORT": {Value: "8080"}},
		Spec: json.RawMessage(`{"config":{"builder":"dockerfile","dockerfileInline":"FROM node\nLABEL dev.kild.start-seconds=30\n","sleepWhenIdle":true},` +
			`"function":{"tier":"process","preset":"node","entry":"index.js","files":[{"path":"index.js","content":"export default {}"}],"http":{"public":false},"limits":{},"permissions":{}}}`)}
	return doc
}

func TestRunnerPlanIsNotAChange(t *testing.T) {
	live := saved(t)
	was := string(live.Resources["res_1"].Spec)
	ep := plan(t, body(t, mustParse(t, fnFile), "production"), live, Options{})
	if ep.Changed() {
		t.Errorf("the function as it is saved: %+v", ep.Resources)
	}
	if r := ep.Document.Resources["res_1"]; r.Variables["PORT"].Value != "8080" || r.Bindings["runner"] != "cmp_1" || !strings.Contains(string(r.Spec), "start-seconds") {
		t.Errorf("the plan is lost: %+v %s", r, r.Spec)
	}

	// New code: that is the only change, and its plan is made again from it.
	ep = plan(t, body(t, mustParse(t, strings.Replace(fnFile, "export default {}", "export default { a: 1 }", 1)), "production"), live, Options{})
	if len(ep.Resources) != 1 || len(ep.Resources[0].Fields) != 1 || ep.Resources[0].Fields[0].Path != "/spec/function/files" {
		t.Errorf("new code: %+v", ep.Resources)
	}
	// A switch that was off and is not in the file any more is on again.
	off := saved(t)
	off.Resources["res_1"].Spec = json.RawMessage(strings.Replace(was, `"sleepWhenIdle":true`, `"sleepWhenIdle":false`, 1))
	if ep = plan(t, body(t, mustParse(t, fnFile), "production"), off, Options{}); len(ep.Resources) != 1 || !strings.Contains(string(ep.Document.Resources["res_1"].Spec), `"sleepWhenIdle":true`) {
		t.Errorf("sleepWhenIdle: %+v", ep.Resources)
	}

	// Another port or another runner: the old port is not carried over, the runner says the new one.
	for what, file := range map[string]string{
		"port":   strings.Replace(fnFile, "entry: index.js", "port: 9000\n        entry: index.js", 1),
		"runner": strings.Replace(fnFile, "kind: function", "kind: function\n    bindings: { runner: cmp_2 }", 1),
	} {
		ep = plan(t, body(t, mustParse(t, file), "production"), live, Options{})
		if v, ok := ep.Document.Resources["res_1"].Variables["PORT"]; ok || !ep.Changed() {
			t.Errorf("another %s keeps the port %q: %+v", what, v.Value, ep.Resources)
		}
	}

	// Pulled: without the runner's part, and no change when it is planned.
	f, _ := PullFile("shop", map[string]*Body{"production": Export(WithoutPlan(live))}, "production", nil)
	out := string(Render(f, "", false))
	if strings.Contains(out, "dockerfileInline") || strings.Contains(out, "PORT") || strings.Contains(out, "builder") {
		t.Errorf("pulled:\n%s", out)
	}
	if ep = plan(t, body(t, mustParse(t, out), "production"), live, Options{}); ep.Changed() {
		t.Errorf("pulled, it changes %+v", ep.Resources)
	}
	if string(live.Resources["res_1"].Spec) != was || live.Resources["res_1"].Variables["PORT"].Value != "8080" {
		t.Error("pulling changed the document")
	}

	// A pulled file that gets a Dockerfile or an image of its own is run like a service from then on.
	for what, add := range map[string]string{"dockerfileInline": "config: { sleepWhenIdle: true, dockerfileInline: FROM scratch }", "image": "config: { sleepWhenIdle: true }\n      source: { image: acme/fn }"} {
		own := mustParse(t, strings.Replace(out, "      config:\n        sleepWhenIdle: true\n", "      "+add+"\n", 1))
		ep = plan(t, body(t, own, "production"), live, Options{})
		r := ep.Document.Resources["res_1"]
		if RunnerBuilt(r) || !strings.Contains(string(r.Spec), what) || strings.Contains(string(r.Spec), "start-seconds") {
			t.Errorf("%s of its own: %s\n%s", what, r.Spec, out)
		}
		if again := plan(t, body(t, own, "production"), ep.Document, Options{}); again.Changed() {
			t.Errorf("%s of its own, applied, changes again: %+v", what, again.Resources)
		}
	}

	// A file from an older pull has the plan in it: the runner's is the one that counts.
	old, _ := PullFile("shop", map[string]*Body{"production": Export(live)}, "production", nil)
	stale := strings.Replace(string(Render(old, "", false)), "start-seconds=30", "start-seconds=10", 1)
	if ep = plan(t, body(t, mustParse(t, stale), "production"), live, Options{}); ep.Changed() {
		t.Errorf("an old pull changes %+v", ep.Resources)
	}
}

// A function with an image, a repository or a Dockerfile of its own stays what the file says.
func TestOwnBuildIsLeftAlone(t *testing.T) {
	for spec, want := range map[string]bool{
		`{"function":{"files":[{"path":"a","content":"b"}]}}`:                                                              true,
		`{"function":{"image":"acme/fn"}}`:                                                                                 true,
		`{"function":{"image":"acme/fn"},"source":{"image":"acme/fn"}}`:                                                    true,
		`{"source":{"image":"acme/fn"}}`:                                                                                   false,
		`{"source":{"repo":"acme/fn"},"function":{"files":[{"path":"a","content":"b"}]}}`:                                  false,
		`{"config":{"dockerfileInline":"FROM scratch"},"function":{"files":[{"path":"a","content":"b"}]}}`:                 false,
		`{"config":{"dockerfileInline":"FROM node\nLABEL dev.kild.start-seconds=30"},"function":{"files":[{"path":"a"}]}}`: true,
	} {
		if got := RunnerBuilt(&domain.Resource{Kind: domain.KindFunction, Spec: json.RawMessage(spec)}); got != want {
			t.Errorf("%s: %v", spec, got)
		}
	}
	if RunnerBuilt(&domain.Resource{Kind: domain.KindService, Spec: json.RawMessage(`{"function":{"files":[]}}`)}) {
		t.Error("a service")
	}
}
