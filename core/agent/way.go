package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/nodes/link"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
	"github.com/lu2000luk/kild/gen/kild/node/v1/nodev1connect"
)

// Whether this machine connects over TCP or over HTTP is a person's choice (D426),
// and the agent never changes it by itself. Where TCP does not get through, it says
// so at the dashboard's address, and goes over to HTTP when it is told to there.

// adopt puts the addresses the server gives in front of the known ones, and has
// this machine connect by via from now on ("": as before). Both are kept on disk:
// after a restart it dials what it was last told.
func (r *remote) adopt(via string, addrs []string) error {
	addrs = addrs[:min(len(addrs), maxServers)]
	r.mu.Lock()
	id := r.id
	r.mu.Unlock()
	if id == nil || via == "" && slices.Equal(addrs, id.Servers[:min(len(addrs), len(id.Servers))]) {
		return nil // as with nearly every heartbeat
	}
	renewMu.Lock()
	defer renewMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.id == nil {
		return errors.New("this machine left that node a moment ago")
	}
	next := *r.id
	next.Via, next.Servers = cmp.Or(via, next.Via), slices.Clone(addrs)
	for _, a := range r.id.Servers {
		if !slices.Contains(next.Servers, a) && len(next.Servers) < maxServers {
			next.Servers = append(next.Servers, a)
		}
	}
	if err := r.replace(&next); err != nil {
		return err
	}
	if via != "" || r.up == 0 { // somebody picked a way or an address, or it was looking in the wrong place
		r.again()
	}
	r.id = &next
	return nil
}

// maxServers is how many addresses are kept.
const maxServers = 16

// cut is what a connection that ended right after it was made says: some firewalls
// let one through and then end it. With an answer in it, it was the server.
func cut(at string, err error) error {
	if _, refused := link.RefusalOf(err); refused {
		return err
	}
	kind := "cut"
	if errors.Is(err, link.ErrAnswer) {
		kind = "other"
	}
	return &link.DialError{Addr: at, Kind: kind, Err: err}
}

// lasting is how long a connection has to hold to count as one. What ends it
// without a word is noticed only after r.silence().
func (r *remote) lasting() time.Duration { return 2 * r.silence() }

// blocked is what keeps TCP from getting through, and the addresses where HTTP may
// work. nil while TCP works, or has not been away for long enough to say so.
func (r *remote) blocked() (*link.DialError, []string) {
	silence := r.silence()
	r.mu.Lock()
	defer r.mu.Unlock()
	var why *link.DialError
	if r.id == nil || r.id.Way() != link.ViaTCP || r.up > 0 || time.Since(r.down) < silence || !errors.As(r.why, &why) {
		return nil, nil
	}
	return why, r.known(link.ViaHTTP)
}

// report says at the dashboard's address that TCP does not get through.
func report(ctx context.Context, d *link.Dialer, ask []string, most time.Duration, why *link.DialError, req *nodev1.ReportBlockedRequest) (*nodev1.ReportBlockedResponse, error) {
	req.Address, req.Kind = why.Addr, why.Kind
	req.Hostname, _ = os.Hostname()
	res, err := call(ctx, d, ask, most, func(ctx context.Context, cl nodev1connect.NodeServiceClient) (*connect.Response[nodev1.ReportBlockedResponse], error) {
		return cl.ReportBlocked(ctx, connect.NewRequest(req))
	})
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// reportBlocked does that for as long as it lasts, and takes what the server
// answers: other addresses to try, or that somebody picked HTTP. It returns whether
// the server said that this machine was removed.
func (r *remote) reportBlocked(ctx context.Context) (removed bool) {
	wait, lastWhy := time.Duration(0), ""
	for {
		every := get(r.cfg, link.SetAsk)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(max(wait, every)):
		}
		why, ask := r.blocked()
		if len(ask) == 0 {
			wait = 0
			continue
		}
		wait = min(2*max(wait, every), max(every, r.longest()))
		d, err := r.dialer(r.identity())
		if err != nil {
			continue // renewLoop says why
		}
		res, err := report(ctx, d, ask, get(r.cfg, link.SetHeartbeatTimeout), why, &nodev1.ReportBlockedRequest{BootId: r.boot, Waits: true})
		if ref, ok := link.RefusalOf(err); ok && ref.Code == "removed" {
			r.gone(err)
			return true
		}
		if err == nil {
			via := ""
			if res.UseHttp {
				via = link.ViaHTTP
				r.log.Info("TCP does not get through, and the server says to use HTTP: this machine connects that way from now on")
			}
			err = r.adopt(via, res.ServerAddresses)
		}
		if err != nil && ctx.Err() == nil && err.Error() != lastWhy {
			lastWhy = err.Error()
			r.log.Warn("saying at the dashboard's address that TCP does not get through; trying again", "err", err)
		}
	}
}

// SetVia has this machine connect another way from now on, or at another address.
// That is proven first, beside the connections that are open: when it fails,
// nothing changes.
func (n *nodeService) SetVia(ctx context.Context, req *connect.Request[nodev1.SetViaRequest]) (*connect.Response[nodev1.SetViaResponse], error) {
	r, via := n.r, link.ViaTCP
	if req.Msg.Http {
		via = link.ViaHTTP
	}
	addrs := link.Only(via, req.Msg.ServerAddresses)
	r.mu.Lock()
	if len(addrs) == 0 && r.id != nil {
		addrs = r.known(via)
	}
	r.mu.Unlock()
	if len(addrs) == 0 {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("this machine knows no address of the server for that way"))
	}
	if err := r.try(ctx, addrs); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	if err := r.adopt(via, req.Msg.ServerAddresses); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("save it on that machine: %w", err))
	}
	r.log.Info("this machine connects another way from now on", "via", via, "addresses", addrs)
	return connect.NewResponse(&nodev1.SetViaResponse{}), nil
}

