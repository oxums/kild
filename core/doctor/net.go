package doctor

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/initsys"
)

// Checks for the network components (net/bridge, n/caddy), from docs/06
// "As built in P1" (the net agent's requirements).

func runCommand(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	return string(b), err
}

// coversProc is whether a service covers parts of /proc in the end: a drop-in of
// the admin may say no to what the unit says. Nobody to ask: as the unit says.
func (p *Probe) coversProc(name string) bool {
	if p.Command == nil {
		return true
	}
	out, err := p.Command(context.Background(), "systemctl", "show", name+".service", "--no-pager", "-p", "ProtectKernelTunables", "-p", "ProtectKernelLogs", "--value")
	return err != nil || strings.Contains(out, "yes")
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
			Command: "sudo apt-get install -y " + strings.Join(missing, " "), Offer: p.aptOffer()})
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
			Command: "echo net.ipv4.ip_forward=1 | sudo tee /etc/sysctl.d/90-kild.conf && sudo sysctl --system", Offer: OfferYes})
	}

	switch p.read("proc/sys/net/bridge/bridge-nf-call-iptables") {
	case "1":
		add(Check{ID: "host.net.br_netfilter", Title: "Bridge netfilter", Status: OK, Value: "on", Detail: "Per-wire traffic counters work."})
	default:
		add(Check{ID: "host.net.br_netfilter", Title: "Bridge netfilter", Status: Warn, Value: "off",
			Detail:  "Without br_netfilter, traffic between services on one bridge isn't counted, so wires show no traffic (net/bridge reports traffic_counters=false).",
			Fix:     "Load br_netfilter now and on every boot, and turn on bridge-nf-call-iptables.",
			Command: "sudo modprobe br_netfilter && sudo sysctl -w net.bridge.bridge-nf-call-iptables=1 && echo br_netfilter | sudo tee /etc/modules-load.d/kild.conf", Offer: OfferYes})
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

	// An older installer's service, with which no build step starts (D415). An update takes the lines out.
	units, _ := fs.Glob(p.FS, "etc/kild/instances/*.json")
	for _, m := range units {
		name := strings.TrimSuffix(path.Base(m), ".json")
		file := "etc/systemd/system/" + name + ".service"
		if _, had := initsys.UncoverProc(p.read(file)); !had || !p.coversProc(name) {
			continue
		}
		add(Check{ID: "host.service_proc", Title: "Build steps", Status: Fail, Value: "cannot run commands",
			Detail:  "An older installer made the service " + name + " cover parts of /proc, and then the kernel gives a build step no /proc of its own. Every build on this server that runs a command (RUN) fails with error mounting \"proc\". What those lines protect belongs to root, and Kild's server is not root.",
			Fix:     "Take the two lines out and restart Kild: your services keep running. The next update of Kild does it too.",
			Command: initsys.UncoverProcCommand("/"+file, name)})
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
			from := []string{"kild-b+"}
			if p.exists("sys/class/net/kild-m0") { // the network between nodes is up (D353)
				from = append(from, "kild-m+")
			}
			if !slices.ContainsFunc(from, func(dev string) bool {
				_, err := p.Command(context.Background(), "iptables", "-C", "DOCKER-USER", "-i", dev, "-j", "ACCEPT")
				return err != nil
			}) {
				add(Check{ID: "host.net.docker_forward", Title: "Docker firewall", Status: OK, Value: "Kild bridges allowed",
					Detail: "Docker's FORWARD policy is DROP, and DOCKER-USER accepts Kild's bridges."})
			} else {
				add(Check{ID: "host.net.docker_forward", Title: "Docker firewall", Status: Warn, Value: "FORWARD policy DROP",
					Detail:  "Docker set the iptables FORWARD policy to DROP, which also drops your services' outbound traffic through Kild's bridges, and what comes from your other machines.",
					Fix:     "Let Kild's bridges through Docker's DOCKER-USER chain (kild- is the bridge component's default namePrefix). Rerun the installer with --docker-forward to keep the rules across Docker restarts.",
					Command: DockerForward})
			}
		}
	}
	return out
}

