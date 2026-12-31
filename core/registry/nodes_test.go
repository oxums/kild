package registry

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/netx"
)

func login(user, password string) []string {
	return []string{"Authorization", "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))}
}

// 15 of D353: a node gets what runs on it, for as long as it is a node, and nothing else.
func TestRemovedNodeRegistry(t *testing.T) {
	r, srv := newReg(t)
	mine, m := pushImage(t, srv, "kild/api", "v1", []byte("the layer of api"))
	pushImage(t, srv, "kild/api", "v2", []byte("a newer one"))
	theirs, _ := pushImage(t, srv, "kild/secret", "v1", []byte("another project's"))
	index := fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":%q,"manifests":[{"mediaType":%q,"digest":%q,"size":%d}]}`, mtOCIIndex, mtOCIManifest, mine, len(m))
	want(t, do(t, srv, "PUT", "/v2/kild/api/manifests/multi", index, "Content-Type", mtOCIIndex), 201)

	logins := map[string]string{"nd_1": "one", "nd_2": "two"}
	images := map[string][]string{"nd_1": {"kild/api:v1"}}
	node := httptest.NewServer(r.nodeHandler(NodeAccess{
		Login:  func(user, password string) (string, bool) { return user, password != "" && logins[user] == password },
		Images: func(_ context.Context, n string) ([]string, error) { return images[n], nil },
	}))
	defer node.Close()
	layer, conf, newer := digestOf([]byte("the layer of api")), digestOf([]byte(`{"architecture":"amd64","os":"linux","n":"v1"}`)), digestOf([]byte("a newer one"))
	get := func(path string, l []string) int {
		return do(t, node, "GET", path, nil, append([]string{"Accept", mtOCIManifest + ", " + mtOCIIndex}, l...)...).code
	}
	one := login("nd_1", "one")
	pulls := []string{"/v2/", "/v2/kild/api/manifests/v1", "/v2/kild/api/manifests/" + mine, "/v2/kild/api/blobs/" + layer, "/v2/kild/api/blobs/" + conf}
	for _, p := range pulls {
		if c := get(p, one); c != 200 {
			t.Errorf("%s: %d", p, c)
		}
	}
	for _, p := range []string{"/v2/kild/secret/manifests/v1", "/v2/kild/secret/manifests/" + theirs, "/v2/kild/api/manifests/v2", "/v2/kild/api/blobs/" + newer, "/v2/kild/secret/blobs/" + layer,
		"/v2/_catalog", "/v2/kild/api/tags/list", "/v2/kild/api/referrers/" + mine, "/v2/kild/../kild/secret/manifests/v1"} {
		if c := get(p, one); c == 200 {
			t.Errorf("a node got %s", p)
		}
	}
	if c := get("/v2/kild/api/manifests/v1", login("nd_2", "two")); c != 403 {
		t.Errorf("a node that runs nothing got an image: %d", c)
	}
	for _, method := range []string{"PUT", "POST", "PATCH", "DELETE"} {
		if c := do(t, node, method, "/v2/kild/api/manifests/v1", m, append(one, "Content-Type", mtOCIManifest)...).code; c != 405 {
			t.Errorf("%s: %d", method, c)
		}
	}
	for _, l := range [][]string{nil, login("nd_1", "two"), login("nd_1", ""), login("", ""), login("nd_9", "")} {
		if c := get("/v2/kild/api/manifests/v1", l); c != 401 {
			t.Errorf("login %v: %d", l, c)
		}
	}
	// An image for several platforms: the index, its manifests and their layers.
	images["nd_1"] = []string{"kild/api@" + digestOf(index)}
	for _, p := range []string{"/v2/kild/api/manifests/" + digestOf(index), "/v2/kild/api/manifests/" + mine, "/v2/kild/api/blobs/" + layer} {
		if c := get(p, one); c != 200 {
			t.Errorf("of an index, %s: %d", p, c)
		}
	}
	// Removed: the very next request is refused, also for what it pulled a moment ago.
	delete(logins, "nd_1")
	for _, p := range pulls {
		if c := get(p, one); c != 401 {
			t.Errorf("after the node was removed, %s: %d", p, c)
		}
	}
}

func TestNodeListener(t *testing.T) {
	_, srv := newReg(t)
	taken := strings.TrimPrefix(srv.URL, "http://127.0.0.1:")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	r2, _ := open(t, t.TempDir(), map[string]any{"registry.listen": "127.0.0.1:" + taken}) // as with registry.listen 0.0.0.0
	l := r2.ForNodes(NodeAccess{Login: func(string, string) (string, bool) { return "", false }, Relay: func(c net.Conn) {
		who, _, err := netx.ReadProxyHeader(c)
		_, _ = fmt.Fprint(c, who, " ", err)
		_ = c.Close()
	}})
	if p := l.Listen(netip.MustParseAddr("203.0.113.9")); p != 0 {
		t.Fatalf("listens on an address this machine does not have: %d", p)
	}
	p := l.Listen(netip.MustParseAddr("127.0.0.1"))
	if p == 0 || fmt.Sprint(p) == taken {
		t.Fatalf("port %d, and %s is taken", p, taken)
	}
	if again := l.Listen(netip.MustParseAddr("127.0.0.1")); again != p {
		t.Errorf("asked again, it moved to %d", again)
	}
	res, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/v2/", p)) //nolint:noctx // test
	must(err)
	_ = res.Body.Close()
	if res.StatusCode != 401 {
		t.Errorf("without a login: %d", res.StatusCode)
	}
	// A connection of a visitor (D439) is none of the registry's, whatever it says.
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", p))
	must(err)
	_, err = fmt.Fprintf(c, "%sGET /v2/ HTTP/1.1\r\nHost: a\r\n\r\n", netx.ProxyHeader(&net.TCPAddr{IP: net.IPv4(203, 0, 113, 9), Port: 5}, &net.TCPAddr{IP: net.IPv4(198, 51, 100, 7), Port: 25565}))
	must(err)
	if got, _ := io.ReadAll(c); string(got) != "203.0.113.9:5 <nil>" {
		t.Errorf("a visitor's connection got %q", got)
	}
	_ = c.Close()
	if l.Listen(netip.Addr{}) != 0 {
		t.Error("closed, and it has a port")
	}
	if res, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/v2/", p)); err == nil { //nolint:noctx // test
		_ = res.Body.Close()
		t.Error("still answers after it was closed")
	}
	cfg := config.NewResolver(nil, map[string]any{"registry.listen": "127.0.0.1:5100"})
	at := netip.MustParseAddrPort("10.89.255.1:5101")
	for ref, want := range map[string]string{"127.0.0.1:5100/kild/api@sha256:1": "10.89.255.1:5101/kild/api@sha256:1", "docker.io/library/alpine:3": "docker.io/library/alpine:3", "127.0.0.1:51000/x": "127.0.0.1:51000/x"} {
		if got := ForNode(cfg, ref, at); got != want {
			t.Errorf("%s: %s", ref, got)
		}
	}
}
