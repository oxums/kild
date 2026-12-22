// Package hostpath checks SetHostPaths requests (D341), the same way for
// net/bridge and net/fake.
package hostpath

import (
	"encoding/base64"
	"fmt"
	"net"
	"net/netip"
	"strconv"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// Check validates a request before anything changes. Keys never appear in an error.
func Check(r *networkv1.SetHostPathsRequest) error {
	bad := func(format string, a ...any) error {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(format, a...))
	}
	if r.Holder == "" {
		return bad("/holder: missing, so these paths could not be told apart from another component's: send the id of the component instance that uses them, like f/wasm")
	}
	seen := map[string]*networkv1.EgressPath{}
	for i, p := range r.Paths {
		wg := p.GetWireguard()
		switch {
		case p.GetId() == "":
			return bad("/paths/%d/id: an egress path needs a stable id, which names its interface: send the path as the egress component's Ensure returned it", i)
		case p.RedirectTcpPort != 0:
			return bad("/paths/%d/redirectTcpPort: path %q is an l7 path (a proxy like e/ts), which only works for workloads inside an environment network, not for a process of the node like f/wasm. Set egress.instance to a WireGuard gateway (e/gateway) for this project, or leave it empty to use this host's own address", i, p.Id)
		case wg == nil:
			return bad("/paths/%d/wireguard: path %q has no WireGuard tunnel, and a process of the node can use no other kind: set egress.instance to a WireGuard gateway (e/gateway)", i, p.Id)
		case !key(wg.PrivateKey):
			return bad("/paths/%d/wireguard/privateKey: not a WireGuard key (base64 of 32 bytes). The egress component makes and keeps this key, so its saved state is damaged: restore it from a backup, or add the egress component again and run its setup script on the VPS", i)
		case !key(wg.PeerPublicKey):
			return bad("/paths/%d/wireguard/peerPublicKey: %q is not a WireGuard key (base64 of 32 bytes): paste the key the setup script printed on the VPS into \"Gateway public key\" (Settings → Components → the e/gateway instance)", i, wg.PeerPublicKey)
		case wg.PresharedKey != "" && !key(wg.PresharedKey):
			return bad("/paths/%d/wireguard/presharedKey: not a WireGuard key (base64 of 32 bytes): make one with `wg genpsk`, or leave it empty", i)
		case !endpoint(wg.Endpoint):
			return bad("/paths/%d/wireguard/endpoint: %q is not host:port like gw.example.com:51820: fix \"Gateway address\" (Settings → Components → the e/gateway instance)", i, wg.Endpoint)
		}
		if _, err := netip.ParsePrefix(wg.Address); err != nil {
			return bad("/paths/%d/wireguard/address: %q is not an address with its prefix like 10.73.0.2/32: fix \"This side's tunnel address\" (Settings → Components → the e/gateway instance)", i, wg.Address)
		}
		if o := seen[p.Id]; o != nil && !proto.Equal(o, p) {
			return bad("/paths/%d/id: path %q is listed twice with different settings, and one id is one interface: list it once, or give the other its own id", i, p.Id)
		}
		seen[p.Id] = p
	}
	return nil
}

func key(s string) bool {
	b, err := base64.StdEncoding.DecodeString(s)
	return err == nil && len(b) == 32
}

func endpoint(s string) bool {
	host, port, err := net.SplitHostPort(s)
	n, perr := strconv.ParseUint(port, 10, 16)
	return err == nil && perr == nil && host != "" && n > 0
}
