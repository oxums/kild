package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/core/termshare"
	livev1 "github.com/lu2000luk/kild/gen/kild/live/v1"
)

// Shared terminals (D402): each threat of docs/37-share-terminal.md has its test here.

type shareMade struct {
	Token, Path string
	Share       struct {
		ID, State, Hash, Audience string
		Uses, MaxUses             int
	}
}

type shareList struct {
	Shares []struct {
		ID, State, Blocked, Hash, CreatedByName string
		Uses                                    int
	}
	Sessions []struct {
		ID, ShareID, Name, Address, Client, Reason, EndedBy, Hash string
		Live, Connected                                           bool
		IdleSince                                                 *time.Time
	}
	Limits struct {
		Enabled, Everyone bool
		Reason            string
		MaxUses           int
	}
}

type joinedOut struct {
	SessionToken, Service, Maker string
	EndsAt                       time.Time
}

type guestBye struct{ Type, ErrorCode, Title, Detail, Reason, By, ID string }

type shared struct {
	h     *harness
	owner *client
	p     created
	res   string
}

func sharedHarness(t *testing.T, opts ...func(*api.Options)) *shared {
	h := newHarness(t, append(opts, func(o *api.Options) { // before the server starts: its first check would wait for the default
		if err := o.Config.Set(config.Ref{Scope: config.ScopeInstance}, "terminal.share.check_interval", 100, ""); err != nil {
			t.Fatal(err)
		}
	})...)
	h.fakes()
	s := &shared{h: h, owner: h.setupOwner()}
	s.p = s.owner.project("shared")
	s.res = deployed(t, s.owner, s.p.Environment.ID, "web")
	return s
}

func (s *shared) share(c *client, body map[string]any) shareMade {
	s.h.t.Helper()
	var out shareMade
	c.ok("POST", "/v1/resources/"+s.res+"/terminal-shares", body, &out)
	return out
}

func (s *shared) list(query string) shareList {
	s.h.t.Helper()
	var out shareList
	s.owner.ok("GET", "/v1/environments/"+s.p.Environment.ID+"/terminal-shares?"+query, nil, &out)
	return out
}

func (s *shared) join(c *client, token string) joinedOut {
	s.h.t.Helper()
	var out joinedOut
	c.ok("POST", "/v1/terminal-guest/join", map[string]any{"token": token, "cols": 100, "rows": 30}, &out)
	return out
}

// socket attaches to a guest session.
func (s *shared) socket(token string, origin ...string) (*websocket.Conn, *http.Response, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hdr := http.Header{}
	if len(origin) > 0 {
		hdr.Set("Origin", origin[0])
	}
	conn, res, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(s.h.srv.URL, "http")+"/v1/terminal-guest/socket", &websocket.DialOptions{HTTPHeader: hdr})
	if err == nil {
		s.h.t.Cleanup(func() { _ = conn.CloseNow() })
		b, _ := json.Marshal(map[string]any{"type": "auth", "token": token, "cols": 100, "rows": 30})
		_ = conn.Write(ctx, websocket.MessageText, b)
	}
	return conn, res, err
}

func (s *shared) enter(token string) *websocket.Conn {
	s.h.t.Helper()
	conn, _, err := s.socket(token)
	if err != nil {
		s.h.t.Fatal(err)
	}
	return conn
}

// bye reads until the socket says why it is over.
func bye(t *testing.T, conn *websocket.Conn) guestBye {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		typ, b, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("the socket closed without a reason: %v", err)
		}
		var m guestBye
		if typ == websocket.MessageText && json.Unmarshal(b, &m) == nil && (m.Type == "exit" || m.Type == "detached" || m.Type == "error") {
			return m
		}
	}
}

func say(conn *websocket.Conn, text string) {
	_ = conn.Write(context.Background(), websocket.MessageBinary, []byte(text))
}

// TestShareTerminal walks the whole way: made, looked at, used, seen by the owner, left.
func TestShareTerminal(t *testing.T) {
	s := sharedHarness(t)
	live := s.owner.dial()
	live.subscribe("env." + s.p.Environment.ID)
	made := s.share(s.owner, map[string]any{"audience": "everyone", "label": "For Bo"})
	if made.Share.State != "pending" || made.Share.MaxUses != 1 || made.Share.Hash != "" || made.Path != "/join#"+made.Token || !strings.HasPrefix(made.Token, "kild_tsh_") {
		t.Fatalf("made %+v", made)
	}
	guest := s.h.client() // no account
	var look map[string]any
	guest.ok("POST", "/v1/terminal-guest/look", map[string]any{"token": made.Token}, &look)
	if look["state"] != "ready" || look["service"] != "web" || look["maker"] != "Ada" || look["sessionSeconds"] != 3600.0 {
		t.Fatalf("look %v", look)
	}
	j := s.join(guest, made.Token)
	if !strings.HasPrefix(j.SessionToken, "kild_tgs_") || j.Maker != "Ada" || time.Until(j.EndsAt) > time.Hour || time.Until(j.EndsAt) < 50*time.Minute {
		t.Fatalf("joined %+v", j)
	}
	conn := s.enter(j.SessionToken)
	msgs, _ := readUntil(t, conn, ":/app# ")
	if msgs[0].Type != "session" || msgs[0].ID != "" {
		t.Fatalf("a guest is not told the shell's id: %+v", msgs)
	}
	say(conn, "echo kild-hi\r")
	readUntil(t, conn, "kild-hi\r\n")

	l := s.list("")
	if len(l.Shares) != 0 || len(l.Sessions) != 1 || l.Sessions[0].Name != "Guest" || !l.Sessions[0].Live || !l.Sessions[0].Connected || l.Sessions[0].Address == "" ||
		l.Sessions[0].Hash != "" || l.Sessions[0].IdleSince != nil || !l.Limits.Enabled {
		t.Fatalf("list %+v", l)
	}
	// A dropped connection comes back to the same shell; no use is spent, and what was missed is replayed.
	_ = conn.CloseNow()
	conn = s.enter(j.SessionToken)
	readUntil(t, conn, "kild-hi\r\n")
	say(conn, "exit\r")
	if b := bye(t, conn); b.Type != "exit" || b.Reason != "exited" || b.Title != "The shell has ended" || !strings.Contains(b.Detail, "Ada") {
		t.Fatalf("bye %+v", b)
	}
	eventually(t, "the session's end", func() bool {
		l := s.list("ended=true")
		return len(l.Sessions) == 1 && l.Sessions[0].Reason == "exited" && !l.Sessions[0].Live && len(l.Shares) == 1 && l.Shares[0].State == "used_up"
	})
	// The session is lost for good, and its token says why.
	if b := bye(t, s.enter(j.SessionToken)); b.Type != "error" || b.ErrorCode != "session_over" || b.Title != "The shell has ended" {
		t.Fatalf("after the end %+v", b)
	}
	seen := map[string]bool{}
	eventually(t, "the audit entries", func() bool { // the end is noted right after it is saved
		var audit struct {
			Items []struct{ Action string }
		}
		s.owner.ok("GET", "/v1/audit?limit=100", nil, &audit)
		for _, e := range audit.Items {
			seen[e.Action] = true
		}
		return seen["shell.share.created"] && seen["shell.share.used"] && seen["shell.share.ended"]
	})
	if seen["shell.opened"] {
		t.Fatal("a guest's shell is also logged as the maker's")
	}
}

