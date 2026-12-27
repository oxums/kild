package previews

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

func doc() *domain.Document {
	spec := func(domains ...map[string]any) json.RawMessage {
		b, _ := json.Marshal(map[string]any{"source": map[string]any{"repo": "acme/web"}, "config": map[string]any{"domains": domains}})
		return b
	}
	return &domain.Document{Resources: map[string]*domain.Resource{
		"res_web": {Kind: domain.KindService, Name: "Web", Spec: spec(
			map[string]any{"kind": "generated", "host": "web-pr-7.kild.localhost"},
			map[string]any{"kind": "tcp", "host": "tcp.kild.localhost", "port": 5432},
		)},
		"res_api": {Kind: domain.KindService, Name: "API | v2", Spec: spec()},
		"res_vol": {Kind: domain.KindVolume, Name: "Data"},
	}}
}

func TestURLs(t *testing.T) {
	got := URLs(doc())
	if len(got) != 1 || got[0].URL != "https://web-pr-7.kild.localhost" || got[0].ResourceID != "res_web" {
		t.Fatalf("URLs = %+v, want only the generated domain of Web (tcp proxies are not links)", got)
	}
	if len(URLs(nil)) != 0 {
		t.Fatal("URLs(nil) must be empty, not nil-panicking")
	}
}

func TestCommentBody(t *testing.T) {
	p := &Preview{EnvironmentID: "env_1", Number: 7, HeadSHA: "0123456789abcdef", State: StateActive}
	latest := map[string]*domain.Deployment{"res_web": {State: domain.DeployActive}, "res_api": {State: domain.DeployFailed}}
	body := CommentBody(p, doc(), latest, "https://kild.example/")
	for _, want := range []string{
		"| API \\| v2 | ❌ Failed | — |",
		"| Web | ✅ Live | [web-pr-7.kild.localhost](https://web-pr-7.kild.localhost) |",
		"Commit `0123456`",
		"[Open in Kild](https://kild.example/?env=env_1)",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("comment lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "Data") {
		t.Errorf("volumes have no row:\n%s", body)
	}
	if strings.Index(body, "API") > strings.Index(body, "| Web") {
		t.Errorf("rows must be sorted by name:\n%s", body)
	}

	p.State = StateApproval
	if b := CommentBody(p, doc(), nil, "https://kild.example"); !strings.Contains(b, "approve commit `0123456`") ||
		!strings.Contains(b, "https://kild.example/previews?env=env_1") || strings.Contains(b, "| Service") {
		t.Errorf("fork comment:\n%s", b)
	}
	p.State = StateClosing
	if b := CommentBody(p, doc(), nil, ""); !strings.Contains(b, "was removed") {
		t.Errorf("closing comment:\n%s", b)
	}
	p.State = StateActive
	if b := CommentBody(p, nil, nil, ""); !strings.Contains(b, "was removed") {
		t.Errorf("a gone document reads as removed:\n%s", b)
	}
}

func TestStateWord(t *testing.T) {
	for s, want := range map[domain.DeploymentState]string{
		domain.DeployActive:   "✅ Live",
		domain.DeploySleeping: "💤 Sleeping",
		domain.DeployCrashed:  "❌ Crashed",
		domain.DeployRemoved:  "Removed",
		"building":            "⏳ Building",
	} {
		if got := stateWord(s, "Running"); got != want {
			t.Errorf("stateWord(%s) = %q, want %q", s, got, want)
		}
	}
	for msg, want := range map[string]string{"Starting: nothing listens on port 80 yet": "⏳ Starting", "Not answering: nothing listens on port 80": "⚠️ Not answering"} {
		if got := stateWord(domain.DeployActive, msg); got != want {
			t.Errorf("stateWord(%q) = %q, want %q", msg, got, want)
		}
	}
}

func TestIsBot(t *testing.T) {
	for a, want := range map[string]bool{"dependabot[bot]": true, "Renovate": true, "ci-bot": true, "dependabot": true, "robert": false, "bottle": false} {
		if isBot(a) != want {
			t.Errorf("isBot(%q) = %v", a, !want)
		}
	}
}

func TestNeedsCache(t *testing.T) {
	d := doc()
	if !needsCache(d, "cmp_none") {
		t.Fatal("unbound resources need the no-cache binding")
	}
	for _, r := range d.Resources {
		r.Bindings = map[string]string{"buildCache": "cmp_none"}
	}
	if needsCache(d, "cmp_none") {
		t.Fatal("all bound: nothing to change")
	}
}

func TestShortAndEscape(t *testing.T) {
	if short("abc") != "abc" || short("0123456789") != "0123456" {
		t.Fatal("short")
	}
	if escapeCell("a|b\nc") != `a\|b c` {
		t.Fatal("escapeCell")
	}
}
