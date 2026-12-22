package nodes

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/netx"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/router/gate"
	"github.com/lu2000luk/kild/gen/kild/node/v1/nodev1connect"
)

var errNoAuthority = errors.New("no node was ever added")

// syncListener opens, moves or closes the listener so it matches the settings,
// without a restart. Open tunnels are not touched: they left the listener.
func (s *Service) syncListener(ctx context.Context) {
	s.lisMu.Lock()
	defer s.lisMu.Unlock()
	want := s.wanted()
	s.mu.Lock()
	cur, a := s.lis, s.authority
	s.mu.Unlock()
	if cur != nil && cur.addr == want {
		return
	}
	if want != "" && a == nil { // cluster.listen is set but nothing was ever added
		if _, err := s.ensureAuthority(ctx); err != nil {
			s.listenFailed(want, err.Error())
			return
		}
	}
	if cur != nil {
		cur.close()
		s.log.Info("closed the node address", "address", cur.addr)
		s.mu.Lock()
		s.lis = nil
		s.mu.Unlock()
	}
	if want == "" {
		s.listenFailed("", "")
		return
	}
	l, err := s.listen(want)
	if err != nil {
		s.listenFailed(want, s.explainListen(want, err))
		return
	}
	s.mu.Lock()
	s.lis, s.lisErr = l, ""
	s.mu.Unlock()
	s.log.Info("listening for nodes", "address", want)
	s.changed("")
}

func (s *Service) listenFailed(addr, why string) {
	s.mu.Lock()
	same := s.lisErr == why
	s.lisErr = why
	s.mu.Unlock()
	if !same && why != "" {
		s.log.Error("the node address could not be opened", "address", addr, "err", why)
	}
	if !same {
		s.changed("")
	}
}

func (s *Service) explainListen(addr string, err error) string {
	_, port, _ := net.SplitHostPort(addr)
	switch {
	case netx.InUse(err):
		who := s.o.PortOwner(port)
		if who == "" {
			who = "another program"
		}
		return fmt.Sprintf("port %s on this server is taken by %s, so nodes cannot connect. Stop that program, or give nodes another port: kild config set cluster.listen :%s", port, who, otherPort(port))
	case netx.Denied(err):
		return fmt.Sprintf("this server may not open port %s: ports below 1024 need root. Use a higher one: kild config set cluster.listen :%s", port, link.DefaultPort)
	}
	return fmt.Sprintf("the server cannot listen on %q: %v. cluster.listen is [address]:port, such as :%s, and the address has to be one of this machine's own", addr, err, link.DefaultPort)
}

func otherPort(p string) string {
	if p == link.DefaultPort {
		return "7444"
	}
	return link.DefaultPort
}

func (s *Service) listen(addr string) (*listener, error) {
	raw, err := netx.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	_, port, _ := net.SplitHostPort(raw.Addr().String())
	timeout := dur(s.cfg, link.SetDialTimeout)
	answer := 2*timeout + dur(s.cfg, link.SetJoinDelay) + dur(s.cfg, link.SetCallTimeout)
	ln := &slots{Listener: raw, each: map[gate.BucketKey]int{}, max: func() int { return link.SetMaxPending.Get(s.cfg, config.Instance) },
		life: func() time.Duration { return timeout + answer }}
	srv := &http.Server{
		Handler:           s.handler(),
		ReadHeaderTimeout: timeout, // also the TLS handshake's
		ReadTimeout:       timeout, // both are lifted when a tunnel takes the connection over
		WriteTimeout:      answer,
		IdleTimeout:       timeout,
		MaxHeaderBytes:    32 << 10,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelDebug), // port scanners
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if tc, ok := c.(*tls.Conn); ok {
				return context.WithValue(ctx, connKey{}, tc.NetConn())
			}
			return ctx
		},
	}
	l := &listener{addr: addr, port: port, srv: srv, ln: raw}
	go func() {
		if err := srv.Serve(tls.NewListener(ln, s.tlsConfig())); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			s.log.Error("the node address stopped", "address", addr, "err", err)
			s.mu.Lock()
			if s.lis == l {
				s.lis = nil // the loop opens it again
			}
			s.mu.Unlock()
		}
	}()
	return l, nil
}

// handler is everything a stranger on the network can reach.
func (s *Service) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /time", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Date", s.now().UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /tunnel", s.serveTunnel)
	mux.Handle(nodev1connect.NewNodeServiceHandler(rpc{s}, connect.WithReadMaxBytes(64<<10)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := caller{addr: addrOf(r.RemoteAddr)}
		if r.TLS != nil {
			c.certs = r.TLS.PeerCertificates
		}
		ctx := context.WithValue(r.Context(), callerKey{}, c)
		ctx = audit.WithClient(ctx, c.addr.Unmap().String(), Clean(r.UserAgent(), 128), "", "")
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Listener is the state of the node address, for the page and the CLI.
func (s *Service) Listener(ctx context.Context) Listener {
	want := s.wanted()
	s.mu.Lock()
	l := Listener{Open: s.lis != nil, Address: want, Error: s.lisErr}
	s.mu.Unlock()
	if want == "" {
		l.Address = link.SetListenDefault.Get(s.cfg, config.Instance)
	}
	l.Servers = s.advertised(ctx)
	l.Warning = s.reachWarning(ctx, l.Servers)
	return l
}

// reachWarning says when other machines cannot get to the address in the join
// command: it is this machine's own name for itself, or a proxy's.
func (s *Service) reachWarning(ctx context.Context, servers []string) string {
	set := "Give an address other machines reach directly, such as this server's IP or Tailscale address: kild config set cluster.advertise <address>"
	if len(servers) == 0 {
		return "This Kild does not know its own address. " + set
	}
	if link.SetAdvertise.Get(s.cfg, config.Instance) == "" && s.o.Proxied(ctx) {
		return "This Kild is reached through a tunnel or proxy, which cannot carry the connection nodes make. " + set
	}
	for _, a := range servers {
		host, _, _ := net.SplitHostPort(a)
		if ip, err := netip.ParseAddr(host); host != "localhost" && !strings.HasSuffix(host, ".localhost") && (err != nil || !ip.IsLoopback() && !ip.IsUnspecified()) {
			return ""
		}
	}
	return "Other machines cannot reach " + servers[0] + ": that is each machine's name for itself. " + set
}
