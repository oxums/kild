package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/nodes/link"
)

// What a node does beside the connections the server calls it on: it carries
// WireGuard's packets where UDP does not get through (D427), makes requests of its
// own (D428), and gets out through its company's proxy.

// useProxy has what this agent starts (the components that pull images, the updater)
// get out through the proxy of the shell that joined this machine, as its connection
// to the server does. A proxy in the agent's own environment comes first.
// shortcut: Go reads the proxy once for what this process itself downloads, so an agent that did so before it joined goes on without until it restarts. Give core/image a transport of its own if that ever matters.
func (a *Agent) useProxy(ctx context.Context, id *link.Identity) {
	want := a.env
	if id != nil && id.Proxy != "" && want[0] == "" {
		want = [2]string{id.Proxy, cmp.Or(want[1], id.NoProxy)}
	}
	var have [2]string
	if have[0], have[1] = link.ProxyFromEnvironment(); have == want {
		return
	}
	if err := errors.Join(os.Setenv("HTTPS_PROXY", want[0]), os.Setenv("NO_PROXY", want[1])); err != nil {
		a.log.Warn("the proxy this machine joined through is not used", "err", err)
		return
	}
	for _, s := range a.host.List() {
		if !s.Enabled || !pulls(s.Component) {
			continue
		}
		if err := a.host.Restart(ctx, s.ID); err != nil { // what it runs goes on
			a.log.Warn("this component does not use the machine's proxy until it restarts", "component", s.Name, "err", err)
		}
	}
}

// carry keeps one more connection open for as long as this machine is a node: the
// one WireGuard's packets go over while UDP between it and the server is blocked.
// It is there before anybody needs it, so services answer again within seconds.
func (r *remote) carry(ctx context.Context) {
	c, err := link.NewCarrier(link.CarrierOptionsFrom(r.cfg, true))
	if err != nil {
		r.log.Warn("without UDP this machine will not reach the others", "err", err)
		return
	}
	defer c.Close()
	var wg sync.WaitGroup
	defer wg.Wait()
	const first = 250 * time.Millisecond
	wait, lastWhy, tooOld := first, "", ""
	for ctx.Err() == nil {
		sleep := wait/2 + rand.N(wait/2+1)
		r.mu.Lock()
		up, renewed, version := r.up > 0, r.renewed, r.welcome.GetServerVersion()
		r.mu.Unlock()
		if up && (tooOld == "" || version != tooOld) {
			tooOld = ""
			opened := time.Now()
			ended, err := r.openPackets(ctx, c, &wg)
			if err == nil {
				select {
				case <-ctx.Done():
					return
				case <-renewed: // the next one first: it takes the place of this one
					wait = first
					continue
				case err = <-ended:
				}
				if time.Since(opened) > r.silence() {
					wait, sleep = first, 0
				}
			}
			if errors.Is(err, link.ErrNoPackets) {
				tooOld = cmp.Or(version, "?") // asked again once the server is another one
			}
			if err != nil && err.Error() != lastWhy {
				lastWhy = err.Error()
				r.log.Debug("no connection for the network between nodes; trying again", "err", err)
			}
			wait = min(2*wait, max(first, r.longest()))
		}
		select {
		case <-ctx.Done():
		case <-time.After(sleep):
		}
	}
}

// openPackets opens such a connection; ended gets the reason when it is over.
func (r *remote) openPackets(ctx context.Context, c *link.Carrier, wg *sync.WaitGroup) (ended <-chan error, err error) {
	d, err := r.dialer(r.identity())
	if err != nil {
		return nil, err
	}
	conn, err := d.Dial(ctx, r.servers())
	if err != nil {
		return nil, err
	}
	p, err := link.OpenPackets(ctx, conn, r.boot, c.Addr().Port(), get(r.cfg, link.SetDialTimeout))
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	over := make(chan error, 1)
	wg.Go(func() { over <- c.Run(ctx, p, r.silence()) })
	return over, nil
}

// ownRequests carries requests this machine makes to the server, over connections
// of their own that are made and proven like the tunnel (core/nodes, Handle): a big
// one never delays a call of the server. The certificate says who asks.
type ownRequests struct {
	r *remote

	mu sync.Mutex
	id *link.Identity
	tr *http.Transport
}

// RoundTrip implements http.RoundTripper. Only the path, the query, the headers
// and the body of a request count.
func (o *ownRequests) RoundTrip(req *http.Request) (*http.Response, error) {
	id := o.r.identity()
	if id == nil {
		return nil, errors.New("this machine is no node any more")
	}
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host, req.Host = "http", link.ServerName, link.ServerName
	req.Header.Set(link.BootHeader, o.r.boot)
	return o.transport(id).RoundTrip(req)
}

func (o *ownRequests) transport(id *link.Identity) *http.Transport {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.id != id { // connections made with the certificate before are refused once this one was used
		if o.tr != nil {
			o.tr.CloseIdleConnections()
		}
		o.id = id
		o.tr = &http.Transport{DisableCompression: true, MaxIdleConnsPerHost: 4, IdleConnTimeout: get(o.r.cfg, link.SetDialTimeout) / 2, // the server closes them after the whole
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				d, err := o.r.dialer(id)
				if err != nil {
					return nil, err
				}
				return d.Dial(ctx, o.r.servers())
			}}
	}
	return o.tr
}

// pullProxy is where containerd on this machine asks for the images Kild built
// while the packets between nodes go over its connection too: they take a
// connection of their own then, instead of a TCP connection inside another one.
// It listens on loopback only, and the registry asks for the login all the same.
type pullProxy struct {
	mu   sync.Mutex
	addr string
}

func (p *pullProxy) open(tr http.RoundTripper, log *slog.Logger) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.addr != "" {
		return p.addr, nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("open a local port that images are pulled through: %w", err)
	}
	proxy := &httputil.ReverseProxy{Transport: tr, Rewrite: func(p *httputil.ProxyRequest) {},
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelDebug),
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			log.Warn("pulling an image from the server", "path", req.URL.Path, "err", err)
			http.Error(w, "Kild's agent could not ask the server for this image: "+err.Error(), http.StatusBadGateway)
		}}
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, ErrorLog: proxy.ErrorLog, Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v2" && !strings.HasPrefix(req.URL.Path, "/v2/") || req.Method != http.MethodGet && req.Method != http.MethodHead {
			http.Error(w, "Only images of the Kild server are pulled here", http.StatusNotFound)
			return
		}
		proxy.ServeHTTP(w, req)
	})}
	go func() {
		err := srv.Serve(ln)
		log.Warn("the local port that images are pulled through closed", "err", err)
		p.mu.Lock()
		p.addr = ""
		p.mu.Unlock()
	}()
	p.addr = ln.Addr().String()
	return p.addr, nil
}