// TestLookSpendsNothing: chat previews and mail scanners open links; only a join counts.
func TestLookSpendsNothing(t *testing.T) {
	s := sharedHarness(t)
	made := s.share(s.owner, map[string]any{"audience": "everyone"})
	g := s.h.client()
	for range 3 {
		g.ok("POST", "/v1/terminal-guest/look", map[string]any{"token": made.Token}, nil)
	}
	if l := s.list(""); len(l.Shares) != 1 || l.Shares[0].Uses != 0 || len(l.Sessions) != 0 {
		t.Fatalf("%+v", l)
	}
	s.join(g, made.Token)
	p := g.fails(410, "terminal_link_used", "POST", "/v1/terminal-guest/look", map[string]any{"token": made.Token})
	if !strings.Contains(p.Detail, "Ada") {
		t.Fatalf("%+v", p)
	}
	g.fails(410, "terminal_link_used", "POST", "/v1/terminal-guest/join", map[string]any{"token": made.Token})
}

// TestJoinOnceUnderRace: of many guests on the last uses, exactly as many get in as there are uses.
func TestJoinOnceUnderRace(t *testing.T) {
	s := sharedHarness(t)
	made := s.share(s.owner, map[string]any{"audience": "everyone", "maxUses": 2})
	var wg sync.WaitGroup
	codes := make(chan int, 10)
	for range 10 {
		c := s.h.client()
		wg.Go(func() {
			codes <- c.do("POST", "/v1/terminal-guest/join", map[string]any{"token": made.Token}, nil).StatusCode
		})
	}
	wg.Wait()
	close(codes)
	n := map[int]int{}
	for c := range codes {
		n[c]++
	}
	if n[200] != 2 || n[410] != 8 {
		t.Fatalf("answers %v, want 2 in and 8 refused", n)
	}
	if l := s.list("ended=true"); l.Shares[0].Uses != 2 || len(l.Sessions) != 2 {
		t.Fatalf("%+v", l)
	}
}

// TestUnknownTokensLookAlike: garbage, a wrong checksum and a well-formed stranger get one answer.
func TestUnknownTokensLookAlike(t *testing.T) {
	s := sharedHarness(t)
	made := s.share(s.owner, map[string]any{"audience": "everyone"})
	other, _ := domain.NewSecret("tsh")
	g := s.h.client()
	var want problem
	for i, tok := range []string{other, made.Token[:len(made.Token)-1] + "~", "x", "", made.Share.ID} {
		for _, path := range []string{"look", "join"} {
			p := g.fails(404, "terminal_link_unknown", "POST", "/v1/terminal-guest/"+path, map[string]any{"token": tok})
			if i == 0 && path == "look" {
				want = p
			} else if p.Title != want.Title || p.Detail != want.Detail {
				t.Fatalf("%q: %+v, want %+v", tok, p, want)
			}
		}
	}
}

func TestJoinRateLimit(t *testing.T) {
	s := sharedHarness(t)
	s.h.set("terminal.share.rate.count", 3)
	g := s.h.client()
	for range 3 {
		g.fails(404, "", "POST", "/v1/terminal-guest/look", map[string]any{"token": "x"})
	}
	res := g.do("POST", "/v1/terminal-guest/join", map[string]any{"token": "x"}, nil)
	if res.StatusCode != 429 || res.Header.Get("Retry-After") == "" {
		t.Fatalf("%d %v", res.StatusCode, res.Header)
	}
}

// TestJoinIgnoresClientTokens: nothing a client sends becomes or names its session (fixation).
func TestJoinIgnoresClientTokens(t *testing.T) {
	s := sharedHarness(t)
	mine, _ := domain.NewSecret("tgs")
	made := s.share(s.owner, map[string]any{"audience": "everyone", "maxUses": 5})
	res := s.h.client().do("POST", "/v1/terminal-guest/join", map[string]any{"token": made.Token, "sessionToken": mine}, nil)
	if res.StatusCode != 422 {
		t.Fatalf("an unknown field was taken: %d", res.StatusCode)
	}
	s.join(s.h.client(), made.Token)
	if b := bye(t, s.enter(mine)); b.ErrorCode != "session_unknown" {
		t.Fatalf("%+v", b)
	}
	// The link's own token opens no socket.
	if b := bye(t, s.enter(made.Token)); b.ErrorCode != "session_unknown" {
		t.Fatalf("%+v", b)
	}
	// A short attempt key could be guessed, so it is no key at all.
	a := map[string]any{"token": made.Token, "attempt": "1"}
	var one, two joinedOut
	s.h.client().ok("POST", "/v1/terminal-guest/join", a, &one)
	s.h.client().ok("POST", "/v1/terminal-guest/join", a, &two)
	if one.SessionToken == two.SessionToken {
		t.Fatal("two guests share a session")
	}
}

