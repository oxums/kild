package functions

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

func TestSpecRoundTripKeepsTheServiceSpec(t *testing.T) {
	r := &domain.Resource{Kind: domain.KindFunction, Spec: json.RawMessage(`{"config":{"cpuLimit":1}}`)}
	sp := Starter("hello", true, "", false, "")
	sp.Schedules = []Schedule{{Cron: "*/5 * * * *"}}
	if err := Put(r, sp); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(r.Spec), `"cpuLimit":1`) {
		t.Errorf("Put dropped the rest of the spec: %s", r.Spec)
	}
	got := Of(r)
	if got.Entry != "index.ts" || len(got.Files) != 3 || got.Schedules[0].Cron != "*/5 * * * *" {
		t.Errorf("round trip: %+v", got)
	}
	if Of(&domain.Resource{}).Tier != "" {
		t.Error("a resource without spec.function reads as something")
	}
}

// The code of then with the settings of now.
func TestCodeOf(t *testing.T) {
	now := &domain.Resource{Kind: domain.KindFunction, Name: "fn"}
	then := &domain.Resource{Kind: domain.KindFunction, Name: "fn"}
	src := &Source{Kind: SourceGit, Repo: "acme/fn"}
	if err := errors.Join(Put(now, &Spec{Source: src, Entry: "new.ts", Files: []File{{Path: "new.ts"}}, Schedules: []Schedule{{Cron: "@daily"}}, Origin: &Origin{Commit: "new"}}),
		Put(then, &Spec{Source: src, Entry: "old.ts", Files: []File{{Path: "old.ts"}}, Origin: &Origin{Commit: "old"}})); err != nil {
		t.Fatal(err)
	}
	if err := CodeOf(now, then); err != nil {
		t.Fatal(err)
	}
	if got := Of(now); got.Entry != "old.ts" || got.Files[0].Path != "old.ts" || got.Origin.Commit != "old" || len(got.Schedules) != 1 || got.Source == nil {
		t.Errorf("%+v", got)
	}
}

func TestSpecCheck(t *testing.T) {
	ok := Spec{Entry: "index.ts", Files: []File{{Path: "index.ts", Content: "x"}}, Schedules: []Schedule{{Cron: "@hourly", Timezone: "Europe/Rome", Missed: "once"}},
		Queues: []Consumer{{Queue: "orders"}}}
	if err := ok.Check(1 << 20); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*Spec){
		"escaping path":  func(s *Spec) { s.Files = append(s.Files, File{Path: "../x"}) },
		"duplicate file": func(s *Spec) { s.Files = append(s.Files, File{Path: "index.ts"}) },
		"missing entry":  func(s *Spec) { s.Entry = "main.ts" },
		"bad cron":       func(s *Spec) { s.Schedules = []Schedule{{Cron: "every minute"}} },
		"bad timezone":   func(s *Spec) { s.Schedules = []Schedule{{Cron: "@daily", Timezone: "Mars/Olympus"}} },
		"bad missed":     func(s *Spec) { s.Schedules = []Schedule{{Cron: "@daily", Missed: "all"}} },
		"bad queue":      func(s *Spec) { s.Queues = []Consumer{{Queue: "Orders!"}} },
		"queue twice":    func(s *Spec) { s.Queues = append(s.Queues, Consumer{Queue: "orders"}) },
		"too large":      func(s *Spec) { s.Files[0].Content = strings.Repeat("x", 2<<20) },
	} {
		sp := ok
		sp.Files = slices.Clone(ok.Files)
		sp.Queues = slices.Clone(ok.Queues)
		mut(&sp)
		if err := sp.Check(1 << 20); !errors.Is(err, store.ErrInvalid) {
			t.Errorf("%s: got %v, want ErrInvalid", name, err)
		}
	}
}

