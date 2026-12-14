package gates

import (
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
)

func at(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestWindowOpenRecurring(t *testing.T) {
	// Fridays 18:00 Rome for 62 hours: the weekend freeze.
	w := Window{Name: "weekend", Kind: WindowDeny, Schedule: "0 18 * * 5", Minutes: 62 * 60, TimeZone: "Europe/Rome"}
	if err := w.Validate(); err != nil {
		t.Fatal(err)
	}
	open, end := w.Open(at(t, "2026-12-19T09:00:00Z")) // Saturday 10:00 in Rome
	if !open || !end.Equal(at(t, "2026-12-21T07:00:00Z")) {
		t.Fatalf("Saturday: open=%v end=%v, want open until Monday 08:00 Rome", open, end)
	}
	if open, _ := w.Open(at(t, "2026-12-21T09:00:00Z")); open {
		t.Fatal("Monday 10:00 Rome: still open")
	}
	if next := w.NextOpen(at(t, "2026-12-21T09:00:00Z")); !next.Equal(at(t, "2026-12-25T17:00:00Z")) {
		t.Fatalf("next opening %v, want Friday 18:00 Rome", next)
	}
}

func TestEvaluate(t *testing.T) {
	now := at(t, "2026-12-19T09:00:00Z")
	from, until := now.Add(-time.Hour), now.Add(time.Hour)
	freeze := Window{Name: "launch", Kind: WindowDeny, From: &from, Until: &until, Exempt: []string{deploy.TriggerRollback}}
	office := Window{Name: "office", Kind: WindowAllow, Schedule: "0 9 * * 1-5", Minutes: 8 * 60, TimeZone: "UTC"}

	if st := Evaluate([]Window{freeze}, deploy.TriggerManual, now); !st.Blocked || st.Window != "launch" || !st.Until.Equal(until) || !strings.Contains(st.Reason, "launch") {
		t.Errorf("open freeze: %+v", st)
	}
	if st := Evaluate([]Window{freeze}, deploy.TriggerRollback, now); st.Blocked {
		t.Errorf("an exempt rollback was held: %+v", st)
	}
	off := freeze
	off.Disabled = true
	if st := Evaluate([]Window{off}, deploy.TriggerManual, now); st.Blocked {
		t.Errorf("a disabled freeze held: %+v", st)
	}
	// Saturday: outside office hours, so it waits for Monday 09:00.
	if st := Evaluate([]Window{office}, deploy.TriggerManual, now); !st.Blocked || !st.Until.Equal(at(t, "2026-12-21T09:00:00Z")) {
		t.Errorf("outside the deploy window: %+v", st)
	}
	// Inside office hours a freeze still wins.
	monday := at(t, "2026-12-21T10:00:00Z")
	mf, mu := monday.Add(-time.Minute), monday.Add(time.Minute)
	if st := Evaluate([]Window{office, {Name: "f", Kind: WindowDeny, From: &mf, Until: &mu}}, deploy.TriggerPush, monday); !st.Blocked || st.Window != "f" {
		t.Errorf("deny should beat allow: %+v", st)
	}
	if st := Evaluate([]Window{office}, deploy.TriggerPush, monday); st.Blocked {
		t.Errorf("inside the deploy window: %+v", st)
	}
}

func TestPolicyValidate(t *testing.T) {
	bad := []Policy{
		{Approval: &ApprovalRule{Enabled: true, Triggers: []string{"teleport"}}},
		{Approval: &ApprovalRule{Enabled: true, Required: 11}},
		{Windows: []Window{{Name: "x", Kind: WindowDeny, Schedule: "0 1 * * *"}}},
		{Windows: []Window{{Name: "x", Kind: "maybe", Schedule: "0 1 * * *", Minutes: 5}}},
		{Windows: []Window{{Name: "x", Kind: WindowDeny, Schedule: "0 1 * * *", Minutes: 5, TimeZone: "Mars/Olympus"}}},
		{OnConflict: "merge"},
	}
	for i, p := range bad {
		if err := p.Validate(); err == nil {
			t.Errorf("policy %d validated: %+v", i, p)
		}
	}
	good := Policy{Approval: &ApprovalRule{Enabled: true}, Windows: []Window{{Name: "x", Kind: WindowDeny, Schedule: "0 1 * * *", Minutes: 5}}}
	if err := good.Validate(); err != nil || good.Windows[0].ID == "" {
		t.Fatalf("good policy: %v (window id %q)", err, good.Windows[0].ID)
	}
	a := good.Approval
	if !a.Needs(deploy.TriggerPush) || a.Needs(deploy.TriggerRollback) {
		t.Error("default triggers: push needs approval, rollback does not")
	}
}
