package buildhost

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// gateway is the way of one build to the server, for its source and its image:
// an address on loopback with a login only its builder gets. Everybody else on
// this machine gets a 401 there, the steps of the build itself included, which
// share this network.
type gateway struct {
	addr, password string
	srv            *http.Server
	end            context.CancelFunc // of every request
	broken         atomic.Bool        // one did not reach the server
	spare          []string           // paths it builds without: its caches

	server       http.RoundTripper
	limit, every time.Duration // how long a request waits for a line that is down, and how often it looks
	down         atomic.Int64  // since when it is, in Unix nanoseconds; 0: it is not
}

const gatewayUser = "build"

// cachePath is where the build's cache folders are (D470). It builds without them.
const cachePath = "/cache/"

func openGateway(server http.RoundTripper, right string, shared *buildcachev1.CacheDescriptors, limit, every time.Duration, log *slog.Logger) (*gateway, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("open a local port for the build's source and image: %w", err)
	}
	g := &gateway{addr: ln.Addr().String(), password: rand.Text(), server: server, limit: limit, every: every}
	to := "/build/" + right
	g.spare = []string{to + cachePath}
	for _, r := range slices.Concat(shared.GetImports(), shared.GetExports()) {
		repo, _, _ := strings.Cut(r.Attrs["ref"], ":")
		g.spare = append(g.spare, to+"/v2/"+repo+"/")
	}
	proxy := &httputil.ReverseProxy{Transport: g, ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelDebug),
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Path = to + p.In.URL.Path
			if p.In.URL.RawPath != "" {
				p.Out.URL.RawPath = to + p.In.URL.RawPath
			}
			p.Out.Header.Del("Authorization") // this machine's certificate says who asks
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			spare := slices.ContainsFunc(g.spare, func(p string) bool { return strings.HasPrefix(r.URL.Path, p) })
			if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/") { // BuildKit chose a layer of the cache over building it, and now has neither
				spare = false
			}
			if r.Context().Err() == nil && !spare { // BuildKit waits for it still
				g.broken.Store(true)
			}
			log.Debug("a build asked the server", "path", r.URL.Path, "err", err)
			http.Error(w, "this machine could not ask the Kild server: "+err.Error(), http.StatusBadGateway) // BuildKit tries again
		}}
	ctx, end := context.WithCancel(context.Background())
	g.end = end
	g.srv = &http.Server{BaseContext: func(net.Listener) context.Context { return ctx }, ReadHeaderTimeout: 10 * time.Second, ErrorLog: proxy.ErrorLog, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pw, _ := r.BasicAuth()
		if user != gatewayUser || subtle.ConstantTimeCompare([]byte(pw), []byte(g.password)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="Kild build"`)
			http.Error(w, "this address is for one build of Kild", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/source" && r.URL.Path != "/v2" && !strings.HasPrefix(r.URL.Path, "/v2/") && !strings.HasPrefix(r.URL.Path, cachePath) {
			http.NotFound(w, r)
			return
		}
		proxy.ServeHTTP(w, r)
	})}
	go func() { _ = g.srv.Serve(ln) }() // until close
	return g, nil
}

// RoundTrip asks the server, and waits for a line that is down as long as the
// server waits for this machine: BuildKit gives up after 4 to 7 seconds. What has
// sent some of its body goes back to BuildKit, which starts that layer anew.
func (g *gateway) RoundTrip(r *http.Request) (*http.Response, error) {
	body := &untouched{ReadCloser: r.Body}
	for {
		try := r.WithContext(r.Context())
		if r.Body != nil {
			try.Body = body
		}
		res, err := g.server.RoundTrip(try)
		if err == nil {
			g.down.Store(0)
			return res, nil
		}
		if r.Context().Err() != nil { // whoever asked went away: that says nothing of the line
			return nil, err
		}
		g.down.CompareAndSwap(0, time.Now().UnixNano())
		if body.read.Load() || time.Since(time.Unix(0, g.down.Load())) > g.limit {
			return nil, err
		}
		select {
		case <-r.Context().Done():
			return nil, err
		case <-time.After(g.every):
		}
	}
}

// untouched is a body that knows whether anybody read of it. The proxy closes it.
type untouched struct {
	io.ReadCloser
	read atomic.Bool
}

func (b *untouched) Read(p []byte) (int, error) { b.read.Store(true); return b.ReadCloser.Read(p) }
func (b *untouched) Close() error               { return nil }

// give puts the gateway's addresses and login into a build's request.
func (g *gateway) give(r *builderv1.BuildRequest) {
	for _, c := range slices.Concat(r.GetCache().GetImports(), r.GetCache().GetExports()) {
		c.Attrs["ref"], c.Attrs["registry.insecure"] = g.addr+"/"+c.Attrs["ref"], "true"
	}
	if a := r.GetSource().GetArchive(); a != nil {
		a.Url = (&url.URL{Scheme: "http", User: url.UserPassword(gatewayUser, g.password), Host: g.addr, Path: "/source"}).String()
	}
	if r.Folders != nil {
		r.Folders.Url = (&url.URL{Scheme: "http", User: url.UserPassword(gatewayUser, g.password), Host: g.addr, Path: cachePath}).String()
	}
	_, image, _ := strings.Cut(r.ImageRef, "/")
	r.ImageRef = g.addr + "/" + image
	r.RegistryLogins = append(r.RegistryLogins, &builderv1.RegistryLogin{Server: g.addr, Username: gatewayUser, Password: g.password})
}

func (g *gateway) close() { g.end(); _ = g.srv.Close() }
