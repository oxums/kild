package statuspage

import "testing"

func TestIsProduction(t *testing.T) {
	names := "production, prod"
	for _, c := range []struct {
		name      string
		protected bool
		want      bool
	}{
		{"production", false, true},
		{"Prod", false, true},
		{" PRODUCTION ", false, true},
		{"staging", false, false},
		{"staging", true, true}, // protected counts as production
		{"pr-12", false, false},
		{"", false, false},
	} {
		if got := IsProduction(c.name, c.protected, names); got != c.want {
			t.Errorf("IsProduction(%q, %v) = %v, want %v", c.name, c.protected, got, c.want)
		}
	}
	if IsProduction("production", false, "") {
		t.Error("no names: only protected environments are production")
	}
}

func TestSelectionDefaults(t *testing.T) {
	var s Selection // nothing chosen yet
	if !s.EnvShown("e1", true) || s.EnvShown("e2", false) {
		t.Fatal("default: production shown, others hidden")
	}
	if !s.ServiceShown("e1", "r1", true) || s.ServiceShown("e1", "r1", false) {
		t.Fatal("a new service follows statuspage.page.new_services")
	}
	s = Selection{Environments: map[string]bool{"e1": false, "e2": true}, Services: map[string]bool{"e1/r1": false, "e1/r2": true}}
	if s.EnvShown("e1", true) || !s.EnvShown("e2", false) {
		t.Fatal("a choice overrides the production rule")
	}
	if s.ServiceShown("e1", "r1", true) || !s.ServiceShown("e1", "r2", false) {
		t.Fatal("a choice overrides the new-service default")
	}
	if !s.ServiceShown("e1", "r3", true) || s.ServiceShown("e1", "r3", false) || s.Chosen("e1", "r3") || !s.Chosen("e1", "r1") {
		t.Fatal("an unchosen service is new")
	}
}

func TestLegacy(t *testing.T) {
	if _, ok := Legacy(" , ", []string{"e1"}); ok {
		t.Fatal("an empty list was never configured")
	}
	s, ok := Legacy("e1, gone", []string{"e1", "e2"})
	if !ok || !s.EnvShown("e1", false) || s.EnvShown("e2", true) || len(s.Environments) != 2 {
		t.Fatalf("legacy: exactly the listed environments: %+v", s)
	}
}
