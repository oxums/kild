package coding

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestGitHost pins host normalisation (D306 edge cases 1-4): case, URLs,
// user info, the default port, a trailing dot, IPv6, and refusals that say
// what to type instead (SSH addresses, plain HTTP, non-ASCII, bad ports).
func TestGitHost(t *testing.T) {
	for in, want := range map[string]string{
		"github.com":                          "github.com",
		"  GitHub.COM ":                       "github.com",
		"https://github.com/acme/api.git":     "github.com",
		"HTTPS://user:tok@GitLab.com:443/a/b": "gitlab.com",
		"github.com:443":                      "github.com",
		"git.example.com:8443":                "git.example.com:8443",
		"git.example.com:08443":               "git.example.com:8443",
		"github.com.":                         "github.com",
		"me@github.com/acme":                  "github.com",
		"[::1]:8443":                          "[::1]:8443",
		"[::1]":                               "[::1]",
		"forgejo":                             "forgejo",
	} {
		if got, err := GitHost(in); err != nil || got != want {
			t.Errorf("%q: %q %v, want %q", in, got, err, want)
		}
	}
	for in, why := range map[string]string{
		"":                        "empty",
		"git@github.com:acme/api": "SSH",
		"http://github.com":       "HTTPS only",
		"ftp://github.com":        "HTTPS only",
		"bücher.de":               "punycode",
		"exa mple.com":            "not a host",
		"host:0":                  "1 to 65535",
		"host:70000":              "1 to 65535",
		"-bad.com":                "not a host",
		"https://":                "not a URL",
	} {
		if _, err := GitHost(in); err == nil || !strings.Contains(err.Error()+problemDetail(err), why) {
			t.Errorf("%q: %v, want %q", in, err, why)
		}
	}
}

func problemDetail(err error) string {
	if p, ok := err.(*Problem); ok {
		return p.Detail
	}
	return ""
}

