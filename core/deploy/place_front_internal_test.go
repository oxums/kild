package deploy

import (
	"bufio"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/router"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// TestFrontGuardsPrivatePorts: a node that accepts public traffic is not
// trusted with who may open a private sandbox port. Whatever it sends, the
// server lets in only who shows the port's token, as its own router does (D371).
func TestFrontGuardsPrivatePorts(t *testing.T) {
	var got *http.Request
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		if r.Header.Get("Upgrade") != "" {
			c, rw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = c.Close() }()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
			_ = rw.Flush()
			line, _ := rw.ReadString('\n')
			_, _ = rw.WriteString("echo " + line)
			_ = rw.Flush()
			return
		}
		w.Header().Add("Set-Cookie", "app=1")
		_, _ = io.WriteString(w, "the editor")
	}))
	defer app.Close()
	at := strings.TrimPrefix(app.URL, "http://")
	const rules = `[{"id":"c","when":{"field":"query","key":"kild_token","op":"equals","value":"tok"},"then":{"type":"headers","headers":[{"where":"response","op":"add","name":"Set-Cookie","value":"kild_sandbox=tok; HttpOnly"}]}},
		{"id":"p","when":{"not":true,"any":[{"field":"header","key":"X-Kild-Access-Token","op":"equals","value":"tok"},{"field":"cookie","key":"kild_sandbox","op":"equals","value":"tok"},{"field":"query","key":"kild_token","op":"equals","value":"tok"}]},
		"then":{"type":"block","status":401,"body":"private"}}]`
	route := func(id, sandbox, rules string) *ingressv1.HttpRoute {
		return &ingressv1.HttpRoute{Id: id, ResourceId: sandbox, Hosts: []string{sandbox + ".test"}, RulesJson: rules, Endpoints: []*ingressv1.Endpoint{{Address: at}}}
	}
	own := &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{route("sandbox_1:13337", "sandbox_1", rules), route("sandbox_2:3000", "sandbox_2", "")}}
	_, to := router.NodeTable(own, router.Node{Front: "10.0.0.1:5100", Reaches: func(*ingressv1.Endpoint) bool { return false }, Here: func(*ingressv1.Endpoint) bool { return false }})
	e := &Engine{log: slog.New(slog.DiscardHandler), cfg: config.NewResolver(config.NewMemStore(), nil)}
	e.nodeRoutes.front.Store(&frontTable{to: to, guards: router.Guards(own)})

	ask := func(key, path string, h ...string) (*http.Response, string) {
		t.Helper()
		got = nil
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set(router.FrontHeader, key)
		for i := 0; i < len(h); i += 2 {
			r.Header.Add(h[i], h[i+1])
		}
		w := httptest.NewRecorder()
		e.Front().ServeHTTP(w, r)
		return w.Result(), w.Body.String()
	}
	private := "sandbox_1:13337"
	for what, x := range map[string][]string{
		"nothing": {"/"}, "a wrong token": {"/", "X-Kild-Access-Token", "guess"}, "a wrong cookie": {"/", "Cookie", "kild_sandbox=guess"},
		"a wrong query": {"/?kild_token=guess"}, "the node's word for it": {"/", "X-Forwarded-For", "127.0.0.1", "X-Kild-User", "owner"}, "a path that looks like a host": {"//x/?kild_token=guess"},
	} {
		if res, body := ask(private, x[0], x[1:]...); res.StatusCode != 401 || body != "private" || got != nil {
			t.Errorf("%s: %d %q, reached the sandbox: %v", what, res.StatusCode, body, got != nil)
		}
	}
	for what, x := range map[string][]string{
		"the header": {"/", "X-Kild-Access-Token", "tok"}, "the cookie": {"/", "Cookie", "theme=dark; kild_sandbox=tok"}, "two cookie lines": {"/", "Cookie", "theme=dark", "Cookie", "kild_sandbox=tok"}, "the link": {"/?folder=/w&kild_token=tok"},
	} {
		res, body := ask(private, x[0], x[1:]...)
		if res.StatusCode != 200 || body != "the editor" || got.Header.Get(router.FrontHeader) != "" {
			t.Errorf("%s: %d %q", what, res.StatusCode, body)
		}
		cookies := strings.Join(res.Header.Values("Set-Cookie"), "|")
		if strings.Contains(cookies, "kild_sandbox=tok") != (what == "the link") || !strings.Contains(cookies, "app=1") {
			t.Errorf("%s: cookies %q", what, cookies)
		}
	}
	if res, _ := ask("sandbox_2:3000", "/"); res.StatusCode != 200 {
		t.Errorf("a public port: %d", res.StatusCode)
	}
	if res, _ := ask("sandbox_9:3000", "/", "X-Kild-Access-Token", "tok"); res.StatusCode != 502 || got != nil {
		t.Errorf("a port nobody exposed: %d", res.StatusCode)
	}

	// The editor talks over a WebSocket: with the token it opens and carries both ways, without it does not.
	door := httptest.NewServer(e.Front())
	defer door.Close()
	socket := func(cookie string) (int, string) {
		t.Helper()
		c, err := net.Dial("tcp", strings.TrimPrefix(door.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		_ = c.SetDeadline(time.Now().Add(20 * time.Second))
		_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n"+router.FrontHeader+": "+private+"\r\nCookie: "+cookie+"\r\n\r\n")
		in := bufio.NewReader(c)
		res, err := http.ReadResponse(in, nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != http.StatusSwitchingProtocols {
			return res.StatusCode, ""
		}
		_, _ = io.WriteString(c, "hello\n")
		line, _ := in.ReadString('\n')
		return res.StatusCode, line
	}
	if code, line := socket("kild_sandbox=tok"); code != http.StatusSwitchingProtocols || line != "echo hello\n" {
		t.Errorf("the editor's socket: %d %q", code, line)
	}
	if code, _ := socket("kild_sandbox=guess"); code != http.StatusUnauthorized {
		t.Errorf("a socket without the token: %d", code)
	}

	app.Close() // what ran there is gone: an answer in words, not an empty one
	if res, body := ask("sandbox_2:3000", "/"); res.StatusCode != 502 || !strings.Contains(body, "did not answer") {
		t.Errorf("nothing behind the port: %d %q", res.StatusCode, body)
	}
}
