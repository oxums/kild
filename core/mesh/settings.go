package mesh

import (
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

const group = "Network between nodes"

// leastMTU is what IPv6 needs.
const leastMTU = 1280

var (
	setEnabled = config.NewBool("mesh.enabled", true, config.GroupOf(group),
		config.Desc("Network between nodes", "One private, encrypted network over all machines, so services of an environment reach each other wherever they run. It starts with the second machine; a server alone has none. Off: every machine is on its own again."))
	setListenPort = config.NewInt("mesh.listen_port", 51871, config.GroupOf(group), config.IsAdvanced(), config.Range(1, 65535),
		config.Desc("Port between nodes", "UDP port machines reach each other on. A machine where it is taken uses the next free one and says so. If a firewall stands between your machines, open it there."))
	setMTU = config.NewInt("mesh.mtu", 1420, config.GroupOf(group), config.IsAdvanced(), config.Range(leastMTU, 9000), config.UnitOf("bytes"),
		config.Desc("Packet size between nodes", "The most a packet between machines carries. Lowered by itself on a machine whose own network is narrower."))
	setKeepalive = config.NewDuration("mesh.keepalive", 25*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(1000, 120_000),
		config.Desc("Keepalive", "How often a machine sends each other one a small packet. It keeps routers and firewalls in between open, and is how a dead path is noticed."))
	setDeadAfter = config.NewDuration("mesh.handshake.dead_after", 180*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(10_000, 3_600_000),
		config.Desc("Path is dead after", "Silence after which two machines stop using their direct path and talk through the server, and after which names stop answering with a machine nobody hears. Keep it well above the keepalive."))
	setRelay = config.NewEnum("mesh.relay", "auto", []string{"auto", "never", "always"}, config.GroupOf(group),
		config.Desc("Relay through the server", "Machines that cannot reach each other directly talk through the server. auto: only those. never: direct or not at all. always: everything goes through the server, which sees that traffic unencrypted."))
	setNamesTTL = config.NewDuration("mesh.names.ttl", 5*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(1000, 300_000),
		config.Desc("Keep names for", "How long a program may remember the address behind a name when a replica runs on another machine."))
	setPool = config.NewString("network.ipv4_pool", "10.89.0.0/16", config.GroupOf(group), config.CheckedBy(func(s string) error { _, err := parsePools(s); return err }),
		config.Desc("Address ranges", "Where every environment gets a range of 254 addresses on each machine it runs on, once there are several machines. Several ranges are separated by commas; new environments use the first with room. They must not be in use in your own networks. Environments keep the range they have until Renumber."))
	setIPv6 = config.NewBool("network.ipv6", false, config.GroupOf(group),
		config.Desc("IPv6 between containers", "Also give containers an IPv6 address out of a range that is this installation's alone, once there are several machines, from their next deployment on. Names then answer with it too, so a program that listens on IPv4 only (0.0.0.0) may be missed by clients that try one address and give up. Turned off again, environments that have IPv6 keep it."))
	SetRegistry = config.NewBool("registry.mesh", true, config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Images for other nodes", "Let machines that joined pull the images Kild built from its own registry, through the network between nodes. Each has its own login and gets only the images of what runs on it. Requests and connections for what only this server reaches, a sleeping service above all, come through the same port, so without it a visitor of another server wakes nothing."))

	setInterval = config.NewDuration("mesh.check.interval", 5*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(200, 600_000),
		config.Desc("Look at paths every", "How often machines measure each other and the server reads what they found."))
	setRefresh = config.NewDuration("mesh.refresh.interval", 30*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(1000, 3_600_000),
		config.Desc("Compare what runs where every", "How often the server compares its list of containers and ranges with what every machine has."))
	setCleanup = config.NewDuration("mesh.cleanup.interval", 10*time.Minute, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(10_000, 7*24*3_600_000),
		config.Desc("Free unused ranges every", "How often the empty networks of deleted environments are removed, so their address ranges can be used again."))
	setEndpointTry = config.NewDuration("mesh.endpoint.try", 5*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(1000, 120_000),
		config.Desc("Try an address for", "How long a machine tries one address of another before the next: its local ones, its public one, and the one the server sees."))
	setCarryAfter = config.NewDuration("mesh.carry.after", 10*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(2000, 600_000),
		config.Desc("Go without UDP after", "Silence on UDP after which the packets between the server and a machine go over that machine's own connection to the server instead (mesh.carry.enabled)."))
	setCarryRetry = config.NewDuration("mesh.carry.retry", 30*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(5000, 3_600_000),
		config.Desc("Look for UDP again after", "How soon UDP is tried again between the server and a machine whose packets go over its connection. Twice as long after every try that fails, up to mesh.carry.retry_max."))
	setCarryRetryMax = config.NewDuration("mesh.carry.retry_max", 10*time.Minute, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(5000, 24*3_600_000),
		config.Desc("Look for UDP at least every", "The longest time between two tries. While one address is tried, for less than a second, no packets pass between the two."))
	setGrace = config.NewDuration("mesh.start.grace", 30*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(1000, 600_000),
		config.Desc("Starting for", "How long a new path is shown as starting before it is called relayed or down."))
	setPush = config.NewDuration("mesh.push.timeout", 3*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(100, 60_000),
		config.Desc("Wait for other machines", "How long a start waits for the other machines to learn a new range. A slower one learns it a moment later."))
	setAnswer = config.NewDuration("mesh.answer.timeout", 5*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(100, 60_000),
		config.Desc("Wait for an answer", "How long the server waits when it asks a machine or tells it something. One that takes longer is served on the side for a while, so it holds up nobody else."))
	setTest = config.NewDuration("mesh.test.timeout", 15*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(1000, 120_000),
		config.Desc("Test a path for", "How long Test path goes on trying every address of both machines."))
	setListMax = config.NewInt("mesh.list.max_paths", 100, config.GroupOf(group), config.IsAdvanced(), config.Range(1, 100_000),
		config.Desc("Paths listed", "With more paths than this, only those that are not direct are listed, or those of one machine."))
)

// SetPictureMax is read by the Nodes page.
var SetPictureMax = config.NewInt("ui.nodes.mesh.picture_max", 5, config.ClientVisible(), config.In(config.ScopeUser), config.IsAdvanced(), config.Range(2, 8),
	config.Desc("Machines in the picture", "Up to this many machines are drawn with their lines on the Nodes page. With more, the page sums them up and lists what needs a look."))

// parsePools reads network.ipv4_pool.
func parsePools(s string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for part := range strings.SplitSeq(s, ",") {
		part = strings.TrimSpace(part)
		p, err := netip.ParsePrefix(part)
		if err != nil || !p.Addr().Is4() || p.Bits() < 8 || p.Bits() > 23 || p != p.Masked() {
			return nil, fmt.Errorf("%q is not an IPv4 range of /8 to /23, like 10.89.0.0/16", part)
		}
		if !p.Addr().IsPrivate() && !netip.MustParsePrefix("100.64.0.0/10").Contains(p.Addr()) {
			return nil, fmt.Errorf("%s is not a private range, so containers could no longer reach the machines on the internet that own it. Use one inside 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16 or 100.64.0.0/10", p)
		}
		for _, q := range out {
			if q.Overlaps(p) {
				return nil, fmt.Errorf("%s and %s overlap: name each range once", q, p)
			}
		}
		out = append(out, p)
	}
	return out, nil
}
