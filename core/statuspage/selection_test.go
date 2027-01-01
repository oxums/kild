package statuspage

import "testing"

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