func TestJoinRetryCostsNothing(t *testing.T) {
	s := sharedHarness(t)
	made := s.share(s.owner, map[string]any{"audience": "everyone"})
	body := map[string]any{"token": made.Token, "attempt": "0123456789abcdef0123"}
	var one, two joinedOut
	s.h.client().ok("POST", "/v1/terminal-guest/join", body, &one)
	s.h.client().ok("POST", "/v1/terminal-guest/join", body, &two)
	if one.SessionToken != two.SessionToken {
		t.Fatal("a repeated join made a second session")
	}
	readUntil(t, s.enter(one.SessionToken), ":/app# ")
	s.h.client().fails(410, "terminal_link_used", "POST", "/v1/terminal-guest/join", body) // the answer arrived: the key is spent

	// Asked again while the first is still running.
	made = s.share(s.owner, map[string]any{"audience": "everyone", "maxUses": 9})
	body["token"] = made.Token
	var wg sync.WaitGroup
	got := make([]joinedOut, 4)
	for i := range got {
		wg.Go(func() { s.h.client().do("POST", "/v1/terminal-guest/join", body, &got[i]) })
	}
	wg.Wait()
	for _, j := range got {
		if j.SessionToken == "" || j.SessionToken != got[0].SessionToken {
			t.Fatalf("one attempt, several sessions: %+v", got)
		}
	}
	if l := s.list(""); l.Shares[0].Uses != 1 {
		t.Fatalf("%d uses for one attempt", l.Shares[0].Uses)
	}
}

// TestGuestTokenOpensNothingElse: neither token is a sign-in, as a bearer or as a cookie.
func TestGuestTokenOpensNothingElse(t *testing.T) {
	s := sharedHarness(t)
	made := s.share(s.owner, map[string]any{"audience": "everyone"})
	j := s.join(s.h.client(), made.Token)
	for _, tok := range []string{made.Token, j.SessionToken} {
		b := s.h.bearer(tok)
		for _, path := range []string{"/v1/session", "/v1/projects", "/v1/environments/" + s.p.Environment.ID + "/terminal-shares", "/v1/resources/" + s.res + "/fs?path=/", "/v1/resources/" + s.res + "/replicas"} {
			b.fails(401, "", "GET", path, nil)
		}
		b.fails(401, "", "GET", "/v1/resources/"+s.res+"/shell", nil)
		c := s.h.client()
		c.hdr.Set("Cookie", "kild_session="+tok+"; __Host-kild_session="+tok)
		c.fails(401, "", "GET", "/v1/projects", nil)
	}
}

