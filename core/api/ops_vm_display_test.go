package api_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// The screen of a machine (D396), on the fake backend, which echoes. The real
// one, with a browser, is TestRealIncus/display.

type screenOn struct {
	h     *harness
	owner *client
	p     created
	id    string
}

func newScreen(t *testing.T, set map[string]any) *screenOn {
	h := newHarness(t, func(o *api.Options) { // before the server starts: its first check would wait for the default
		for k, v := range map[string]any{"vm.display.check_interval": 100} {
			if err := o.Config.Set(config.Ref{Scope: config.ScopeInstance}, k, v, ""); err != nil {
				t.Fatal(err)
			}
		}
	})
	h.fakes()
	for k, v := range set {
		h.set(k, v)
	}
	s := &screenOn{h: h, owner: h.setupOwner()}
	s.p = s.owner.project("shop")
	env := "/v1/environments/" + s.p.Environment.ID
	s.owner.ok("POST", env+"/changeset/changes", newVM("Box", nil), nil)
	s.owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, nil)
	s.id = resourcesOrDraft(s.owner, s.p.Environment.ID)["Box"]
	var v struct{ State string }
	for end := time.Now().Add(20 * time.Second); v.State != "running"; time.Sleep(50 * time.Millisecond) {
		if s.owner.ok("GET", "/v1/vms/"+s.id, nil, &v); time.Now().After(end) {
			t.Fatalf("it is %+v", v)
		}
	}
	return s
}

func (s *screenOn) open(c *client, body map[string]any) string {
	s.h.t.Helper()
	var out struct{ Session string }
	c.ok("POST", "/v1/vms/"+s.id+"/display", body, &out)
	return out.Session
}

// channel connects one, and says what kind it is.
func (s *screenOn) channel(c *client, session string, kind byte, origin ...string) (*websocket.Conn, *http.Response, error) {
	u, _ := url.Parse(s.h.srv.URL)
	hdr := http.Header{}
	for _, ck := range c.hc.Jar.Cookies(u) {
		hdr.Add("Cookie", ck.Name+"="+ck.Value)
	}
	if len(origin) > 0 {
		hdr.Set("Origin", origin[0])
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, res, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(s.h.srv.URL, "http")+"/v1/vms/"+s.id+"/display/"+session, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		return nil, res, err
	}
	s.h.t.Cleanup(func() { _ = conn.CloseNow() })
	hello := append([]byte("REDQ"), make([]byte, 30)...)
	if hello[20] = kind; kind != 1 {
		hello[16] = 9
	}
	// In two pieces: a message may come as it likes.
	_ = conn.Write(ctx, websocket.MessageBinary, hello[:10])
	_ = conn.Write(ctx, websocket.MessageBinary, hello[10:])
	return conn, res, nil
}

func (s *screenOn) join(c *client, session string, kind byte) *websocket.Conn {
	s.h.t.Helper()
	conn, _, err := s.channel(c, session, kind)
	if err != nil {
		s.h.t.Fatal(err)
	}
	s.echoed(conn, []byte("REDQ"))
	return conn
}

func (s *screenOn) echoed(conn *websocket.Conn, want []byte) {
	s.h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for got := []byte{}; !bytes.Contains(got, want); {
		_, b, err := conn.Read(ctx)
		if err != nil {
			s.h.t.Fatalf("after %q: %v", got, err)
		}
		got = append(got, b...)
	}
}

// over is why a connection ended.
func over(t *testing.T, conn *websocket.Conn) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		if _, _, err := conn.Read(ctx); err != nil {
			var ce websocket.CloseError
			if !errors.As(err, &ce) {
				t.Fatalf("it broke: %v", err)
			}
			return ce.Reason
		}
	}
}

