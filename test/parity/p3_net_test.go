package parity

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/tailscale"
	"github.com/lu2000luk/kild/core/tailscale/tailscaletest"
	"github.com/lu2000luk/kild/plugins/ingress/cf/cftest"
)

// P3 net (docs/28, net agent; D88, D89). Public API only. The outside world
// runs in this test process: a fake Cloudflare API and edge (cftest), a stub
// router, and, for egress, net/fake's Probe playing the check URL.

// A service published through Cloudflare Tunnel: Kild makes the tunnel's
// ingress rule and a proxied CNAME, the exposure lists the route as ready,
// and a request to the public name reaches the router with its Host while
// nothing on this host was opened for it. Tailscale's twin is
// TestExposureTailscale below.
func TestExposureCloudflareTunnel(t *testing.T) {
	c := item(t, "exposures.cloudflare-tunnel")
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "router got Host %s", r.Host)
	}))
	defer router.Close()
	zone := fmt.Sprintf("parity%d.example.com", seq.Add(1))
	cf := cftest.NewFake(zone)
	api := httptest.NewServer(cf.Handler())
	defer api.Close()

	var ci struct{ ID, Name string }
	name := fmt.Sprintf("Parity tunnel %d", seq.Add(1))
	c.ok(t, "POST", "/v1/components", map[string]any{"component": "n/cf", "name": name,
		"config": map[string]any{"apiToken": cftest.Token, "zone": zone, "connector": "external", "apiBase": api.URL, "routerUrl": router.URL, "statusMillis": 100}}, &ci)
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/components/"+ci.ID+"?confirm="+url.QueryEscape(name), nil, nil) })

	p := newProject(t, c)
	host := "app." + zone
	id := p.service(t, "tunnelled", map[string]any{"domains": []map[string]any{{"kind": "tunnel", "host": host, "exposure": ci.ID}}}, nil)
	p.apply(t, true, "parity: publish through a tunnel")
	p.waitActive(t, id)

	var routeURL string
	eventually(t, func() string { return "the exposure never listed " + host + " as ready" }, func() bool {
		var out struct {
			Items []struct {
				ID     string
				Routes []struct {
					ResourceID string
					State      string
					PublicUrls []string
				}
			}
		}
		if c.call("GET", "/v1/ingress/exposures", nil, &out) != nil {
			return false
		}
		for _, x := range out.Items {
			for _, r := range x.Routes {
				if x.ID == ci.ID && r.ResourceID == id && r.State == "ready" && len(r.PublicUrls) > 0 {
					routeURL = r.PublicUrls[0]
				}
			}
		}
		return routeURL != ""
	})
	if routeURL != "https://"+host {
		t.Errorf("public URL %q, want https://%s", routeURL, host)
	}
	var cname bool
	for _, r := range cf.Records() {
		cname = cname || r.Name == host && r.Type == "CNAME" && r.Proxied && strings.HasSuffix(r.Content, ".cfargotunnel.com")
	}
	if !cname {
		t.Fatalf("no proxied CNAME to the tunnel for %s: %v", host, cf.Records())
	}
	if code, body := cf.Edge(host, "/"); code != http.StatusOK || body != "router got Host "+host {
		t.Fatalf("through the tunnel: %d %q, want the router to answer for %s", code, body, host)
	}
	// No public port: the service's domains hold no TCP/UDP entry and no public port.
	v := p.view(t).res(t, id)
	if raw := fmt.Sprint(v.Config["domains"]); strings.Contains(raw, "publicPort") {
		t.Errorf("a tunnel domain was given a public port: %s", raw)
	}
	// A saved tunnel is edited and checked with its real token, not with the
	// encrypted one of the database.
	c.ok(t, "PUT", "/v1/publishing", map[string]any{"exposure": map[string]any{"id": ci.ID, "haveCertificate": true}}, nil)
	var res struct {
		Checks []struct{ ID, State, Why string }
	}
	c.ok(t, "POST", "/v1/publishing/check", map[string]any{"via": ci.ID}, &res)
	if len(res.Checks) == 0 || res.Checks[0].ID != "token" || res.Checks[0].State != "ok" {
		t.Errorf("the token after an edit: %+v, want it accepted", res.Checks)
	}
}

// A project's outbound traffic leaves from its egress gateway's address,
// checked from outside: before, the check URL sees this host; after the
// project picks the gateway (e/fake standing in for e/gateway: same l3
// WireGuard path), it sees the gateway's address and Kild says it matches.
func TestEgressGatewayAddress(t *testing.T) {
	c := item(t, "egress.gateway-address")
	const gw = "203.0.113.50"
	var ci struct{ ID, Name string }
	name := fmt.Sprintf("Parity gateway %d", seq.Add(1))
	c.ok(t, "POST", "/v1/components", map[string]any{"component": "e/fake", "name": name, "config": map[string]any{"kind": "l3", "publicAddress": gw}}, &ci)
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/components/"+ci.ID+"?confirm="+url.QueryEscape(name), nil, nil) })

	p := newProject(t, c)
	p.deployOne(t, p.service(t, "app", nil, nil)) // the check probes from the environment's network, which a deployment creates
	type result struct {
		Observed, Expected, Error string
		Match                     bool
	}
	check := func() result {
		var r result
		c.ok(t, "POST", "/v1/projects/"+p.ID+"/egress/check", map[string]string{"environmentId": p.Env}, &r)
		return r
	}
	if r := check(); r.Observed == gw || r.Error != "" {
		t.Fatalf("before the gateway: %+v, want this host's own address", r)
	}

	var v struct {
		Instance  string
		Instances []struct{ ID, PublicAddress string }
	}
	c.ok(t, "PUT", "/v1/projects/"+p.ID+"/egress", map[string]any{"instance": ci.ID}, &v)
	if v.Instance != ci.ID {
		t.Fatalf("instance %q after PUT, want %s", v.Instance, ci.ID)
	}
	var last result
	eventually(t, func() string { return fmt.Sprintf("traffic never left from %s: %+v", gw, last) }, func() bool {
		last = check()
		return last.Observed == gw && last.Match
	})

	// Back to this host.
	c.ok(t, "PUT", "/v1/projects/"+p.ID+"/egress", map[string]any{"reset": []string{"instance"}}, &v)
	if r := check(); r.Observed == gw {
		t.Errorf("after reset: %+v, still leaving from the gateway", r)
	}
}

