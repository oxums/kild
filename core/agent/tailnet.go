package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/doctor"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/tailscale"
)

// Over Tailscale (D463) a machine reaches the server through its own Tailscale, which
// has to be signed in to the same tailnet. A dial only finds that nothing answers, so
// this machine's Tailscale is asked why. Nothing is changed here.

// installTailscale is Tailscale's own way to install it (tailscale.com/download/linux).
const installTailscale = "curl -fsSL https://tailscale.com/install.sh | sh && sudo tailscale up"

// tunDevice is what tailscaled makes this machine's address on a tailnet with.
var tunDevice = "/dev/net/tun"

const needsTun = "it needs /dev/net/tun. In a container the host has to pass that on (Proxmox: pct set <id> --dev0 /dev/net/tun, then restart the container)"

// hasAddress: a device that tailscaled makes has an address of a tailnet here. The range
// alone says little: providers give out the one for IPv4 too.
var hasAddress = func() bool {
	ifs, _ := net.Interfaces()
	return slices.ContainsFunc(ifs, func(i net.Interface) bool {
		as, _ := i.Addrs()
		return strings.HasPrefix(strings.ToLower(i.Name), "tailscale") && slices.ContainsFunc(as, func(a net.Addr) bool {
			n, ok := a.(*net.IPNet)
			return ok && link.Tailnet(n.IP.String())
		})
	})
}

// OnServersTailnet: this node reaches its server through Tailscale, or did, and is still on
// that tailnet. Its way does not say so: on the disk it is TCP (link.Under).
func OnServersTailnet(id *link.Identity) bool {
	return hasAddress() && slices.ContainsFunc(id.Servers, func(a string) bool {
		host, _, _ := net.SplitHostPort(a)
		return link.Tailnet(host)
	})
}

func hasTun() bool {
	_, err := os.Stat(tunDevice)
	return err == nil || runtime.GOOS != "linux"
}

// ownTailscale is what keeps this machine from the server at servers, as far as its own
// Tailscale knows: a kind for the server, and words with the fix for whoever sits here.
// Where nothing is wrong with it, the tailnet's rules are left. "" when it does not say.
func ownTailscale(ctx context.Context, cfg *config.Resolver, servers []string) (kind, words string) {
	servers = link.Only(link.ViaTCP, servers)
	if len(servers) == 0 {
		return "", ""
	}
	host, port, _ := net.SplitHostPort(servers[0])
	rules := fmt.Sprintf("%s did not answer, and Tailscale works on this machine. The tailnet's rules (access controls), or a firewall on the server, probably keep it from TCP port %s there. An admin of the tailnet lets it through with this under grants: %s", servers[0], port, link.TailnetRule(host, port))
	st, err := doctor.TailscaleClient(cfg).Status(ctx)
	runs := err == nil
	if runs {
		err = st.Up()
	}
	var p *tailscale.Problem
	switch {
	case errors.As(err, &p) && p.Code == "missing" && hasAddress():
		return "tailscale_rules", rules // it runs in a container that shares this machine's network
	case errors.As(err, &p) && p.Code == "missing" && !hasTun():
		return "tailscale_userspace", "Tailscale is not installed on this machine, and " + needsTun + ". Then install it and sign in to the server's tailnet: " + installTailscale
	case errors.As(err, &p) && p.Code == "missing":
		return "tailscale_missing", "Tailscale is not installed on this machine. Install it and sign in to the server's tailnet: " + installTailscale
	case errors.As(err, &p) && p.Code == "login" && st.Over():
		return "tailscale_expired", "This machine's sign-in to Tailscale ran out. Sign in again: sudo tailscale up --force-reauth. Tagged machines, and those with key expiry off, never have to"
	case errors.As(err, &p) && p.Code == "login":
		return "tailscale_off", "Tailscale on this machine is signed in to no tailnet. Sign in to the server's: sudo tailscale up"
	case errors.As(err, &p) && p.Code == "stopped" && runs:
		return "tailscale_off", p.Error()
	case errors.As(err, &p) && slices.Contains([]string{"stopped", "approval", "starting"}, p.Code):
		return map[string]string{"stopped": "tailscale_dead", "approval": "tailscale_approval", "starting": "tailscale_starting"}[p.Code], p.Error()
	case err != nil:
		return "", ""
	}
	own := addresses()
	if st.Self != nil && !st.TUN && !slices.ContainsFunc(st.Self.TailscaleIPs, func(a string) bool { return slices.Contains(own, a) }) {
		fix := needsTun
		if hasTun() {
			fix = "take --tun=userspace-networking out of /etc/default/tailscaled, then: sudo systemctl restart tailscaled"
		}
		return "tailscale_userspace", "Tailscale runs on this machine without a network device (userspace mode), so other programs cannot use it: " + fix
	}
	seen, theirs := false, ""
	for _, a := range servers {
		h, _, _ := net.SplitHostPort(strings.ToLower(a))
		for _, x := range st.Peer {
			seen = seen || strings.EqualFold(strings.TrimSuffix(x.DNSName, "."), h) || slices.Contains(x.TailscaleIPs, h)
		}
		if _, err := netip.ParseAddr(h); err != nil {
			_, theirs, _ = strings.Cut(h, ".")
		}
	}
	if mine := st.Suffix(); !seen && theirs != "" && mine != "" && mine != theirs {
		return "tailscale_other", fmt.Sprintf("This machine is on the tailnet %s, and the server on %s. Sign this machine in to the server's (sudo tailscale login), or share the server with this one in Tailscale", mine, theirs)
	}
	return "tailscale_rules", rules
}

// unanswered puts kind and words in place of an error that only says that nothing answered.
func unanswered(err error, kind, words string) error {
	var why *link.DialError
	if kind == "" || !errors.As(err, &why) || !slices.Contains([]string{"timeout", "dns", "route", "other"}, why.Kind) {
		return err
	}
	return &link.DialError{Addr: why.Addr, Kind: kind, Err: errors.New(words)}
}

// tailnetSays does so for a machine that is a node, which only knows from the address
// that it is one of a tailnet.
func tailnetSays(ctx context.Context, cfg *config.Resolver, servers []string, err error) error {
	var why *link.DialError
	if !errors.As(err, &why) {
		return err
	}
	if host, _, _ := net.SplitHostPort(why.Addr); !link.Tailnet(host) {
		return err
	}
	kind, words := ownTailscale(ctx, cfg, servers)
	return unanswered(err, kind, words)
}
