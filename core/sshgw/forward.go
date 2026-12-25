package sshgw

import (
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/lu2000luk/kild/core/auth"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// ForwardAllowed is forwardAllowed for kild connect's own destinations (D263).
func ForwardAllowed(host string, public bool) error { return forwardAllowed(host, public) }

// SetForwardPublic is sshgw.forward.public.
var SetForwardPublic = setForwardPublic

// forwardAllowed says whether ssh -L may reach host from inside a service:
// the service itself, the environment's .internal names and private
// addresses always (when forwarding is on); public addresses only with
// sshgw.forward.public.
func forwardAllowed(host string, public bool) error {
	h := strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if ip := net.ParseIP(h); ip != nil {
		switch {
		case ip.Equal(metadataIP) || ip.Equal(metadataIPv6) || ip.Equal(azureHostIP):
			return fmt.Errorf("%s is the cloud metadata address, which is never forwarded", host)
		case ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast(), public:
			return nil
		}
		return outside(host)
	}
	switch {
	case metadataNames[h]:
		return fmt.Errorf("%s is the cloud metadata service, which is never forwarded", host)
	case h == "" || h == "localhost", strings.HasSuffix(h, ".internal"), !strings.Contains(h, "."), public:
		return nil // .internal names and bare service hostnames resolve inside the environment
	}
	return outside(host)
}

var (
	metadataIP    = net.IPv4(169, 254, 169, 254)
	metadataIPv6  = net.ParseIP("fd00:ec2::254")
	azureHostIP   = net.IPv4(168, 63, 129, 16)
	metadataNames = map[string]bool{"metadata": true, "metadata.google.internal": true, "instance-data": true, "instance-data.ec2.internal": true}
)

func outside(host string) error {
	return fmt.Errorf("%s is outside the environment. Forward to the service itself (localhost), another service's .internal name, or a private address; "+
		"an admin can allow public destinations with sshgw.forward.public", host)
}

func (g *Gateway) forward(ctx context.Context, p *auth.Principal, user string, nc ssh.NewChannel) {
	var req struct {
		Host     string
		Port     uint32
		OrigHost string
		OrigPort uint32
	}
	if err := ssh.Unmarshal(nc.ExtraData(), &req); err != nil || req.Port == 0 || req.Port > 65535 {
		_ = nc.Reject(ssh.ConnectionFailed, "bad forward request")
		return
	}
	t, err := g.o.Backend.Resolve(ctx, p, user)
	if err != nil {
		_ = nc.Reject(ssh.Prohibited, problemText(err))
		return
	}
	if t.IsVolume {
		_ = nc.Reject(ssh.Prohibited, "a volume has no network to forward into: name a service")
		return
	}
	if !SetForward.Get(g.o.Config, t.Chain) {
		_ = nc.Reject(ssh.Prohibited, "port forwarding is off for this environment (sshgw.forward.enabled)")
		return
	}
	if err := forwardAllowed(req.Host, setForwardPublic.Get(g.o.Config, t.Chain)); err != nil {
		_ = nc.Reject(ssh.Prohibited, err.Error())
		return
	}
	wl, err := g.o.Backend.Workload(ctx, t)
	if err != nil {
		_ = nc.Reject(ssh.ConnectionFailed, problemText(err))
		return
	}
	if !wl.Caps.GetPortForward() {
		_ = nc.Reject(ssh.Prohibited, "the container backend "+wl.BackendID+" cannot forward ports")
		return
	}
	host := req.Host
	if host == "localhost" {
		host = ""
	}
	fctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream := wl.Backend.PortForward(fctx)
	if err := stream.Send(&containerv1.PortForwardRequest{Msg: &containerv1.PortForwardRequest_Start{Start: &containerv1.PortForwardStart{
		Handle: wl.Replica.Handle, Host: host, Port: req.Port}}}); err != nil {
		_ = nc.Reject(ssh.ConnectionFailed, problemText(err))
		return
	}
	first, err := stream.Receive()
	if err != nil || !first.GetConnected() {
		msg := "the workload did not connect"
		if err != nil {
			msg = problemText(err)
		}
		_ = nc.Reject(ssh.ConnectionFailed, msg)
		return
	}
	ch, reqs, err := nc.Accept()
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	started := time.Now()
	dest := fmt.Sprintf("%s:%d", req.Host, req.Port)
	g.o.Backend.Audit(ctx, p, t, "ssh.forward", map[string]any{"destination": dest, "replica": wl.Replica.Index})
	var in, out atomic.Int64
	go func() { // client → workload
		buf := make([]byte, 32<<10)
		for {
			n, err := ch.Read(buf)
			if n > 0 {
				in.Add(int64(n))
				if stream.Send(&containerv1.PortForwardRequest{Msg: &containerv1.PortForwardRequest_Data{Data: append([]byte(nil), buf[:n]...)}}) != nil {
					cancel()
					return
				}
			}
			if err != nil {
				_ = stream.Send(&containerv1.PortForwardRequest{Msg: &containerv1.PortForwardRequest_CloseWrite{CloseWrite: true}})
				if err != io.EOF {
					cancel()
				}
				return
			}
		}
	}()
	for {
		msg, err := stream.Receive()
		if err != nil {
			break
		}
		if d := msg.GetData(); len(d) > 0 {
			out.Add(int64(len(d)))
			if _, err := ch.Write(d); err != nil {
				break
			}
		}
	}
	_ = ch.CloseWrite()
	_ = ch.Close()
	_ = stream.CloseRequest()
	g.o.Backend.Audit(context.WithoutCancel(ctx), p, t, "ssh.forward.ended", map[string]any{"destination": dest, "bytesIn": in.Load(), "bytesOut": out.Load(),
		"seconds": int(time.Since(started).Seconds())})
}