func TestVMDisplay(t *testing.T) {
	s := newScreen(t, nil)
	at := "/v1/vms/" + s.id + "/display"
	mia, miaID := s.h.member(s.owner, s.p, "mia@example.com", domain.ProjectEditor)
	reader, _ := s.h.member(s.owner, s.p, "rob@example.com", domain.ProjectViewer)
	eve := s.h.user(s.owner, "eve@example.com", "user")

	// Who may only read gets no screen and no picture of it.
	reader.fails(403, "", "POST", at, map[string]any{"takeOver": true})
	reader.fails(403, "", "GET", "/v1/vms/"+s.id+"/screenshot", nil)
	eve.fails(404, "", "POST", at, map[string]any{})

	first := s.open(s.owner, map[string]any{})
	main := s.join(s.owner, first, 1)
	picture := s.join(s.owner, first, 2)
	_ = picture.Write(t.Context(), websocket.MessageBinary, []byte("more"))
	s.echoed(picture, []byte("more"))

	// Nothing else of the machine, nothing twice, nobody else and no other site.
	for name, tc := range map[string]struct {
		c       *client
		session string
		kind    byte
		want    string
	}{
		"sound": {s.owner, first, 5, "bad_channel"}, "USB": {s.owner, first, 9, "bad_channel"}, "shared folders": {s.owner, first, 11, "bad_channel"},
		"a second picture": {s.owner, first, 2, "unknown"}, "a second main one": {s.owner, first, 1, "unknown"},
		"another person": {mia, first, 3, "unknown"}, "no such session": {s.owner, "dsp_none", 1, "unknown"},
	} {
		conn, _, err := s.channel(tc.c, tc.session, tc.kind)
		if err != nil {
			t.Fatal(name, err)
		}
		if got := over(t, conn); got != tc.want {
			t.Errorf("%s: %q", name, got)
		}
	}
	if _, res, err := s.channel(s.owner, first, 3, "https://evil.example"); err == nil || res.StatusCode != 403 {
		t.Errorf("another site's page may connect: %v", res)
	}

	// The second one is asked, and takes over; the first hears who it was.
	if pr := mia.fails(409, "display_in_use", "POST", at, map[string]any{}); !strings.Contains(pr.Title, "is using this screen") {
		t.Errorf("%+v", pr)
	}
	mia.fails(409, "display_in_use", "POST", at, map[string]any{"resume": first}) // not theirs
	second := s.open(mia, map[string]any{"takeOver": true})
	if got := over(t, main); !strings.HasPrefix(got, "taken_over:") {
		t.Errorf("the first one hears %q", got)
	}
	if got := over(t, picture); !strings.HasPrefix(got, "taken_over") {
		t.Errorf("its picture hears %q", got)
	}
	main = s.join(mia, second, 1)

	// Their own other tab asks too; a connection that broke does not.
	if pr := mia.fails(409, "display_in_use", "POST", at, map[string]any{}); !strings.Contains(pr.Title, "another window") {
		t.Errorf("%+v", pr)
	}
	third := s.open(mia, map[string]any{"resume": second})
	if got := over(t, main); got != "taken_over" {
		t.Errorf("the old connection hears %q", got)
	}
	main = s.join(mia, third, 1)

	// A role that is taken away ends it.
	if err := s.h.st.PutMembership(store.WithActor(context.Background(), "system"), &domain.Membership{Scope: domain.MemberOfProject, ScopeID: s.p.Project.ID, UserID: miaID, Role: string(domain.ProjectViewer)}); err != nil {
		t.Fatal(err)
	}
	if got := over(t, main); got != "no_access" {
		t.Errorf("without the role: %q", got)
	}
	mia.fails(403, "", "POST", at, map[string]any{})

	// So does the switch for terminals.
	main = s.join(s.owner, s.open(s.owner, map[string]any{}), 1)
	s.h.set("terminal.enabled", false)
	if got := over(t, main); got != "terminal_off" {
		t.Errorf("switched off: %q", got)
	}
	s.owner.fails(403, "terminal_off", "POST", at, map[string]any{})
	s.h.set("terminal.enabled", true)

	res, png := s.owner.raw("GET", "/v1/vms/"+s.id+"/screenshot", nil)
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "image/png" || !bytes.HasPrefix(png, []byte("\x89PNG")) {
		t.Errorf("screenshot: %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}

	// Off: the display ends with the machine, and says to start it.
	main = s.join(s.owner, s.open(s.owner, map[string]any{}), 1)
	_ = main.CloseNow()
	s.owner.ok("POST", "/v1/vms/"+s.id+"/stop", map[string]any{"force": true}, nil)
	s.owner.fails(409, "vm_off", "POST", at, map[string]any{})

	var audit struct {
		Items []struct {
			Action string
			Meta   map[string]any
		}
	}
	seen := map[string]bool{}
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && len(seen) < 4; time.Sleep(50 * time.Millisecond) {
		s.owner.ok("GET", "/v1/audit?limit=60", nil, &audit)
		for _, a := range audit.Items {
			switch a.Action {
			case "vm.display_opened", "vm.screenshot":
				seen[a.Action] = true
			case "vm.display_closed":
				why, _ := a.Meta["reason"].(string)
				why, _, _ = strings.Cut(why, ":")
				if why == "no_access" || why == "taken_over" {
					seen[why] = true
				}
			}
		}
	}
	if len(seen) != 4 {
		t.Errorf("audited: %v", seen)
	}
}

// A viewer that opens the screen and never connects does not hold it.
func TestVMDisplayNobodyComes(t *testing.T) {
	s := newScreen(t, map[string]any{"vm.display.join_timeout": 1000})
	at := "/v1/vms/" + s.id + "/display"
	mia, _ := s.h.member(s.owner, s.p, "mia@example.com", domain.ProjectEditor)
	id := s.open(s.owner, map[string]any{})
	mia.fails(409, "display_in_use", "POST", at, map[string]any{})
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if res := mia.do("POST", at, map[string]any{}, nil); res.StatusCode == 201 {
			break
		}
		if time.Now().After(end) {
			t.Fatal("it is still taken")
		}
	}
	conn, _, err := s.channel(s.owner, id, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := over(t, conn); got != "unknown" {
		t.Errorf("%q", got)
	}
}