// trial answers the one call the server makes on a connection that is only tried.
type trial struct {
	nodev1connect.UnimplementedNodeAgentServiceHandler
	called chan struct{}
}

func (t trial) Heartbeat(context.Context, *connect.Request[nodev1.HeartbeatRequest]) (*connect.Response[nodev1.HeartbeatResponse], error) {
	select {
	case t.called <- struct{}{}:
	default:
	}
	return connect.NewResponse(&nodev1.HeartbeatResponse{}), nil
}

// try goes the whole way at one of addrs: it opens a connection there like those
// that stay, and waits until the server has called on it and hung up.
func (r *remote) try(ctx context.Context, addrs []string) error {
	id := r.identity()
	if id == nil {
		return errors.New("this machine is no node any more")
	}
	d, err := r.dialer(id)
	if err != nil {
		return err
	}
	conn, err := d.Dial(ctx, addrs)
	if err != nil {
		return err
	}
	limit := get(r.cfg, link.SetDialTimeout)
	tun, _, err := link.OpenTunnel(ctx, conn, &nodev1.TunnelHello{BootId: r.boot, TimeMs: time.Now().UnixMilli(), Https: true, Trial: true}, limit)
	if err != nil {
		_ = conn.Close()
		return cut(d.At(), err)
	}
	t := trial{called: make(chan struct{}, 1)}
	mux := http.NewServeMux()
	mux.Handle(nodev1connect.NewNodeAgentServiceHandler(t))
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	err = link.Serve(ctx, tun, mux, limit, 10)
	select {
	case <-t.called:
		return nil
	default:
		return cut(d.At(), cmp.Or(err, errors.New("the server hung up")))
	}
}

// ---- before this machine is a node ----

// way sorts what a join command says: by which way, and every address in full.
func (o JoinOptions) way() (via string, all []string, err error) {
	for _, a := range o.Servers {
		a, err := link.Address(a, link.DefaultPort)
		if err != nil {
			return "", nil, err
		}
		all = append(all, a)
	}
	via = o.Via
	switch {
	case via == "" && len(all) > 0:
		via = link.Via(all[0])
	case via != link.ViaTCP && via != link.ViaHTTP:
		return "", nil, fmt.Errorf("%q is no way to connect. Give --via tcp or --via http", via)
	}
	switch {
	case len(link.Only(via, all)) > 0:
		return via, all, nil
	case via == link.ViaHTTP:
		return "", nil, errors.New("HTTP needs the address the dashboard opens with, such as --server https://kild.example.com")
	}
	return "", nil, errors.New("TCP needs an address that leads straight to the server, such as --server 203.0.113.7")
}

// Reach finds out whether this machine gets to the server by the way it was told
// to use. It changes nothing here, and the token stays unused.
//
// TCP that does not get through is reported at the dashboard's address when the
// command names it (D426). With blocked, which is then told why, Reach goes on
// until TCP works, somebody picks HTTP on the server, the token is over, or ctx
// ends. Without it, it fails at once. It returns the way to join by.
func Reach(ctx context.Context, cfg *config.Resolver, o JoinOptions, blocked func(error)) (string, error) {
	d, t, err := o.dialer(cfg)
	if err != nil {
		return "", err
	}
	via, all, err := o.way()
	if err != nil {
		return "", err
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	dial := func() error {
		one := *d
		conn, err := one.Dial(ctx, link.Only(via, all))
		if err == nil {
			_ = conn.Close()
		}
		return err
	}
	err = dial()
	ask, why := link.Only(link.ViaHTTP, all), (*link.DialError)(nil)
	if err == nil || via == link.ViaHTTP || len(ask) == 0 || !errors.As(err, &why) {
		return via, err
	}
	every, open := get(cfg, link.SetAsk), make(chan struct{}, 1)
	for first := true; ; first = false {
		asker := *d
		res, rerr := report(ctx, &asker, ask, get(cfg, link.SetHeartbeatTimeout), why, &nodev1.ReportBlockedRequest{TokenId: t.ID, Secret: t.Secret, Waits: blocked != nil})
		_, refused := link.RefusalOf(rerr)
		switch {
		case ctx.Err() != nil:
			return "", ctx.Err()
		case rerr == nil && res.UseHttp:
			return link.ViaHTTP, nil
		case refused: // this command is over
			return "", rerr
		case rerr != nil && first:
			return "", fmt.Errorf("%w. HTTP does not get through either: %w", err, rerr)
		case blocked == nil:
			return "", fmt.Errorf("%w. Or connect over HTTP, which is slower and needs no open port: the same command with --via http", err)
		}
		if first {
			blocked(err)
			go func() { // somebody may open the port meanwhile
				for dial() != nil {
					select {
					case <-ctx.Done():
						return
					case <-time.After(every):
					}
				}
				open <- struct{}{}
			}()
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-open:
			return link.ViaTCP, nil
		case <-time.After(every):
		}
	}
}
