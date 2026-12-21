package main

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestAccessSetFlags(t *testing.T) {
	p := cliPolicy{Protected: true, Methods: cliMethods{Password: true, Kild: &cliAllow{Allow: []string{"@a.com"}}}, Bypass: []string{"/healthz"}}
	o := accessSetOpts{
		addMethod: []string{"tokens"}, removeMethod: []string{"password"},
		allow:    []string{"email=@example.com", "ana@gmail.com", "kild=@b.com"}, // the bare entry belongs to email
		disallow: []string{"kild=@a.com"}, ssoProvider: "any",
		addIP: []string{"10.0.0.0/8", "10.0.0.0/8"}, addBypass: []string{"/webhooks/*"}, removeBypass: []string{"/healthz"}, session: "12h",
	}
	given, err := o.apply(&p)
	if err != nil || !given {
		t.Fatal(given, err)
	}
	m := p.Methods
	if m.Password || !m.Tokens || m.Email == nil || !slices.Equal(m.Email.Allow, []string{"@example.com", "ana@gmail.com"}) ||
		!slices.Equal(m.Kild.Allow, []string{"@b.com"}) || m.SSO == nil || m.SSO.Provider != "" ||
		!slices.Equal(m.Addresses, []string{"10.0.0.0/8"}) || !slices.Equal(p.Bypass, []string{"/webhooks/*"}) || p.Session != 43200 {
		t.Fatalf("got %+v / %+v %+v %+v", p, m.Email, m.Kild, m.SSO)
	}
	if given, _ := (accessSetOpts{}).apply(&p); given {
		t.Fatal("no flags: nothing given")
	}
	for _, bad := range []accessSetOpts{
		{protect: true, public: true},
		{addMethod: []string{"magic"}},
		{allow: []string{"@example.com"}}, // no way in named
		{session: "30s"},
		{session: "400d"},
	} {
		q := cliPolicy{}
		if _, err := bad.apply(&q); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
	q := cliPolicy{Protected: true, Session: 3600}
	if _, err := (accessSetOpts{session: "default"}).apply(&q); err != nil || q.Session != 0 {
		t.Fatal("default session", q.Session, err)
	}
}

func TestCheckPolicy(t *testing.T) {
	ok := []cliPolicy{
		{},
		{Protected: true, Methods: cliMethods{Kild: &cliAllow{}}},
		{Protected: true, Methods: cliMethods{Addresses: []string{"203.0.113.7", "2001:db8::/32"}}, Paths: []string{"/admin/*"}, Bypass: []string{"/healthz", "/hooks/"}},
	}
	for _, p := range ok {
		if err := checkPolicy(p, "web"); err != nil {
			t.Errorf("%+v: %v", p, err)
		}
	}
	bad := map[string]cliPolicy{
		"--add-method":            {Protected: true},
		"--allow email=":          {Protected: true, Methods: cliMethods{Email: &cliAllow{}}},
		"--disallow kild=nobody":  {Protected: true, Methods: cliMethods{Kild: &cliAllow{Allow: []string{"nobody"}}}},
		"--remove-ip 10.0.0.300":  {Protected: true, Methods: cliMethods{Addresses: []string{"10.0.0.300"}}},
		"--remove-bypass healthz": {Protected: true, Methods: cliMethods{Password: true}, Bypass: []string{"healthz"}},
		"--remove-path /a*b":      {Protected: true, Methods: cliMethods{Password: true}, Paths: []string{"/a*b"}},
		"--remove-host https://x": {Protected: true, Methods: cliMethods{Password: true}, Hosts: []string{"https://x"}},
	}
	for fix, p := range bad {
		err := checkPolicy(p, "web")
		var ce *cliError
		if !errors.As(err, &ce) || ce.Code != "invalid" || !strings.Contains(ce.Cmd, fix) {
			t.Errorf("%s: %+v", fix, err)
		}
	}
}

func TestAccessDiffAndDanger(t *testing.T) {
	pub := cliPolicy{Methods: cliMethods{Password: true}}
	prot := cliPolicy{Protected: true, Methods: cliMethods{Password: true}}
	if d := policyDiff(pub, prot); !slices.Equal(d, []string{"- public", "+ protected"}) {
		t.Fatal(d)
	}
	if d := policyDiff(prot, prot); len(d) != 0 {
		t.Fatal(d)
	}
	if len(accessDanger(prot, pub)) != 1 {
		t.Fatal("turning protection off asks")
	}
	open := cliPolicy{Protected: true, Methods: cliMethods{Email: &cliAllow{Allow: []string{"*"}}, SSO: &cliAllow{}, Addresses: []string{"0.0.0.0/0"}}, Bypass: []string{"/*"}}
	if d := accessDanger(prot, open); len(d) != 4 {
		t.Fatalf("each way it opens up: %q", d)
	}
	if d := accessDanger(pub, open); len(d) != 0 {
		t.Fatalf("protecting a public service is never dangerous: %q", d)
	}
	if d := accessDanger(open, open); len(d) != 0 {
		t.Fatalf("already open: nothing new to ask about: %q", d)
	}
}

func TestDecodePolicy(t *testing.T) {
	y := "# a comment\nprotected: true\nmethods:\n  kild: {}\n  email: {allow: [\"@example.com\"]}\nbypass: [/healthz]\nsessionSeconds: 3600\n"
	p, err := decodePolicy([]byte(y), "web")
	if err != nil || !p.Protected || p.Methods.Kild == nil || p.Methods.Email.Allow[0] != "@example.com" || p.Bypass[0] != "/healthz" || p.Session != 3600 {
		t.Fatalf("yaml: %+v %v", p, err)
	}
	j := `{"protected":true,"methods":{"tokens":true,"sso":{"provider":"google"}}}`
	if p, err := decodePolicy([]byte(j), "web"); err != nil || !p.Methods.Tokens || p.Methods.SSO.Provider != "google" {
		t.Fatalf("json: %+v %v", p, err)
	}
	for in, want := range map[string]string{
		"protect: true\n": "invalid",
		`{"protected":true,"methods":{"pasword":true}}`: "invalid",
		`{"policy":{"protected":true}}`:                 "jq .policy",
		"# only comments\n":                             "empty",
	} {
		_, err := decodePolicy([]byte(in), "web")
		var ce *cliError
		if !errors.As(err, &ce) || (ce.Code != want && !strings.Contains(ce.Cmd, want)) {
			t.Errorf("%q: %+v", in, err)
		}
	}
}

func TestStripErrorHead(t *testing.T) {
	in := "# Not applied, fix it:\n#   bad\n#   worse\n# Access policy\nprotected: true\n"
	if got := string(stripErrorHead([]byte(in))); got != "# Access policy\nprotected: true\n" {
		t.Fatalf("%q", got)
	}
	if got := string(stripErrorHead([]byte("protected: true\n"))); got != "protected: true\n" {
		t.Fatalf("%q", got)
	}
}

func TestDecodePolicyBOMAndMessage(t *testing.T) {
	if p, err := decodePolicy([]byte("\xef\xbb\xbf{\"protected\":true,\"methods\":{\"tokens\":true}}"), "web"); err != nil || !p.Methods.Tokens {
		t.Fatalf("a BOM is skipped: %+v %v", p, err)
	}
	_, err := decodePolicy([]byte("methods:\n  pasword: true\n"), "web")
	if err == nil || strings.Contains(err.Error(), "main.") || !strings.Contains(err.Error(), "pasword") {
		t.Fatalf("the typo is named without Go type names: %v", err)
	}
}
