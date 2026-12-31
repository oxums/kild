package nodes

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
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

// syncListener opens, moves or closes the port so it matches the settings, without a
// restart. Open tunnels are not touched: they left the listener.
func (s *Service) syncListener(ctx context.Context) {
	s.lisMu.Lock()
	defer s.lisMu.Unlock()
	want := s.wanted()
	s.mu.Lock()
	a := s.authority
	var over []*listener
	s.lis = slices.DeleteFunc(slices.Clone(s.lis), func(l *listener) bool {
		if slices.Contains(want, l.addr) {
			return false
		}
		over = append(over, l)
		return true
	})
	there := slices.Clone(s.lis)
	s.mu.Unlock()
	first := "" // the one nodes dial; another may stay shut, such as that for IPv6 where it is off
	if len(want) > 0 {
		first = want[0]
	}
	for _, l := range over { // before others open: they may have the same port
		l.close()
		s.log.Info("closed the node address", "address", l.addr)
	}
	want = slices.DeleteFunc(want, func(addr string) bool {
		return slices.ContainsFunc(there, func(l *listener) bool { return l.addr == addr })
	})
	if len(want) == 0 {
		why := ""
		if len(there) == 0 {
			why = s.tailnetWaits()
		}
		s.listenFailed("", why)
		return
	}
	if a == nil { // cluster.listen is set but nothing was ever added
		if _, err := s.ensureAuthority(ctx); err != nil {
			s.listenFailed(want[0], err.Error())
			return
		}
	}
	why, opened := "", false
	for _, addr := range want {
		l, err := s.listen(addr)
		if err != nil {
			said := s.explainListen(addr, err)
			if addr == first {
				why = said
			} else if s.lisPart != said {
				s.lisPart = said
				s.log.Warn("one of the node addresses is not open; Kild goes on trying", "address", addr, "err", said)
			}
			continue
		}
		s.mu.Lock()
		s.lis, opened = append(s.lis, l), true
		s.mu.Unlock()
		s.log.Info("listening for nodes", "address", addr)
	}
	s.listenFailed(first, why)
	if !opened {
		return
	}
	s.changed("")
	if s.tailnetOnly() { // a config file cannot ask first
		s.mu.Lock()
		names := s.besideTailnet()
		s.mu.Unlock()
		if len(names) > 0 {
			s.log.Warn("nodes are let in over Tailscale only (cluster.listen), and these come over TCP another way: they cannot come back", "nodes", strings.Join(names, ", "))
		}
	}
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
	key, only := link.SetListen.Key, s.tailnetOnly()
	if only { // cluster.listen would open it at every address
		key = link.SetListenDefault.Key
	}
	switch {
	case netx.InUse(err):
		who := s.o.PortOwner(port)
		if who == "" {
			who = "another program"
		}
		return fmt.Sprintf("port %s on this server is taken by %s, so nodes cannot connect. Stop that program, or give nodes another port: kild config set %s :%s", port, who, key, otherPort(port))
	case netx.Denied(err):
		return fmt.Sprintf("this server may not open port %s: ports below 1024 need root. Use a higher one: kild config set %s :%s", port, key, link.DefaultPort)
	case only:
		return fmt.Sprintf("nodes are let in over Tailscale only (cluster.listen), and this server cannot listen on its Tailscale address %s yet: %v. Kild tries again every second. If it stays: sudo systemctl restart tailscaled", addr, err)
	}
	return fmt.Sprintf("the server cannot listen on %q: %v. cluster.listen is [address]:port, such as :%s, and the address has to be one of this machine's own. Or it is tailscale, or off", addr, err, link.DefaultPort)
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
	l := &listener{addr: addr, port: port, ln: &tailnetCaller{Listener: raw, only: s.tailnetOnly, log: s.log}}
	l.srv = s.serve(l.ln, false, func(err error) {
		s.log.Error("the node address stopped", "address", addr, "err", err)
		s.mu.Lock()
		s.lis = slices.DeleteFunc(slices.Clone(s.lis), func(o *listener) bool { return o == l }) // the loop opens it again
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
		if at, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok && !https {
			c.at = addrOf(at.String()).Unmap().WithZone("").String()
		}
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
	l := Listener{Address: strings.Join(s.wanted(), ", "), Via: s.preferred(ctx), Ways: s.ways(ctx, ""), Own: s.own(), Tailscale: s.Tailnet()}
	if set := link.SetListen.Get(s.cfg, config.Instance); l.Address == "" && set != link.ListenOff {
		l.Address = cmp.Or(set, link.SetListenDefault.Get(s.cfg, config.Instance))
	}
	if len(http.Servers) > 0 {
		s.look(http.Servers[0], false)
	}
	s.mu.Lock()
	open, broken, used := len(s.lis) > 0, s.lisErr, s.uses(link.ViaTCP) || s.uses(link.ViaTailscale)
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
