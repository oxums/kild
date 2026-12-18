package doctor

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// Each call site decides whether kild doctor may offer to run its command (D149).
func TestOffersAreChosenPerCheck(t *testing.T) {
	files := map[string]string{
		"proc/meminfo":                 "MemTotal:  400000 kB\nMemAvailable: 100000 kB\n",
		"etc/ufw/ufw.conf":             "ENABLED=yes\n",
		"proc/net/tcp":                 "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n   0: 00000000:0050 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 4242 1\n",
		"proc/812/comm":                "nginx",
		"proc/812/fd/6":                "socket:[4242]",
		"proc/sys/net/ipv4/ip_forward": "0",
	}
	c := byID(fakeProbe(files).Run(context.Background(), Options{DataDir: "/var/lib/kild", Limits: LimitsFrom(nil)}))
	for id, want := range map[string]Offer{
		"host.memory":         OfferYes,  // a VM, no /swapfile yet
		"host.disk":           OfferYes,  // prunes unused images, shrinks the journal
		"host.cgroup":         OfferNone, // edits GRUB and needs a reboot
		"host.kvm":            OfferYes,
		"host.firewall":       OfferYes,
		"network.port.80":     OfferNo, // stops someone's nginx
		"host.net.ip_forward": OfferYes,
		"host.net.tools":      OfferNone, // no apt-get on this fake host
	} {
		if c[id].Offer != want {
			t.Errorf("%s offer = %d, want %d (%+v)", id, c[id].Offer, want, c[id])
		}
	}

	// WSL gets its swap from Windows, and an existing /swapfile is never overwritten.
	files["proc/sys/kernel/osrelease"] = "5.15.167.4-microsoft-standard-WSL2"
	if got := byID(fakeProbe(files).Run(context.Background(), Options{DataDir: "/var/lib/kild", Limits: LimitsFrom(nil)}))["host.memory"].Offer; got != OfferNone {
		t.Errorf("WSL swap offer = %d, want none", got)
	}
	delete(files, "proc/sys/kernel/osrelease")
	files["swapfile"] = ""
	if got := byID(fakeProbe(files).Run(context.Background(), Options{DataDir: "/var/lib/kild", Limits: LimitsFrom(nil)}))["host.memory"].Offer; got != OfferNone {
		t.Errorf("swap offer over an existing /swapfile = %d, want none", got)
	}

	// Never sent: a remote report's commands are for the server, not this machine.
	b, _ := json.Marshal(c["host.kvm"])
	if strings.Contains(strings.ToLower(string(b)), "offer") {
		t.Errorf("Offer leaked into JSON: %s", b)
	}
}