// fakeTailscale builds tailscaletest's fake CLI next to the file with its state.
func fakeTailscale(t *testing.T, st tailscaletest.State) (cli, stateFile string) {
	t.Helper()
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cli = filepath.Join(dir, "tailscale")
	if runtime.GOOS == "windows" {
		cli += ".exe"
	}
	build := exec.Command("go", "build", "-o", cli, "./core/tailscale/tailscaletest/faketailscale")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the fake tailscale: %v\n%s", err, out)
	}
	stateFile = filepath.Join(dir, "tailscale.json")
	raw, _ := json.Marshal(st)
	if err := os.WriteFile(stateFile, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return cli, stateFile
}

// A service published through this host's own Tailscale (D109): n/ts finds
// the tailnet's name in tailscaled, asks it to serve the machine's name to
// the router (tailscale serve --https=443), and the exposure lists the route
// as ready. tailscaled is tailscaletest's fake CLI, built next to its state
// file; the request path itself (tailscaled to the router, Host kept) is
// tailscaled's own and is not faked here.
func TestExposureTailscale(t *testing.T) {
	c := item(t, "exposures.tailscale")
	cli, stateFile := fakeTailscale(t, tailscaletest.Running())
	const router = "http://127.0.0.1:18081"

	var ci struct{ ID, Name string }
	name := fmt.Sprintf("Parity tailnet %d", seq.Add(1))
	c.ok(t, "POST", "/v1/components", map[string]any{"component": "n/ts", "name": name,
		"config": map[string]any{"cliPath": cli, "routerUrl": router, "statusMillis": 100, "retrySeconds": 5}}, &ci)
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/components/"+ci.ID+"?confirm="+url.QueryEscape(name), nil, nil) })
	type exposures struct {
		Items []struct {
			ID           string
			HostSuffixes []string
			Routes       []struct {
				ResourceID string
				State      string
				PublicUrls []string
			}
		}
	}
	eventually(t, func() string { return "n/ts never read the tailnet's name from tailscaled" }, func() bool {
		var out exposures
		if c.call("GET", "/v1/ingress/exposures", nil, &out) != nil {
			return false
		}
		for _, x := range out.Items {
			if x.ID == ci.ID && slices.Contains(x.HostSuffixes, "tail1234.ts.net") {
				return true
			}
		}
		return false
	})

	p := newProject(t, c)
	host := "kild-host.tail1234.ts.net"
	id := p.service(t, "tailnetted", map[string]any{"domains": []map[string]any{{"kind": "tunnel", "host": host, "exposure": ci.ID}}}, nil)
	p.apply(t, true, "parity: publish on the tailnet")
	p.waitActive(t, id)
	var routeURL string
	eventually(t, func() string { return "the exposure never listed " + host + " as ready" }, func() bool {
		var out exposures
		if c.call("GET", "/v1/ingress/exposures", nil, &out) != nil {
			return false
		}
		for _, x := range out.Items {
			for _, r := range x.Routes {
				if x.ID == ci.ID && r.ResourceID == id && r.State == "ready" && len(r.PublicUrls) > 0 {
					routeURL = r.PublicUrls[0]
				}
			}
		}
		return routeURL != ""
	})
	if routeURL != "https://"+host {
		t.Errorf("public URL %q, want https://%s", routeURL, host)
	}
	var st tailscaletest.State
	if b, err := os.ReadFile(stateFile); err != nil || json.Unmarshal(b, &st) != nil {
		t.Fatalf("read the fake tailscaled: %v", err)
	}
	// D140: tailscaled proxies to the exposure's origin front on loopback, which forwards to the router.
	got := tailscale.Root(st.Serve.Web, host+":443")
	front, ok := strings.CutPrefix(got, "proxy ")
	if !ok || !strings.HasPrefix(front, "http://127.0.0.1:") {
		t.Fatalf("tailscaled serves %q at %s, want the exposure's origin front on loopback (calls: %q)", got, host, st.Calls)
	}
	req, _ := http.NewRequest(http.MethodGet, front+"/", nil)
	req.Host = host
	if res, err := http.DefaultClient.Do(req); err != nil {
		t.Fatalf("the origin front at %s does not answer: %v", front, err)
	} else {
		_ = res.Body.Close()
	}
	v := p.view(t).res(t, id)
	if raw := fmt.Sprint(v.Config["domains"]); strings.Contains(raw, "publicPort") {
		t.Errorf("a tunnel domain was given a public port: %s", raw)
	}
}
