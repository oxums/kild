package superuser

import (
	"strings"
	"testing"
)

func TestCheckErrors(t *testing.T) {
	cases := []struct {
		s    Setup
		want string
	}{
		{Setup{From: []Source{{Value: &Fields{URL: "/"}}}}, "x.kind: say what it gives"},
		{Setup{Kind: KindURL}, "x.from: list at least one source"},
		{Setup{Kind: KindURL, From: []Source{{Logs: &Logs{Match: Match{Regex: "(unclosed"}}}}}, "x.from[0].logs.regex \"(unclosed\""},
		{Setup{Kind: KindURL, From: []Source{{Logs: &Logs{Match: Match{Regex: "(a)", Group: "2"}}}}}, "x.from[0].logs.group 2"},
		{Setup{Kind: KindURL, From: []Source{{Command: &Command{Run: []string{"x"}, Match: Match{Regex: "a", Group: "url"}}}}}, "x.from[0].command.group \"url\""},
		{Setup{Kind: KindCredentials, From: []Source{{Env: &Env{User: "U"}}}}, "x.from[0].env.password"},
		{Setup{Kind: KindURL, From: []Source{{Env: &Env{URL: "U"}, Value: &Fields{URL: "/"}}}}, "exactly one of"},
		{Setup{Kind: KindURL, From: []Source{{Logs: &Logs{Stream: "stdout", Match: Match{Regex: "a"}}}}}, "use runtime or build"},
	}
	for _, c := range cases {
		err := c.s.Check("x")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: got %v, want %q", c.s, err, c.want)
		}
	}
	ok := Setup{Kind: KindURL, From: []Source{{Logs: &Logs{Match: Match{Regex: `(?P<url>https?://\S+)`, Rewrite: "public"}}}}}
	if err := ok.Check("x"); err != nil || ok.From[0].Logs.Stream != "runtime" {
		t.Fatalf("valid setup: %v, stream %q", err, ok.From[0].Logs.Stream)
	}
}

func TestFind(t *testing.T) {
	pb := []string{
		"2026/12/15 10:00:00 Server started at http://0.0.0.0:8080",
		"(!) Launch the URL below in the browser if it hasn't been open already to create your first superuser account:",
		"http://0.0.0.0:8080/_/#/pbinstall/eyJhbGciOiJIUzI1NiJ9.eyJpZCI6IngifQ.sig1",
		"http://0.0.0.0:8080/_/#/pbinstall/eyJhbGciOiJIUzI1NiJ9.eyJpZCI6InkifQ.sig2",
	}
	m := Match{Regex: `(?P<url>https?://\S+/_/#/pbinstall/\S+)`}
	re, err := m.Compile()
	if err != nil {
		t.Fatal(err)
	}
	var got Fields
	for _, l := range pb { // oldest first: the first match wins
		if f, ok := m.Find(re, KindCredentials, l); ok {
			got = f
			break
		}
	}
	if !strings.HasSuffix(got.URL, ".sig1") || got.Password != "" {
		t.Fatalf("first match by named group: %+v", got)
	}
	if u := Rewrite(got.URL, "https://pb-x1.apps.example.com"); u != "https://pb-x1.apps.example.com/_/#/pbinstall/eyJhbGciOiJIUzI1NiJ9.eyJpZCI6IngifQ.sig1" {
		t.Fatalf("rewrite %s", u)
	}
	if u := Rewrite("/ghost/#/setup", "https://g.example.com/"); u != "https://g.example.com/ghost/#/setup" {
		t.Fatalf("path join %s", u)
	}
	if p := Port(got.URL); p != "8080" {
		t.Fatalf("port %q", p)
	}

	// Named user and password groups; an unnamed group goes by kind.
	cred := Match{Regex: `user: (?P<user>\S+)\s+password: (?P<password>\S+)`}
	re, _ = cred.Compile()
	if f, ok := cred.Find(re, KindCredentials, "user: a@b.c\npassword: s3cret\n"); !ok || f.User != "a@b.c" || f.Password != "s3cret" {
		t.Fatalf("named groups %+v", f)
	}
	plain := Match{Regex: `token=(\w+)`}
	re, _ = plain.Compile()
	if f, _ := plain.Find(re, KindCredentials, "x token=abc y"); f.Password != "abc" {
		t.Fatalf("group 1 as password %+v", f)
	}
	whole := Match{Regex: `https://\S+`, Group: "0"}
	re, _ = whole.Compile()
	if f, _ := whole.Find(re, KindURL, "open https://x/y now"); f.URL != "https://x/y" {
		t.Fatalf("group 0 as url %+v", f)
	}
}
