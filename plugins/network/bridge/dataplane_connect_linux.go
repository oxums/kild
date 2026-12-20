//go:build linux

package bridge

import (
	"context"
	"os/exec"
	"strconv"
	"strings"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// ensureConnect brings up a network's tunnel interface idempotently and
// leaves exactly the wanted peers on it.
func (l *linux) ensureConnect(ctx context.Context, s connectSpec) error {
	if _, err := exec.LookPath("wg"); err != nil {
		return errNoWG
	}
	if !l.linkExists(ctx, s.Dev) {
		if _, err := l.run(ctx, "", "ip", "link", "add", "dev", s.Dev, "type", "wireguard"); err != nil {
			return err
		}
	}
	// Keys go through stdin so they never show in the process list.
	if _, err := l.run(ctx, s.PrivateKey+"\n", "wg", "set", s.Dev, "private-key", "/dev/stdin", "listen-port", strconv.Itoa(int(s.ListenPort))); err != nil {
		return err
	}
	for _, step := range [][]string{
		{"address", "replace", s.Address.String(), "dev", s.Dev},
		{"link", "set", "dev", s.Dev, "mtu", strconv.Itoa(s.MTU), "up"},
	} {
		if _, err := l.run(ctx, "", "ip", step...); err != nil {
			return err
		}
	}
	out, err := l.run(ctx, "", "wg", "show", s.Dev, "peers")
	if err != nil {
		return err
	}
	want := map[string]bool{}
	for _, p := range s.Peers {
		want[p.PublicKey] = true
	}
	for _, k := range strings.Fields(out) {
		if !want[k] {
			if _, err := l.run(ctx, "", "wg", "set", s.Dev, "peer", k, "remove"); err != nil {
				return err
			}
		}
	}
	for _, p := range s.Peers {
		if _, err := l.run(ctx, "", "wg", "set", s.Dev, "peer", p.PublicKey, "allowed-ips", p.Address); err != nil {
			return err
		}
	}
	return nil
}

func (l *linux) connectStatus(ctx context.Context, dev string) ([]*networkv1.ConnectPeerStatus, error) {
	if _, err := exec.LookPath("wg"); err != nil {
		return nil, errNoWG
	}
	out, err := l.run(ctx, "", "wg", "show", dev, "dump")
	if err != nil {
		return nil, err
	}
	return parseWGDump(out), nil
}