func TestGuestSocketOrigin(t *testing.T) {
	s := sharedHarness(t)
	made := s.share(s.owner, map[string]any{"audience": "everyone"})
	j := s.join(s.h.client(), made.Token)
	if _, res, err := s.socket(j.SessionToken, "https://evil.example"); err == nil || res == nil || res.StatusCode != 403 {
		t.Fatalf("another site opened the socket: %v %v", res, err)
	}
	conn, _, err := s.socket(j.SessionToken, s.h.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	readUntil(t, conn, ":/app# ")
}

// TestWorkspaceShare: strangers and people without an account learn nothing and get nowhere.
func TestWorkspaceShare(t *testing.T) {
	s := sharedHarness(t)
	made := s.share(s.owner, map[string]any{}) // the default audience
	if made.Share.Audience != "workspace" {
		t.Fatalf("%+v", made)
	}
	body := map[string]any{"token": made.Token}
	anon := s.h.client()
	stranger := s.h.user(s.owner, "sam@example.com", "user")
	for c, want := range map[*client]string{anon: "sign_in", stranger: "not_member"} {
		var look map[string]any
		c.ok("POST", "/v1/terminal-guest/look", body, &look)
		if look["state"] != want || look["service"] != nil || look["maker"] != nil {
			t.Fatalf("%s: %v", want, look)
		}
	}
	anon.fails(401, "sign_in", "POST", "/v1/terminal-guest/join", body)
	stranger.fails(403, "not_member", "POST", "/v1/terminal-guest/join", body)
	if l := s.list(""); l.Shares[0].Uses != 0 {
		t.Fatal("a refused guest spent a use")
	}
	member, id := s.h.member(s.owner, s.p, "mia@example.com", "")
	s.inWorkspace(id, true)
	j := s.join(member, made.Token)
	conn := s.enter(j.SessionToken)
	readUntil(t, conn, ":/app# ")
	if l := s.list(""); l.Sessions[0].Name != "mia" {
		t.Fatalf("%+v", l)
	}
	// Out of the workspace: out of the terminal.
	s.inWorkspace(id, false)
	if b := bye(t, conn); b.Reason != "guest_lost_access" || b.Title != "You no longer have access" {
		t.Fatalf("%+v", b)
	}
}

func (s *shared) inWorkspace(userID string, in bool) {
	s.h.t.Helper()
	path := "/v1/workspaces/" + s.p.Project.WorkspaceID + "/members/" + userID
	if in {
		s.owner.ok("PUT", path, map[string]any{"role": "member"}, nil)
	} else {
		s.owner.ok("DELETE", path+"?confirm=true", nil, nil)
	}
}

// TestLostRightsEndSessions: a link is worth what its maker may do, at every moment.
func TestLostRightsEndSessions(t *testing.T) {
	s := sharedHarness(t)
	ed, id := s.h.member(s.owner, s.p, "eve@example.com", domain.ProjectEditor)
	made := s.share(ed, map[string]any{"audience": "everyone", "maxUses": 3})
	conn := s.enter(s.join(s.h.client(), made.Token).SessionToken)
	readUntil(t, conn, ":/app# ")
	viewer, _ := s.h.member(s.owner, s.p, "vic@example.com", domain.ProjectViewer)
	viewer.fails(403, "", "POST", "/v1/resources/"+s.res+"/terminal-shares", map[string]any{})
	viewer.fails(403, "", "GET", "/v1/environments/"+s.p.Environment.ID+"/terminal-shares", nil)
	viewer.fails(403, "", "DELETE", "/v1/terminal-shares/"+made.Share.ID+"?confirm=true", nil)
	ses := s.list("").Sessions[0].ID
	viewer.fails(403, "", "POST", "/v1/terminal-shares/sessions/"+ses+"/claim", nil)
	viewer.fails(403, "", "DELETE", "/v1/terminal-shares/sessions/"+ses+"?confirm=true", nil)
	s.h.user(s.owner, "zed@example.com", "user").fails(404, "", "DELETE", "/v1/terminal-shares/"+made.Share.ID+"?confirm=true", nil)

	s.owner.ok("PATCH", "/v1/team/users/"+id, map[string]any{"disabled": true}, nil)
	if b := bye(t, conn); b.Reason != "maker_lost_access" {
		t.Fatalf("%+v", b)
	}
	s.h.client().fails(403, "terminal_link_blocked", "POST", "/v1/terminal-guest/join", map[string]any{"token": made.Token})
	if l := s.list(""); l.Shares[0].Blocked != "maker_lost_access" || l.Shares[0].Uses != 1 {
		t.Fatalf("%+v", l)
	}
}

func TestSwitchedOffEndsSessions(t *testing.T) {
	s := sharedHarness(t)
	made := s.share(s.owner, map[string]any{"audience": "everyone", "maxUses": 9})
	for key, reason := range map[string]string{"terminal.enabled": "shell_off", "terminal.share.enabled": "share_off", "terminal.share.everyone": "everyone_off"} {
		conn := s.enter(s.join(s.h.client(), made.Token).SessionToken)
		readUntil(t, conn, ":/app# ")
		s.h.set(key, false)
		if b := bye(t, conn); b.Reason != reason {
			t.Fatalf("%s: %+v", key, b)
		}
		s.h.client().fails(403, "terminal_link_blocked", "POST", "/v1/terminal-guest/join", map[string]any{"token": made.Token})
		s.h.client().fails(403, "terminal_link_blocked", "POST", "/v1/terminal-guest/look", map[string]any{"token": made.Token}) // the page says it before the click
		s.owner.fails(403, "", "POST", "/v1/resources/"+s.res+"/terminal-shares", map[string]any{"audience": "everyone"})
		s.h.set(key, true)
	}
	// A claim in the moment before the check must not turn the guest's shell into a lasting one.
	s.h.set("terminal.share.check_interval", 60_000)
	time.Sleep(200 * time.Millisecond) // the running wait is still the short one
	s.join(s.h.client(), made.Token)
	id := s.list("").Sessions[0].ID
	s.h.set("terminal.enabled", false)
	s.owner.fails(403, "shell_disabled", "POST", "/v1/terminal-shares/sessions/"+id+"/claim", nil)
}

// TestLoweredLimitsCount: an old link gives no more than the settings allow now.
func TestLoweredLimitsCount(t *testing.T) {
	s := sharedHarness(t)
	made := s.share(s.owner, map[string]any{"audience": "everyone", "sessionSeconds": 3600})
	s.h.set("terminal.share.max_session_lifetime", 60_000)
	var look struct{ SessionSeconds int }
	s.h.client().ok("POST", "/v1/terminal-guest/look", map[string]any{"token": made.Token}, &look)
	if j := s.join(s.h.client(), made.Token); look.SessionSeconds != 60 || time.Until(j.EndsAt) > time.Minute {
		t.Fatalf("%+v, until %s", look, j.EndsAt)
	}
}

// TestGoneIsExplained: what was removed is not blamed on the link's maker.
func TestGoneIsExplained(t *testing.T) {
	s := sharedHarness(t)
	var sb struct{ ID string }
	s.owner.ok("POST", "/v1/environments/"+s.p.Environment.ID+"/sandboxes?wait=true", map[string]any{"name": "z", "image": "example/dev:zsh"}, &sb)
	var made shareMade
	s.owner.ok("POST", "/v1/resources/"+sb.ID+"/terminal-shares", map[string]any{"audience": "everyone"}, &made)
	s.owner.ok("DELETE", "/v1/sandboxes/"+sb.ID+"?confirm=true", nil, nil)
	s.h.client().fails(410, "terminal_link_blocked", "POST", "/v1/terminal-guest/look", map[string]any{"token": made.Token})
}

func TestRevokeAndEnd(t *testing.T) {
	s := sharedHarness(t)
	made := s.share(s.owner, map[string]any{"audience": "everyone", "maxUses": 9})
	a, b := s.enter(s.join(s.h.client(), made.Token).SessionToken), s.enter(s.join(s.h.client(), made.Token).SessionToken)
	readUntil(t, a, ":/app# ")
	readUntil(t, b, ":/app# ")
	s.owner.fails(428, "", "DELETE", "/v1/terminal-shares/"+made.Share.ID, nil)
	s.owner.ok("DELETE", "/v1/terminal-shares/"+made.Share.ID+"?confirm=true&keepSessions=true", nil, nil)
	s.h.client().fails(410, "terminal_link_revoked", "POST", "/v1/terminal-guest/join", map[string]any{"token": made.Token})
	say(a, "echo still-here\r")
	readUntil(t, a, "still-here\r\n")

	l := s.list("")
	s.owner.ok("DELETE", "/v1/terminal-shares/sessions/"+l.Sessions[1].ID+"?confirm=true", nil, nil) // the older one: a
	if m := bye(t, a); m.Reason != "ended" || m.By != "Ada" || m.Title != "Ada ended this session" {
		t.Fatalf("%+v", m)
	}
	var out struct{ Ended int }
	s.owner.ok("DELETE", "/v1/terminal-shares/"+made.Share.ID+"?confirm=true", nil, &out) // revoked before, now the rest goes too
	if m := bye(t, b); m.Reason != "revoked" || out.Ended != 1 {
		t.Fatalf("%+v %+v", m, out)
	}
}

// TestClaim: the shell goes on for whoever claims it, without what would make their terminal answer; the guest is out.
func TestClaim(t *testing.T) {
	s := sharedHarness(t)
	made := s.share(s.owner, map[string]any{"audience": "everyone"})
	j := s.join(s.h.client(), made.Token)
	conn := s.enter(j.SessionToken)
	readUntil(t, conn, ":/app# ")
	say(conn, "echo \x1b[6n\x1b]52;c;cm0=\x07mark\r")
	readUntil(t, conn, "mark\r\n")
	var got struct{ SessionID, ResourceID string }
	ses := s.list("").Sessions[0].ID
	s.owner.ok("POST", "/v1/terminal-shares/sessions/"+ses+"/claim", nil, &got)
	if m := bye(t, conn); m.Type != "detached" || m.Reason != "claimed" || m.By != "Ada" || m.Title != "Ada took over this terminal" || m.ID != "" {
		t.Fatalf("%+v", m)
	}
	say(conn, "echo intruder\r")
	mine := s.owner.shellSocket(got.ResourceID, "session="+got.SessionID+"&offset=0")
	_, out := readUntil(t, mine, "mark\r\n")
	if strings.Contains(out, "\x1b[6n") || strings.Contains(out, "\x1b]52") {
		t.Fatalf("the replay asks the owner's terminal: %q", out)
	}
	say(mine, "echo mine-now\r")
	if _, out = readUntil(t, mine, "mine-now\r\n"); strings.Contains(out, "intruder") {
		t.Fatal("the guest still types")
	}
	if m := bye(t, s.enter(j.SessionToken)); m.ErrorCode != "session_over" || m.Title != "Ada took over this terminal" {
		t.Fatalf("%+v", m)
	}
	s.owner.fails(409, "session_over", "POST", "/v1/terminal-shares/sessions/"+ses+"/claim", nil)
}

func TestSessionTimeLimit(t *testing.T) {
	s := sharedHarness(t)
	s.owner.fails(422, "invalid_session_length", "POST", "/v1/resources/"+s.res+"/terminal-shares", map[string]any{"sessionSeconds": 30})
	s.owner.fails(422, "invalid_lifetime", "POST", "/v1/resources/"+s.res+"/terminal-shares", map[string]any{"lifetimeSeconds": 9_000_000})
	s.owner.fails(422, "invalid_uses", "POST", "/v1/resources/"+s.res+"/terminal-shares", map[string]any{"maxUses": 51})
	made := s.share(s.owner, map[string]any{"audience": "everyone"})
	s.edit(made.Share.ID, func(sh *termshare.TerminalShare) { sh.SessionSeconds = 1 })
	conn := s.enter(s.join(s.h.client(), made.Token).SessionToken)
	if b := bye(t, conn); b.Reason != "time_up" || b.Title != "Time is up" {
		t.Fatalf("%+v", b)
	}
	made = s.share(s.owner, map[string]any{"audience": "everyone"})
	s.edit(made.Share.ID, func(sh *termshare.TerminalShare) { sh.ExpiresAt = time.Now().Add(-time.Second) })
	s.h.client().fails(410, "terminal_link_expired", "POST", "/v1/terminal-guest/join", map[string]any{"token": made.Token})
}

// edit changes a stored share: tests do not wait an hour.
func (s *shared) edit(id string, f func(*termshare.TerminalShare)) {
	s.h.t.Helper()
	ctx := context.Background()
	r, err := s.h.st.GetRecord(ctx, termshare.KindShare, id)
	if err != nil {
		s.h.t.Fatal(err)
	}
	var sh termshare.TerminalShare
	_ = json.Unmarshal(r.Data, &sh)
	f(&sh)
	r.Data, _ = json.Marshal(sh)
	if err := s.h.st.PutRecord(ctx, r); err != nil {
		s.h.t.Fatal(err)
	}
}

func TestSessionLimit(t *testing.T) {
	s := sharedHarness(t)
	s.h.set("terminal.share.max_sessions", 1)
	made := s.share(s.owner, map[string]any{"audience": "everyone", "maxUses": 5})
	s.join(s.h.client(), made.Token)
	s.h.client().fails(429, "too_many_guests", "POST", "/v1/terminal-guest/join", map[string]any{"token": made.Token})
	if l := s.list(""); l.Shares[0].Uses != 1 {
		t.Fatalf("a refused guest spent a use: %+v", l)
	}
	s.h.set("terminal.share.max_per_environment", 1)
	s.owner.fails(409, "limit", "POST", "/v1/resources/"+s.res+"/terminal-shares", map[string]any{})
}

func TestRedeployedIsExplained(t *testing.T) {
	s := sharedHarness(t)
	made := s.share(s.owner, map[string]any{"audience": "everyone"})
	conn := s.enter(s.join(s.h.client(), made.Token).SessionToken)
	readUntil(t, conn, ":/app# ")
	s.owner.ok("POST", "/v1/resources/"+s.res+"/redeploy", nil, nil)
	if b := bye(t, conn); b.Reason != "redeployed" || b.Title != "web was deployed again" {
		t.Fatalf("%+v", b)
	}
}

// TestRestartIsExplained: a second process on the same database closes what the first left open.
func TestRestartIsExplained(t *testing.T) {
	s := sharedHarness(t)
	made := s.share(s.owner, map[string]any{"audience": "everyone"})
	j := s.join(s.h.client(), made.Token)
	next := termshare.New(termshare.Options{Store: s.h.st, Config: s.h.cfg, Changed: func(context.Context, string, string) {},
		Happened: func(context.Context, string, *termshare.TerminalShare, *termshare.TerminalGuest) {}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go next.Run(ctx)
	eventually(t, "the open record closed", func() bool { l := s.list("ended=true"); return l.Sessions[0].Reason == "restarted" })
	_, _, err := next.Attach(ctx, j.SessionToken, "")
	if err == nil || !strings.Contains(err.Error(), "Kild was restarted") {
		t.Fatalf("%v", err)
	}
}

// TestGuestPageHeaders: nothing frames the page, and it loads and talks to nothing but this server.
func TestGuestPageHeaders(t *testing.T) {
	h := newHarness(t, func(o *api.Options) {
		o.Web = fstest.MapFS{"index.html": {Data: []byte(`<!doctype html><script>theme()</script><script type="module" src="/a.js"></script>`)}}
	})
	res, _ := h.client().raw("GET", "/join", nil)
	csp := res.Header.Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'self'", "frame-ancestors 'none'", "base-uri 'none'", "'sha256-"} {
		if !strings.Contains(csp, want) {
			t.Fatalf("no %s in %q", want, csp)
		}
	}
	if strings.Contains(csp, "script-src 'self' 'wasm-unsafe-eval' 'unsafe-inline'") || res.Header.Get("Referrer-Policy") != "no-referrer" || res.Header.Get("X-Frame-Options") != "DENY" || res.StatusCode != 200 {
		t.Fatalf("%d %v", res.StatusCode, res.Header)
	}
	if res, _ = h.client().raw("GET", "/projects", nil); strings.Contains(res.Header.Get("Content-Security-Policy"), "default-src") {
		t.Fatal("the guest page's policy is on the dashboard too")
	}
}

// TestShareSandboxTerminal: sandboxes yes, their time stands still; dev boxes and machines say why not.
func TestShareSandboxTerminal(t *testing.T) {
	s := sharedHarness(t)
	var sb struct{ ID string }
	s.owner.ok("POST", "/v1/environments/"+s.p.Environment.ID+"/sandboxes?wait=true", map[string]any{"name": "z", "image": "example/dev:zsh"}, &sb)
	var made shareMade
	s.owner.ok("POST", "/v1/resources/"+sb.ID+"/terminal-shares", map[string]any{"audience": "everyone"}, &made)
	conn := s.enter(s.join(s.h.client(), made.Token).SessionToken)
	if msgs, _ := readUntil(t, conn, ":/app# "); msgs[0].Shell != "/bin/zsh" {
		t.Fatalf("%+v", msgs)
	}
	var v struct{ Timer struct{ State string } }
	s.owner.ok("GET", "/v1/sandboxes/"+sb.ID, nil, &v)
	if v.Timer.State == "running" {
		t.Fatalf("its time runs down under a guest: %+v", v)
	}
	if l := s.list("resource=" + sb.ID); len(l.Sessions) != 1 {
		t.Fatalf("%+v", l)
	}
}

const attemptKey = "0123456789abcdef0123"

// TestRetryIsForTheSameVisitor: asking again gives the session only to who asked first. Somebody else
// with a copy of the request is a stranger like any other.
func TestRetryIsForTheSameVisitor(t *testing.T) {
	s := sharedHarness(t)
	member, id := s.h.member(s.owner, s.p, "mia@example.com", "")
	s.inWorkspace(id, true)
	made := s.share(s.owner, map[string]any{"audience": "workspace", "maxUses": 3})
	body := map[string]any{"token": made.Token, "attempt": attemptKey}
	var first, again joinedOut
	member.ok("POST", "/v1/terminal-guest/join", body, &first)
	s.h.client().fails(401, "sign_in", "POST", "/v1/terminal-guest/join", body)
	s.h.user(s.owner, "sam@example.com", "user").fails(403, "not_member", "POST", "/v1/terminal-guest/join", body)
	if member.ok("POST", "/v1/terminal-guest/join", body, &again); again.SessionToken != first.SessionToken {
		t.Fatal("the member's own repeated join made a second session")
	}
}

// TestDemotedAdminIsOut: an admin is in every workspace, but only while they are one.
func TestDemotedAdminIsOut(t *testing.T) {
	s := sharedHarness(t)
	admin := s.h.user(s.owner, "ann@example.com", "admin")
	var me struct{ User struct{ ID string } }
	admin.ok("GET", "/v1/session", nil, &me)
	made := s.share(s.owner, map[string]any{"audience": "workspace"})
	conn := s.enter(s.join(admin, made.Token).SessionToken)
	readUntil(t, conn, ":/app# ")
	s.owner.ok("PATCH", "/v1/team/users/"+me.User.ID, map[string]any{"role": "user"}, nil)
	if b := bye(t, conn); b.Reason != "guest_lost_access" {
		t.Fatalf("%+v", b)
	}
}

// TestGuestPageInAnyCase: the web app's router takes /Join for /join, so its headers come with both.
func TestGuestPageInAnyCase(t *testing.T) {
	h := newHarness(t, func(o *api.Options) { o.Web = fstest.MapFS{"index.html": {Data: []byte("<!doctype html>")}} })
	if res, _ := h.client().raw(http.MethodGet, "/Join", nil); !strings.Contains(res.Header.Get("Content-Security-Policy"), "default-src 'self'") {
		t.Fatalf("%v", res.Header)
	}
}

// TestStrangersLockNobodyOut: guesses are limited, but a guest with a real link or session who comes from
// the same address (an office, a proxy) still gets in.
func TestStrangersLockNobodyOut(t *testing.T) {
	s := sharedHarness(t)
	s.h.set("terminal.share.rate.count", 3)
	made := s.share(s.owner, map[string]any{"audience": "everyone", "maxUses": 3})
	j := s.join(s.h.client(), made.Token)
	stranger, _ := domain.NewSecret("tgs")
	for range 3 {
		if b := bye(t, s.enter(stranger)); b.ErrorCode != "session_unknown" {
			t.Fatalf("%+v", b)
		}
	}
	if b := bye(t, s.enter(stranger)); b.ErrorCode != "rate_limited" {
		t.Fatalf("session tokens can be tried for ever: %+v", b)
	}
	s.h.client().fails(429, "rate_limited", "POST", "/v1/terminal-guest/look", map[string]any{"token": "x"})
	readUntil(t, s.enter(j.SessionToken), ":/app# ")
	s.h.client().ok("POST", "/v1/terminal-guest/look", map[string]any{"token": made.Token}, nil)
	s.join(s.h.client(), made.Token)
}

// TestGuestsDoNotFloodTheLists: every open dashboard reads the list again when a guest comes or goes,
// so a guest who does nothing but reconnect must not set the pace.
func TestGuestsDoNotFloodTheLists(t *testing.T) {
	s := sharedHarness(t)
	made := s.share(s.owner, map[string]any{"audience": "everyone"})
	j := s.join(s.h.client(), made.Token)
	live := s.owner.dial()
	live.subscribe("env." + s.p.Environment.ID)
	for range 20 {
		conn := s.enter(j.SessionToken)
		readUntil(t, conn, ":/app# ")
		_ = conn.CloseNow()
	}
	eventually(t, "the guest gone", func() bool { return !s.list("").Sessions[0].Connected })
	time.Sleep(1500 * time.Millisecond) // whatever is still on its way
	live.send(&livev1.ClientFrame{Ref: 8, Msg: &livev1.ClientFrame_Subscribe{Subscribe: &livev1.Subscribe{Topics: []string{"env." + s.p.Environment.ID}}}})
	n := 0
	for {
		f := live.read()
		for _, ev := range f.GetBatch().GetEvents() {
			if ev.Kind == "terminal_share.updated" {
				n++
			}
		}
		if a := f.GetAck(); a != nil && a.Ref == 8 {
			break
		}
	}
	if n == 0 || n > 6 {
		t.Fatalf("%d updates for one guest in a few seconds", n)
	}
}

// flakyStore loses the writes of guest sessions while bad is set.
type flakyStore struct {
	*sqlite.Store
	bad atomic.Bool
}

func (f *flakyStore) PutRecord(ctx context.Context, r *store.Record) error {
	if r.Kind == termshare.KindGuest && f.bad.Load() {
		return errors.New("the database is away")
	}
	return f.Store.PutRecord(ctx, r)
}

// TestEndIsSavedLater: a session that ended while the database was away does not stay on the list as a guest nobody can end.
func TestEndIsSavedLater(t *testing.T) {
	db := &flakyStore{}
	s := sharedHarness(t, func(o *api.Options) { db.Store = o.Store.(*sqlite.Store); o.Store = db })
	made := s.share(s.owner, map[string]any{"audience": "everyone"})
	conn := s.enter(s.join(s.h.client(), made.Token).SessionToken)
	readUntil(t, conn, ":/app# ")
	db.bad.Store(true)
	say(conn, "exit\r")
	bye(t, conn)
	time.Sleep(300 * time.Millisecond)
	db.bad.Store(false)
	eventually(t, "the end on the list", func() bool {
		l := s.list("ended=true")
		return len(l.Sessions) == 1 && l.Sessions[0].Reason == "exited"
	})
}

// TestKilledCommandIsNoStop: a shell that passes on the status of a command that was killed (137, 143) has
// exited; its service did not stop.
func TestKilledCommandIsNoStop(t *testing.T) {
	s := sharedHarness(t)
	made := s.share(s.owner, map[string]any{"audience": "everyone", "maxUses": 2})
	for _, code := range []string{"137", "143"} {
		conn := s.enter(s.join(s.h.client(), made.Token).SessionToken)
		readUntil(t, conn, ":/app# ")
		say(conn, "exit "+code+"\r")
		if b := bye(t, conn); b.Reason != "exited" {
			t.Fatalf("%s: %+v", code, b)
		}
	}
	var sb struct{ ID string }
	s.owner.ok("POST", "/v1/environments/"+s.p.Environment.ID+"/sandboxes?wait=true", map[string]any{"name": "z", "image": "example/dev:zsh"}, &sb)
	s.owner.ok("POST", "/v1/resources/"+sb.ID+"/terminal-shares", map[string]any{"audience": "everyone"}, &made)
	conn := s.enter(s.join(s.h.client(), made.Token).SessionToken)
	readUntil(t, conn, ":/app# ")
	s.owner.ok("POST", "/v1/sandboxes/"+sb.ID+"/pause", map[string]any{}, nil)
	if b := bye(t, conn); b.Reason != "stopped" {
		t.Fatalf("a sandbox that was paused: %+v", b)
	}
}

// laptop is a user's CLI signed in with kild link, and what renews its token as the CLI does, but with the old one over at once.
func (s *shared) laptop(userID string) (c *client, renew func() (id string)) {
	s.h.t.Helper()
	tok, secret, err := s.h.api.Auth.CreateToken(store.WithActor(context.Background(), "system"), userID, auth.TokenInput{Type: domain.TokenPersonal, Name: "laptop",
		ExpiresAt: time.Now().Add(48 * time.Hour), Source: "cli", Device: &domain.TokenDevice{Hostname: "laptop", Since: time.Now().Add(-time.Hour)}})
	if err != nil {
		s.h.t.Fatal(err)
	}
	c = s.h.bearer(secret)
	return c, func() string {
		s.h.t.Helper()
		var next apiTok
		c.ok("POST", "/v1/me/tokens/"+tok.ID+"/rotate", map[string]any{"graceSeconds": 0}, &next)
		c.fails(401, "", "GET", "/v1/projects", nil)
		return next.Token.ID
	}
}

// TestRenewedSignInStaysIn: the CLI renews its sign-in by itself, also while its user is in somebody's terminal.
func TestRenewedSignInStaysIn(t *testing.T) {
	s := sharedHarness(t)
	member, id := s.h.member(s.owner, s.p, "mia@example.com", "")
	s.inWorkspace(id, true)
	cli, renew := s.laptop(id)
	made := s.share(s.owner, map[string]any{"audience": "workspace"})
	conn := s.enter(s.join(cli, made.Token).SessionToken)
	readUntil(t, conn, ":/app# ")
	tok := renew()
	time.Sleep(400 * time.Millisecond) // some checks
	say(conn, "echo still-here\r")
	readUntil(t, conn, "still-here\r\n")
	member.ok("DELETE", "/v1/me/tokens/"+tok, nil, nil)
	if b := bye(t, conn); b.Reason != "guest_lost_access" {
		t.Fatalf("%+v", b)
	}
}

// TestLinkEndsWithItsToken: a link is worth what the API token that made it is worth.
func TestLinkEndsWithItsToken(t *testing.T) {
	s := sharedHarness(t)
	in := func(d time.Duration) time.Time { return time.Now().Add(d).UTC().Truncate(time.Second) }
	token := func(body map[string]any) apiTok {
		var tok apiTok
		s.owner.ok("POST", "/v1/me/tokens", body, &tok)
		return tok
	}
	open := map[string]any{"audience": "everyone", "maxUses": 9}
	gone := func(made shareMade, conn *websocket.Conn) {
		t.Helper()
		if b := bye(t, conn); b.Reason != "token_ended" || b.Title != "This invitation is no longer valid" {
			t.Fatalf("%+v", b)
		}
		s.h.client().fails(403, "terminal_link_blocked", "POST", "/v1/terminal-guest/look", map[string]any{"token": made.Token})
		s.h.client().fails(403, "terminal_link_blocked", "POST", "/v1/terminal-guest/join", map[string]any{"token": made.Token})
		if l := s.list(""); len(l.Shares) != 1 || l.Shares[0].Blocked != "token_ended" {
			t.Fatalf("%+v", l)
		}
		s.owner.ok("DELETE", "/v1/terminal-shares/"+made.Share.ID+"?confirm=true", nil, nil)
	}

	// Revoked, with somebody in it. A project token is enough to share, and its rights are the link's.
	tok := token(map[string]any{"type": "prj", "name": "ci", "projectId": s.p.Project.ID, "scopes": []string{"edit"}, "expiresAt": in(48 * time.Hour)})
	made := s.share(s.h.bearer(tok.Secret), open)
	conn := s.enter(s.join(s.h.client(), made.Token).SessionToken)
	readUntil(t, conn, ":/app# ")
	s.owner.ok("DELETE", "/v1/me/tokens/"+tok.Token.ID, nil, nil)
	gone(made, conn)

	// A token that ends soon: neither the link nor a session promises more than it has.
	tok = token(map[string]any{"type": "pat", "name": "short", "expiresAt": in(10 * time.Minute)})
	var short struct {
		Token string
		Share struct {
			ID        string
			ExpiresAt time.Time
		}
	}
	s.h.bearer(tok.Secret).ok("POST", "/v1/resources/"+s.res+"/terminal-shares", map[string]any{"audience": "everyone", "lifetimeSeconds": 3600, "sessionSeconds": 3600}, &short)
	if short.Share.ExpiresAt.After(tok.Token.ExpiresAt) {
		t.Fatalf("the link says %s, its token ends %s", short.Share.ExpiresAt, tok.Token.ExpiresAt)
	}
	if j := s.join(s.h.client(), short.Token); j.EndsAt.After(tok.Token.ExpiresAt) {
		t.Fatalf("the session says %s, its token ends %s", j.EndsAt, tok.Token.ExpiresAt)
	}
	s.owner.ok("DELETE", "/v1/terminal-shares/"+short.Share.ID+"?confirm=true", nil, nil)

	// The CLI renews its sign-in by itself: the link goes on with what it was renewed to, until that ends.
	var me struct{ User struct{ ID string } }
	s.owner.ok("GET", "/v1/session", nil, &me)
	cli, renew := s.laptop(me.User.ID)
	made = s.share(cli, open)
	conn = s.enter(s.join(s.h.client(), made.Token).SessionToken)
	readUntil(t, conn, ":/app# ")
	id := renew()
	time.Sleep(400 * time.Millisecond) // some checks
	say(conn, "echo still-here\r")
	readUntil(t, conn, "still-here\r\n")
	s.join(s.h.client(), made.Token)
	s.owner.ok("DELETE", "/v1/me/tokens/"+id, nil, nil)
	gone(made, conn)

	// A link from the dashboard needs no token.
	made = s.share(s.owner, open)
	s.join(s.h.client(), made.Token)
}

// TestCutOffEndsTerminalLinks: a link that was made in a session of the main instance, and who is in through
// it, end when that is cut off, also from the server's host: nobody tells the running server.
func TestCutOffEndsTerminalLinks(t *testing.T) {
	s := sharedHarness(t)
	open := map[string]any{"audience": "everyone", "maxUses": 9}
	through, own := s.share(s.owner, open), s.share(s.owner, open)
	s.edit(through.Share.ID, func(sh *termshare.TerminalShare) { sh.ThroughMain = true })
	a, b := s.enter(s.join(s.h.client(), through.Token).SessionToken), s.enter(s.join(s.h.client(), own.Token).SessionToken)
	readUntil(t, a, ":/app# ")
	readUntil(t, b, ":/app# ")
	ctx := context.Background()
	if n, err := termshare.WouldEnd(ctx, s.h.st, time.Now()); n != 1 || err != nil {
		t.Fatalf("%d %v", n, err)
	}
	if err := s.h.st.Tx(ctx, func(tx store.Tx) error {
		n, err := termshare.CutOffMain(ctx, tx, time.Now())
		if n != 1 {
			t.Errorf("%d links", n)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if m := bye(t, a); m.Reason != "revoked" || !strings.Contains(m.By, "main instance was cut off") {
		t.Errorf("%+v", m)
	}
	s.h.client().fails(410, "terminal_link_revoked", "POST", "/v1/terminal-guest/join", map[string]any{"token": through.Token})
	say(b, "echo still-here\r")
	readUntil(t, b, "still-here\r\n")
	s.join(s.h.client(), own.Token)
}