func TestTokenHint(t *testing.T) {
	for in, want := range map[string]string{
		"ghp_" + strings.Repeat("a", 32) + "WXYZ":                 "ghp_…WXYZ",
		"github_pat_11ABCDEFG" + strings.Repeat("b", 60) + "1234": "github_pat_…1234",
		"glpat-" + strings.Repeat("c", 16) + "9876":               "glpat-…9876",
		strings.Repeat("d", 36) + "ffff":                          "…ffff",
		"short-12chr!":                                            "…chr!",
		"tiny":                                                    "…",
	} {
		if got := tokenHint(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// gitToken is the dev box's helper token, from the setup's environment.
func (w *devWorld) gitToken(id string) string {
	w.t.Helper()
	w.boxes.mu.Lock()
	defer w.boxes.mu.Unlock()
	token := ""
	for _, e := range w.boxes.execs {
		if tok := e.Env["KILD_TOKEN"]; strings.HasPrefix(tok, "kdbx_"+id+".") {
			token = tok
		}
	}
	if token == "" {
		w.t.Fatal("no helper token")
	}
	return token
}

// TestGitCredentialStore pins storage (edge cases 5-10): the token is sealed
// at rest and tied to its record, listed without it, replaced per host,
// refused with a line break, capped per person, removed with a 404 when gone.
func TestGitCredentialStore(t *testing.T) {
	w := newDevWorld(t)
	const tok = "ghp_PERSONALtoken0123456789abcdef"
	c, err := w.d.SetGitCredential(w.ctx, "usr_a", GitCredentialSet{Host: "https://GitHub.com/acme/web", Username: " octo ", Token: " " + tok + "\n"})
	must(t, err)
	if c.Host != "github.com" || c.Username != "octo" || c.Hint != "ghp_…cdef" {
		t.Fatalf("%+v", c)
	}
	rec, err := w.st.GetRecord(w.ctx, KindGitCredential, "usr_a:github.com")
	must(t, err)
	if strings.Contains(string(rec.Data), "PERSONAL") || rec.Scope != "user" || rec.ScopeID != "usr_a" {
		t.Fatalf("sealed at rest: %s", rec.Data)
	}
	list, err := w.d.GitCredentials(w.ctx, "usr_a")
	must(t, err)
	raw, _ := json.Marshal(list)
	if len(list) != 1 || strings.Contains(string(raw), "PERSONAL") || strings.Contains(string(raw), "kild:enc") {
		t.Fatalf("listed without the token: %s", raw)
	}
	if other, _ := w.d.GitCredentials(w.ctx, "usr_b"); len(other) != 0 {
		t.Fatal("only your own")
	}
	created := list[0].CreatedAt
	time.Sleep(5 * time.Millisecond)
	c, err = w.d.SetGitCredential(w.ctx, "usr_a", GitCredentialSet{Host: "github.com:443", Token: "ghp_SECONDtoken0123456789abcdef99"})
	must(t, err)
	list, _ = w.d.GitCredentials(w.ctx, "usr_a")
	if len(list) != 1 || list[0].Hint != "ghp_…ef99" || list[0].Username != "" || !list[0].CreatedAt.Equal(created) || !c.UpdatedAt.After(created) {
		t.Fatalf("replaced, created kept: %+v", list[0])
	}
	for _, bad := range []GitCredentialSet{{Host: "github.com", Token: "a\nb"}, {Host: "github.com", Token: "tok", Username: "a\rb"}, {Host: "github.com", Token: "  "}, {Host: "git@github.com:a/b", Token: "x"}} {
		if _, err := w.d.SetGitCredential(w.ctx, "usr_a", bad); problemCode(err) == "" {
			t.Fatalf("%+v: %v", bad, err)
		}
	}
	w.set(SetDevGitMax.Key, 2)
	_, err = w.d.SetGitCredential(w.ctx, "usr_a", GitCredentialSet{Host: "gitlab.com", Token: "glpat-xxxxxxxxxxxxxxxxxxxx"})
	must(t, err)
	if _, err := w.d.SetGitCredential(w.ctx, "usr_a", GitCredentialSet{Host: "codeberg.org", Token: "x"}); problemCode(err) != "quota" || !strings.Contains(problemDetail(err), "devbox.git.max_credentials") {
		t.Fatalf("quota: %v", err)
	}
	if _, err := w.d.SetGitCredential(w.ctx, "usr_a", GitCredentialSet{Host: "GITLAB.com", Token: "glpat-yyyyyyyyyyyyyyyyyyyy"}); err != nil {
		t.Fatalf("replacing at the cap is fine: %v", err)
	}
	must(t, w.d.DeleteGitCredential(w.ctx, "usr_a", "GitLab.com"))
	if err := w.d.DeleteGitCredential(w.ctx, "usr_a", "gitlab.com"); problemCode(err) != "not_found" {
		t.Fatalf("gone: %v", err)
	}
}

// TestGitCredentialPrecedence pins the helper (edge cases 11-20): the owner's
// own credential wins for its host for every operation, case and the
// default port do not matter, other hosts get it within the host scope,
// plain HTTP never does, the repository scope limits it to the dev box's
// repository, off and a token copied into another record fall back to the
// source's read credential; last use is saved at most once per interval;
// erase with that token marks it refused, store clears it, other
// operations and a stale token change nothing.
func TestGitCredentialPrecedence(t *testing.T) {
	w := newDevWorld(t)
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
	if b.GitHost != "github.com" || !b.GitHelper {
		t.Fatalf("host noted: %+v", b)
	}
	token := w.gitToken(b.ID)
	get := func(in string) string {
		t.Helper()
		out, err := w.d.GitCredential(w.ctx, token, "get", in)
		must(t, err)
		return out
	}
	own := "protocol=https\nhost=github.com\npath=acme/web.git\n"
	if out := get(own); !strings.Contains(out, "password="+testPassword) {
		t.Fatalf("no personal one: the source's read credential: %q", out)
	}
	const mine = "ghp_MINEmine0123456789abcdefABCD"
	_, err := w.d.SetGitCredential(w.ctx, "usr_a", GitCredentialSet{Host: "github.com", Token: mine})
	must(t, err)
	_, err = w.d.SetGitCredential(w.ctx, "usr_a", GitCredentialSet{Host: "git.example.com:8443", Username: "me", Token: "forgejo0123456789abcdef"})
	must(t, err)
	_, err = w.d.SetGitCredential(w.ctx, "usr_b", GitCredentialSet{Host: "gitlab.com", Token: "glpat-someone-elses-token"})
	must(t, err)
	for in, want := range map[string]string{
		own: "username=x-access-token\npassword=" + mine + "\n",
		"protocol=https\r\nhost=GitHub.com:443\r\npath=acme/web.git\r\n": "username=x-access-token\npassword=" + mine + "\n",
		"protocol=https\nhost=github.com\npath=acme/fork.git\n":          "username=x-access-token\npassword=" + mine + "\n",
		"protocol=https\nhost=github.com\n":                              "username=x-access-token\npassword=" + mine + "\n",
		"protocol=https\nhost=git.example.com:8443\n":                    "username=me\npassword=forgejo0123456789abcdef\n",
		"protocol=http\nhost=github.com\npath=acme/web.git\n":            "",
		"protocol=https\nhost=gitlab.com\n":                              "",
		"protocol=https\nhost=git.example.com\n":                         "",
	} {
		if out := get(in); out != want {
			t.Errorf("%q: %q, want %q", in, out, want)
		}
	}

	// Last use: saved once, then not again within the interval.
	c, _ := w.d.GitCredentialFor(w.ctx, "usr_a", "github.com")
	if c.LastUsedAt == nil {
		t.Fatal("last use saved")
	}
	first := *c.LastUsedAt
	get(own)
	if c, _ = w.d.GitCredentialFor(w.ctx, "usr_a", "GITHUB.com"); !c.LastUsedAt.Equal(first) {
		t.Fatal("within devbox.git.last_used_interval: not written again")
	}

	// Erase and store.
	op := func(op, in string) {
		t.Helper()
		out, err := w.d.GitCredential(w.ctx, token, op, in)
		if err != nil || out != "" {
			t.Fatalf("%s: %q %v", op, out, err)
		}
	}
	op("erase", own+"username=x-access-token\npassword=not-mine\n")
	op("capability", own)
	if c, _ = w.d.GitCredentialFor(w.ctx, "usr_a", "github.com"); c.RejectedAt != nil {
		t.Fatal("erasing another password marks nothing")
	}
	op("erase", own+"username=x-access-token\npassword="+mine+"\n")
	if c, _ = w.d.GitCredentialFor(w.ctx, "usr_a", "github.com"); c.RejectedAt == nil {
		t.Fatal("refused")
	}
	if p, err := w.d.GitPush(w.ctx, b, "usr_a"); err != nil || p.State != PushRejected || !strings.Contains(p.Message, "git-credentials add github.com") {
		t.Fatalf("%+v %v", p, err)
	}
	if out := get(own); !strings.Contains(out, mine) {
		t.Fatal("a refused token is still the one git gets: the failure says what is wrong")
	}
	op("store", own+"username=x-access-token\npassword="+mine+"\n")
	if c, _ = w.d.GitCredentialFor(w.ctx, "usr_a", "github.com"); c.RejectedAt != nil {
		t.Fatal("a push that worked clears it")
	}

	// A stale token (replaced meanwhile) is never written over.
	rec, _ := w.d.gitCred(w.ctx, "usr_a", "github.com")
	_, err = w.d.SetGitCredential(w.ctx, "usr_a", GitCredentialSet{Host: "github.com", Token: mine + "2"})
	must(t, err)
	must(t, w.d.touchGitCred(w.ctx, "usr_a", "github.com", rec.Token, func(c *gitCredRecord) (bool, bool) { c.Username = "stale"; return true, false }))
	if c, _ = w.d.GitCredentialFor(w.ctx, "usr_a", "github.com"); c.Username == "stale" {
		t.Fatal("stale write")
	}

	// Scope: repository, then off.
	w.set(SetDevGitScope.Key, GitScopeRepository)
	if out := get(own); !strings.Contains(out, mine+"2") {
		t.Fatalf("its own repository: %q", out)
	}
	if out := get("protocol=https\nhost=github.com\npath=acme/fork.git\n"); out != "" {
		t.Fatalf("another repository falls back to the source, which has nothing for it: %q", out)
	}
	if out := get("protocol=https\nhost=github.com\n"); strings.Contains(out, mine) {
		t.Fatalf("no path, no way to tell: not personal: %q", out)
	}
	w.set(SetDevGitScope.Key, GitScopeOff)
	if out := get(own); !strings.Contains(out, testPassword) {
		t.Fatalf("off: the source's read credential: %q", out)
	}
	if p, _ := w.d.GitPush(w.ctx, b, "usr_a"); p.State != PushOff || !strings.Contains(p.Message, "devbox.git.personal_scope") {
		t.Fatalf("%+v", p)
	}
	w.set(SetDevGitScope.Key, GitScopeHost)

	// A sealed token copied into another person's record does not open.
	recA, err := w.st.GetRecord(w.ctx, KindGitCredential, "usr_a:github.com")
	must(t, err)
	recA.ID, recA.ScopeID = "usr_c:github.com", "usr_c"
	must(t, w.st.PutRecord(w.ctx, recA))
	c2 := w.wait(w.create("usr_c", DevboxCreate{Name: "c"}).ID, DevRunning)
	if out, err := w.d.GitCredential(w.ctx, w.gitToken(c2.ID), "get", own); err != nil || !strings.Contains(out, testPassword) {
		t.Fatalf("copied token: falls back to the source: %q %v", out, err)
	}
}

// TestGitPushState pins the push hint (edge cases 21-24): the setup log and
// the API say when pushes will fail and the exact fix; no helper without
// server.public_url; unknown before the host is known.
func TestGitPushState(t *testing.T) {
	w := newDevWorld(t)
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
	_, log, err := w.d.Get(w.ctx, b.ID)
	must(t, err)
	if !strings.Contains(strings.Join(log, "\n"), "kild devbox git-credentials add github.com") {
		t.Fatalf("the log says how to push:\n%s", strings.Join(log, "\n"))
	}
	p, err := w.d.GitPush(w.ctx, b, "usr_a")
	must(t, err)
	if p.State != PushNoCredential || p.Host != "github.com" || !strings.Contains(p.Message, "read-only") {
		t.Fatalf("%+v", p)
	}
	_, err = w.d.SetGitCredential(w.ctx, "usr_a", GitCredentialSet{Host: "github.com", Token: "ghp_0123456789abcdef0123"})
	must(t, err)
	if p, _ = w.d.GitPush(w.ctx, b, "usr_a"); p.State != PushReady || p.Credential == nil || p.Message != "" {
		t.Fatalf("%+v", p)
	}
	if st, _ := pushState(&Devbox{GitHost: "github.com"}, nil); st != PushNoHelper {
		t.Fatal(st)
	}
	if st, _ := pushState(&Devbox{GitHelper: true}, nil); st != PushUnknown {
		t.Fatal(st)
	}

	w.d.KildURL = func() string { return "" }
	w.boxes.mu.Lock()
	w.boxes.origin = "git@github.com:acme/web.git\n" // an SSH origin: no host for HTTPS credentials
	w.boxes.mu.Unlock()
	n := w.wait(w.create("usr_a", DevboxCreate{Name: "n"}).ID, DevRunning)
	if n.GitHelper || n.GitHost != "" {
		t.Fatalf("%+v", n)
	}
	_, log, _ = w.d.Get(w.ctx, n.ID)
	if !strings.Contains(strings.Join(log, "\n"), "server.public_url") {
		t.Fatal("the log says why there is no helper")
	}
}