func TestApplyPlan(t *testing.T) {
	r := &domain.Resource{Kind: domain.KindFunction, Spec: json.RawMessage(`{"source":{"image":"old"},"config":{"sleepWhenIdle":false}}`)}
	if err := ApplyPlan(r, &functionv1.ProcessPlan{DockerfileInline: "FROM node:24-alpine\n", Port: 8081, Env: map[string]string{"KILD_FUNCTION_ID": "x"}}); err != nil {
		t.Fatal(err)
	}
	var sp struct {
		Source *struct{ Image string }
		Config map[string]any
	}
	_ = json.Unmarshal(r.Spec, &sp)
	if sp.Source != nil || sp.Config["builder"] != "dockerfile" || sp.Config["dockerfileInline"] != "FROM node:24-alpine\n" || sp.Config["sleepWhenIdle"] != false {
		t.Errorf("inline plan: %s (an explicit sleepWhenIdle stays)", r.Spec)
	}
	if r.Variables["PORT"].Value != "8081" || r.Variables["KILD_FUNCTION_ID"].Value != "" {
		t.Errorf("variables %v: PORT set, reserved KILD_ names left to WorkloadEnv", r.Variables)
	}
	r2 := &domain.Resource{Kind: domain.KindFunction}
	if err := ApplyPlan(r2, &functionv1.ProcessPlan{Image: "ghcr.io/a/b:1"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(r2.Spec), `"image":"ghcr.io/a/b:1"`) || !strings.Contains(string(r2.Spec), `"sleepWhenIdle":true`) {
		t.Errorf("image plan: %s", r2.Spec)
	}
	if ApplyPlan(r2, &functionv1.ProcessPlan{}) == nil {
		t.Error("an empty plan was applied")
	}
}

func TestIsolateEgress(t *testing.T) {
	if got, err := isolateEgress(nil); err != nil || got != nil {
		t.Errorf("no policy: %v %v", got, err)
	}
	if _, err := isolateEgress(&networkv1.EgressPolicy{Path: &networkv1.EgressPath{}}); err == nil || !strings.Contains(err.Error(), "f/source") {
		t.Errorf("a gateway path must fail closed with what to do: %v", err)
	}
	got, err := isolateEgress(&networkv1.EgressPolicy{Allowlist: true, AllowDomains: []string{"api.stripe.com", "*.github.com"}, AllowCidrs: []string{"203.0.113.7/32", "10.0.0.0/8", "198.51.100.1"}})
	if err != nil || !slices.Equal(got, []string{"api.stripe.com", "203.0.113.7", "198.51.100.1"}) {
		t.Errorf("allow-list: %v %v (wildcards and ranges are left out: narrower, never wider)", got, err)
	}
	if got, _ := isolateEgress(&networkv1.EgressPolicy{Allowlist: true}); !slices.Equal(got, []string{noEgress}) {
		t.Errorf("an empty allow-list must allow nothing: %v", got)
	}
}

func TestTokenAndSchedule(t *testing.T) {
	s := &Service{Config: config.NewResolver(nil, nil), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	s.keyOnce.Do(func() { s.key = []byte("k") })
	a, b := s.Token("env_1", "res_1"), s.Token("env_1", "res_2")
	if a == b || a != s.Token("env_1", "res_1") || len(a) != 40 {
		t.Errorf("tokens %s %s: stable per function, distinct across functions", a, b)
	}
	from := time.Date(2026, 3, 1, 10, 7, 0, 0, time.UTC)
	next, err := s.NextFiring("p", "e", Schedule{Cron: "0 12 * * *", Timezone: "Europe/Rome"}, from)
	if err != nil || !next.Equal(time.Date(2026, 3, 1, 11, 0, 0, 0, time.UTC)) {
		t.Errorf("next firing %v %v: noon in Rome is 11:00 UTC in March", next, err)
	}
}

func TestStarters(t *testing.T) {
	if sp := Starter("hello", true, "", false, ""); sp.Entry != "index.ts" || !strings.Contains(sp.Files[0].Content, "async scheduled") {
		t.Errorf("isolate starter %+v", sp)
	}
	if sp := Starter("hello", false, "python", true, ""); sp.Preset != "python" || sp.Entry != "main.py" || !strings.Contains(sp.Files[0].Content, "from kild import Response") {
		t.Errorf("python starter %+v", sp)
	}
	if sp := Starter("hello", false, "", true, ""); sp.Preset != "node" || sp.Entry != "index.js" {
		t.Errorf("default source starter %+v", sp)
	}
	if sp := Starter("hello", false, "", false, "ghcr.io/a/b:1"); sp.Image != "ghcr.io/a/b:1" || len(sp.Files) != 0 {
		t.Errorf("image starter %+v", sp)
	}
}
