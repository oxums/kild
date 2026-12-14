package cronmon

import (
	"testing"
	"time"
)

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func ptr(t time.Time) *time.Time { return &t }

func daily(t *testing.T) job {
	sc, err := parser.Parse("0 3 * * *")
	if err != nil {
		t.Fatal(err)
	}
	return job{sched: sc, grace: 5 * time.Minute, factor: 2, minRuns: 3, sample: 20, since: at("2026-01-01T00:00:00Z"), alertOn: map[string]bool{"missed": true, "failed": true, "late": true, "overrun": true, "unusual": true}}
}

func ok(start string, ms int64) Run {
	s := at(start)
	f := s.Add(time.Duration(ms) * time.Millisecond)
	return Run{ID: start, Trigger: "ping", StartedAt: &s, FinishedAt: &f, Status: "succeeded", DurationMs: ms}
}

func TestAssess(t *testing.T) {
	j := daily(t)
	cases := []struct {
		name    string
		runs    []Run
		now     string
		state   string
		problem string
	}{
		{"new, not due yet", nil, "2026-01-01T02:00:00Z", "new", ""},
		{"never ran past grace", nil, "2026-01-01T03:06:00Z", "down", "missed"},
		{"late inside grace", nil, "2026-01-01T03:02:00Z", "late", ""},
		{"on time", []Run{ok("2026-01-01T03:00:01Z", 1000)}, "2026-01-01T12:00:00Z", "up", ""},
		{"next one missed", []Run{ok("2026-01-01T03:00:01Z", 1000)}, "2026-01-02T03:10:00Z", "down", "missed"},
		{"started late", []Run{ok("2026-01-01T03:20:00Z", 1000)}, "2026-01-01T12:00:00Z", "down", "late"},
		{"failed", []Run{{ID: "f", Trigger: "ping", StartedAt: ptr(at("2026-01-01T03:00:00Z")), Status: "failed", Message: "Exited with status 2"}}, "2026-01-01T12:00:00Z", "down", "failed"},
		{"failure holds while the next runs", []Run{
			{ID: "r", Trigger: "ping", StartedAt: ptr(at("2026-01-02T03:00:00Z")), Status: "running"},
			{ID: "f", Trigger: "ping", StartedAt: ptr(at("2026-01-01T03:00:00Z")), Status: "failed"},
		}, "2026-01-02T03:01:00Z", "down", "failed"},
		{"unusual", []Run{ok("2026-01-04T03:00:00Z", 10_000), ok("2026-01-03T03:00:00Z", 1000), ok("2026-01-02T03:00:00Z", 1100), ok("2026-01-01T03:00:00Z", 900)}, "2026-01-04T12:00:00Z", "down", "unusual"},
		{"too few runs to call unusual", []Run{ok("2026-01-02T03:00:00Z", 10_000), ok("2026-01-01T03:00:00Z", 1000)}, "2026-01-02T12:00:00Z", "up", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			now := at(c.now)
			runs := append([]Run(nil), c.runs...)
			j.annotate(runs, now)
			st := j.assess(runs, now)
			if st.State != c.state || st.Problem != c.problem {
				t.Fatalf("got %s/%s (%s), want %s/%s", st.State, st.Problem, st.Message, c.state, c.problem)
			}
		})
	}
}

func TestOverrunWhileRunning(t *testing.T) {
	j := daily(t)
	j.maxRuntime = 10 * time.Minute
	runs := []Run{{ID: "r", Trigger: "ping", StartedAt: ptr(at("2026-01-01T03:00:00Z")), Status: "running"}}
	now := at("2026-01-01T03:11:00Z")
	j.annotate(runs, now)
	if st := j.assess(runs, now); st.Problem != "overrun" {
		t.Fatalf("got %+v", st)
	}
}

func TestRunsFromPings(t *testing.T) {
	code := int32(3)
	ps := []Ping{
		{ID: "1", Kind: "start", Time: at("2026-01-01T03:00:00Z")},
		{ID: "2", Kind: "success", Time: at("2026-01-01T03:00:10Z")},
		{ID: "3", Kind: "start", RunID: "a", Time: at("2026-01-02T03:00:00Z")},
		{ID: "4", Kind: "start", RunID: "b", Time: at("2026-01-02T03:00:01Z")},
		{ID: "5", Kind: "fail", RunID: "a", ExitCode: &code, Time: at("2026-01-02T03:00:05Z")},
		{ID: "6", Kind: "success", Time: at("2026-01-03T03:00:00Z")}, // no start
	}
	rs := runsFromPings(ps)
	if len(rs) != 4 {
		t.Fatalf("runs: %+v", rs)
	}
	if rs[3].DurationMs != 10_000 || rs[3].Status != "succeeded" {
		t.Errorf("first run %+v", rs[3])
	}
	if rs[2].Status != "failed" || rs[2].DurationMs != 5000 || *rs[2].ExitCode != 3 {
		t.Errorf("run a %+v", rs[2])
	}
	if rs[1].Status != "running" {
		t.Errorf("run b %+v", rs[1])
	}
	if rs[0].Status != "succeeded" || rs[0].DurationMs != 0 {
		t.Errorf("lone success %+v", rs[0])
	}
}

func TestParseSignal(t *testing.T) {
	for sig, want := range map[string]string{"": "success", "start": "start", "fail": "fail", "0": "success", "1": "fail", "log": "log"} {
		if k, _, err := ParseSignal(sig); err != nil || k != want {
			t.Errorf("%q: %s %v", sig, k, err)
		}
	}
	for _, bad := range []string{"256", "-1", "nope"} {
		if _, _, err := ParseSignal(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