// DockerForward lets Kild's bridges and the network between nodes through Docker's firewall.
const DockerForward = "sudo iptables -I DOCKER-USER -i kild-b+ -j ACCEPT && sudo iptables -I DOCKER-USER -o kild-b+ -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT && sudo iptables -I DOCKER-USER -i kild-m+ -j ACCEPT"

func currentUser() string {
	u, err := user.Current()
	if err != nil {
		return ""
	}
	return u.Username
}

// WSL 2 in NAT mode (its default) forwards Windows' localhost to the distro
// for TCP only (wslrelay mirrors listening TCP sockets; UDP is not relayed):
// UDP ports can't be reached from Windows at localhost. Mirrored mode
// (networkingMode=mirrored, Windows 11 22H2 and WSL 2.0.0 or later) shares
// Windows' addresses, UDP included. Microsoft Learn, "Accessing network
// applications with WSL" and "Advanced settings configuration in WSL".

// WSLFix is how to switch WSL to mirrored networking, for messages.
const WSLFix = "On Windows, add networkingMode=mirrored under [wsl2] in %UserProfile%\\.wslconfig, then run `wsl --shutdown` in PowerShell and open the distro again (needs Windows 11 22H2 and WSL 2.0 or later)"

// wslMode reads WSL's networking mode ("nat", "mirrored", … ; "" unknown) and the distro's first IPv4 address.
func (p *Probe) wslMode(ctx context.Context) (mode, ip string) {
	if p.Command == nil {
		return "", ""
	}
	if out, err := p.Command(ctx, "wslinfo", "--networking-mode"); err == nil {
		mode = strings.ToLower(strings.TrimSpace(out))
	}
	if out, err := p.Command(ctx, "hostname", "-I"); err == nil {
		if f := strings.Fields(out); len(f) > 0 {
			ip = f[0]
		}
	}
	return mode, ip
}

func (p *Probe) wslNet() []Check {
	mode, ip := p.wslMode(context.Background())
	c := Check{ID: "host.wsl.networking", Group: GroupHost, Title: "WSL networking", Value: mode}
	switch mode {
	case "mirrored":
		c.Status, c.Detail = OK, "Windows reaches this distro's TCP and UDP ports at localhost."
	case "nat":
		at := "the distro's address (hostname -I)"
		if ip != "" {
			at = ip
		}
		c.Status, c.Value = Warn, "NAT"
		c.Detail = "Windows reaches this distro's TCP ports at localhost, but not its UDP ports: WSL forwards only TCP. Public UDP ports (game servers, voice, WebRTC media) " +
			"answer from Windows at " + at + " instead, which changes when WSL restarts."
		c.Fix = "Switch WSL to mirrored networking. " + WSLFix + "."
	case "":
		c.Status, c.Value, c.Detail = Skip, "unknown", "wslinfo is missing (WSL older than 2.0): if Windows can't reach a UDP port at localhost, use the distro's address, or update WSL (wsl --update) and switch to mirrored networking."
	default:
		c.Status, c.Detail = OK, "Mode "+mode+"."
	}
	return []Check{c}
}

// WSLNetworking reports, on WSL, its networking mode ("nat", "mirrored", …;
// "" when unknown) and the distro's first IPv4 address. ok is false outside
// WSL. Checked once: the mode only changes with a WSL restart, which restarts Kild.
func WSLNetworking() (mode, ip string, ok bool) {
	w := wslOnce()
	return w.mode, w.ip, w.ok
}

var wslOnce = sync.OnceValue(func() (w struct {
	mode, ip string
	ok       bool
}) {
	b, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil || !strings.Contains(strings.ToLower(string(b)), "microsoft") {
		return w
	}
	w.ok = true
	w.mode, w.ip = Default().wslMode(context.Background())
	return w
})
