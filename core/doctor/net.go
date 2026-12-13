package doctor

import (
	"context"
	"os/exec"
	"os/user"
	"strings"
	"time"
)

// Checks for the network components (net/bridge, n/caddy), from docs/06
// "As built in P1" (the net agent's requirements).

func runCommand(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	return string(b), err
}

func (p *Probe) netChecks(h Host) []Check {
	var out []Check
	add := func(c Check) { c.Group = GroupHost; out = append(out, c) }

	var missing []string
	for _, t := range []struct{ bin, pkg string }{{"ip", "iproute2"}, {"nft", "nftables"}} {
		if p.LookPath == nil {
			break
		}
		if _, err := p.LookPath(t.bin); err != nil {
			missing = append(missing, t.pkg)
		}
	}
	if len(missing) > 0 {
		add(Check{ID: "host.net.tools", Title: "Network tools", Status: Fail, Value: "missing " + strings.Join(missing, ", "),
			Detail:  "The bridge network component creates bridges with ip and isolates services with nftables.",
			Fix:     "Install them. The command is for Debian and Ubuntu; on Fedora or RHEL use sudo dnf install -y iproute nftables.",
			Command: "sudo apt-get install -y " + strings.Join(missing, " ")})
	} else if p.LookPath != nil {
		add(Check{ID: "host.net.tools", Title: "Network tools", Status: OK, Value: "ip, nft"})
	}

	switch p.read("proc/sys/net/ipv4/ip_forward") {
	case "1":
		add(Check{ID: "host.net.ip_forward", Title: "IP forwarding", Status: OK, Value: "on"})
	case "0":
		add(Check{ID: "host.net.ip_forward", Title: "IP forwarding", Status: Warn, Value: "off",
			Detail:  "Services need it to reach the internet. The bridge component turns it on at start when its manageSysctls setting is on (the default), but it is lost on reboot until then.",
			Fix:     "Turn it on now and on every boot.",
			Command: "echo net.ipv4.ip_forward=1 | sudo tee /etc/sysctl.d/90-kild.conf && sudo sysctl --system"})
	}

	switch p.read("proc/sys/net/bridge/bridge-nf-call-iptables") {
	case "1":
		add(Check{ID: "host.net.br_netfilter", Title: "Bridge netfilter", Status: OK, Value: "on", Detail: "Per-wire traffic counters work."})
	default:
		add(Check{ID: "host.net.br_netfilter", Title: "Bridge netfilter", Status: Warn, Value: "off",
			Detail:  "Without br_netfilter, traffic between services on one bridge isn't counted, so wires show no traffic (net/bridge reports traffic_counters=false).",
			Fix:     "Load br_netfilter now and on every boot, and turn on bridge-nf-call-iptables.",
			Command: "sudo modprobe br_netfilter && sudo sysctl -w net.bridge.bridge-nf-call-iptables=1 && echo br_netfilter | sudo tee /etc/modules-load.d/kild.conf"})
	}

	// Rootless BuildKit maps the build's users into the server user's subordinate ID range.
	if p.User != "" && p.User != "root" {
		has := func(f string) bool {
			for line := range strings.SplitSeq(p.read(f), "\n") {
				if strings.HasPrefix(line, p.User+":") {
					return true
				}
			}
			return false
		}
		if has("etc/subuid") && has("etc/subgid") {
			add(Check{ID: "host.subid", Title: "Subordinate IDs", Status: OK, Value: p.User, Detail: "Rootless BuildKit can map build users."})
		} else {
			add(Check{ID: "host.subid", Title: "Subordinate IDs", Status: Fail, Value: "none for " + p.User,
				Detail:  "Builds run in rootless BuildKit, which needs a subordinate UID and GID range for " + p.User + " in /etc/subuid and /etc/subgid. Without it every build fails.",
				Fix:     "Add a range no other user has (check /etc/subuid first), then restart Kild. The installer adds one for you.",
				Command: "sudo usermod --add-subuids 100000-165535 --add-subgids 100000-165535 " + shellQuote(p.User)})
		}
	}

	// IPv6 forwarding changes how the host treats router advertisements: never set automatically.
	if p.read("proc/sys/net/ipv6/conf/all/forwarding") == "1" {
		add(Check{ID: "host.net.ipv6_forward", Title: "IPv6 egress", Status: OK, Value: "on"})
	} else if p.exists("proc/sys/net/ipv6/conf/all/forwarding") {
		add(Check{ID: "host.net.ipv6_forward", Title: "IPv6 egress", Status: Skip, Value: "off (by choice)",
			Detail:  "Services reach the internet over IPv4 only. Kild never turns IPv6 forwarding on by itself: with forwarding on, a host that gets its own IPv6 address by SLAAC ignores router advertisements and can lose its IPv6 default route, unless its uplink sets accept_ra=2.",
			Fix:     "Only if you want IPv6 egress: turn on forwarding and keep accepting router advertisements on the uplink. Replace eth0 in the command with your uplink.",
			Command: "printf 'net.ipv6.conf.all.forwarding=1\\nnet.ipv6.conf.eth0.accept_ra=2\\n' | sudo tee /etc/sysctl.d/91-kild-ipv6.conf && sudo sysctl --system"})
	}

	// Docker sets the iptables FORWARD policy to DROP; a drop in another base chain beats Kild's accept.
	if h.Docker && p.Command != nil {
		if s, err := p.Command(context.Background(), "iptables", "-S", "FORWARD"); err == nil && strings.Contains(s, "-P FORWARD DROP") {
			if _, err := p.Command(context.Background(), "iptables", "-C", "DOCKER-USER", "-i", "kild-b+", "-j", "ACCEPT"); err == nil {
				add(Check{ID: "host.net.docker_forward", Title: "Docker firewall", Status: OK, Value: "Kild bridges allowed",
					Detail: "Docker's FORWARD policy is DROP, and DOCKER-USER accepts Kild's bridges."})
			} else {
				add(Check{ID: "host.net.docker_forward", Title: "Docker firewall", Status: Warn, Value: "FORWARD policy DROP",
					Detail:  "Docker set the iptables FORWARD policy to DROP, which also drops your services' outbound traffic through Kild's bridges.",
					Fix:     "Let Kild's bridges through Docker's DOCKER-USER chain (kild- is the bridge component's default namePrefix). Rerun the installer with --docker-forward to keep the rules across Docker restarts.",
					Command: "sudo iptables -I DOCKER-USER -i kild-b+ -j ACCEPT && sudo iptables -I DOCKER-USER -o kild-b+ -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT"})
			}
		}
	}
	return out
}

func currentUser() string {
	u, err := user.Current()
	if err != nil {
		return ""
	}
	return u.Username
}
