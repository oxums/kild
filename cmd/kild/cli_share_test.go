package main

import "testing"

func TestParseShareFor(t *testing.T) {
	for in, want := range map[string]int{"": 0, " ": 0, "1m": 60, "90m": 5400, "1h": 3600, "1.5h": 5400, "2d": 172800, "1h30m": 5400, "61.4s": 61} {
		got, err := parseShareFor("for", in)
		if err != nil || got != want {
			t.Errorf("parseShareFor(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"30s", "0m", "-1h", "abc", "1x", "d"} {
		if _, err := parseShareFor("for", in); err == nil {
			t.Errorf("parseShareFor(%q) accepted", in)
		}
	}
}

func TestAccessProblems(t *testing.T) {
	var a cliAccess
	a.Ready.Routers = false
	if len(accessProblems(a, "web")) != 0 {
		t.Fatal("a public service has no problems")
	}
	a.Policy.Protected = true
	a.Policy.Methods.Password = true
	a.Policy.Methods.Email = &cliAllow{}
	a.Ready.Routers = true
	ps := accessProblems(a, "web")
	if len(ps) != 2 || ps[0].Cmd != "kild access password set web" || ps[1].Cmd != "kild config set notify.smtp.host smtp.example.com" {
		t.Fatalf("got %+v", ps)
	}
}
