package nodes

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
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
	l := &listener{addr: addr, port: port, ln: raw}
	l.srv = s.serve(raw, false, func(err error) {
		s.log.Error("the node address stopped", "address", addr, "err", err)
		s.mu.Lock()
		if s.lis == l {
			s.lis = nil // the loop opens it again
		}
		s.mu.Unlock()
	})
	return l, nil
}

// serve speaks TLS and answers nodes on what raw accepts: connections to the node
// port, or (https) the insides of WebSockets that came to the dashboard's address.
func (s *Service) serve(raw net.Listener, https bool, stopped func(error)) *http.Server {
	timeout := dur(s.cfg, link.SetDialTimeout)
	answer := 2*timeout + dur(s.cfg, link.SetJoinDelay) + dur(s.cfg, link.SetCallTimeout)
	ln := &slots{Listener: raw, each: map[gate.BucketKey]int{}, max: func() int { return link.SetMaxPending.Get(s.cfg, config.Instance) },
		life: func() time.Duration { return timeout + answer }, https: https}
	srv := &http.Server{
		Handler:           s.handler(https),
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
	go func() {
		if err := srv.Serve(tls.NewListener(ln, s.tlsConfig())); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			stopped(err)
		}
	}()
	return srv
}

// handler is everything a stranger on the network can reach.
func (s *Service) handler(https bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /time", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Date", s.now().UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /tunnel", s.serveTunnel)
	mux.HandleFunc("GET /packets", s.servePackets)
	for pattern, h := range s.extra {
		mux.Handle(pattern, s.fromNode(h))
	}
	mux.Handle(nodev1connect.NewNodeServiceHandler(rpc{s}, connect.WithReadMaxBytes(64<<10)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := caller{addr: addrOf(r.RemoteAddr), https: https}
		if r.TLS != nil {
			c.certs = r.TLS.PeerCertificates
		}
		ctx := context.WithValue(r.Context(), callerKey{}, c)
		ctx = audit.WithClient(ctx, c.addr.Unmap().String(), Clean(r.UserAgent(), 128), "", "")
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Listener is how machines connect to this Kild now, for the page and the CLI.
func (s *Service) Listener(ctx context.Context) Listener {
	s.watchTailnet(ctx)
	tcp, http := s.way(ctx, link.ViaTCP, ""), s.way(ctx, link.ViaHTTP, "")
	l := Listener{Address: s.wanted(), Via: s.preferred(ctx), Ways: s.ways(ctx, ""), Own: s.own(), Tailscale: s.Tailnet()}
	if l.Address == "" && link.SetListen.Get(s.cfg, config.Instance) == "" {
		l.Address = link.SetListenDefault.Get(s.cfg, config.Instance)
	}
	if len(http.Servers) > 0 {
		s.look(http.Servers[0], false)
	}
	s.mu.Lock()
	open, broken, used := s.lis != nil, s.lisErr, s.uses(link.ViaTCP) || s.uses(link.ViaTailscale)
	s.mu.Unlock()
	l.Open, l.Servers, l.Warning = open, tcp.Servers, tcp.Problem
	if tcp.Asks {
		l.Warning += ". Give it an address that other machines reach directly: kild config set cluster.advertise " + s.example()
	}
	switch l.Via {
	case link.ViaHTTP:
		l.Open, l.Servers, l.Warning = true, http.Servers, http.Problem
	case link.ViaTailscale:
		l.Servers, l.Warning = s.addresses(ctx, link.ViaTailscale), ""
	}
	if l.Via != link.ViaHTTP || used { // otherwise nobody misses the port
		l.Error = broken
	}
	return l
}
