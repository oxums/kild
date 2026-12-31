package deploy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/vars"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Names of public TCP and UDP ports. A name whose DNS record goes through
// Cloudflare's proxy, or into a tunnel, brings websites only: Cloudflare drops
// everything that is not HTTP before it gets here, so nobody can connect to
// name:port, however well the router and the app answer. DNS tells: such a name
// resolves to Cloudflare's own addresses. Kild looks each port's name up beside
// the route sync and says it at the port (PortProxied).

var (
	setNameCheck = config.NewDuration("net.ports.name_check", time.Minute, config.GroupOf("Networking"), config.IsAdvanced(), config.UnitOf("ms"), config.Range(0, 86_400_000),
		config.Desc("Check the names of public ports", "How often Kild looks up in DNS where the names of public TCP and UDP ports lead. A name that goes through Cloudflare's proxy or a tunnel carries websites only, "+
			"so its port says that nobody can connect by it. 0: never, for example when Cloudflare Spectrum carries your TCP ports."))
	setCloudflareRanges = config.NewString("net.ports.cloudflare_ranges", cloudflareRanges, config.GroupOf("Networking"), config.IsAdvanced(),
		config.Desc("Cloudflare's addresses", "The address ranges of Cloudflare's proxy, separated by commas or spaces: a port whose name leads there cannot be reached. The list is at https://www.cloudflare.com/ips; it rarely changes."),
		config.CheckedBy(func(v string) error { _, err := parseRanges(v); return err }))
)

// https://www.cloudflare.com/ips-v4 and ips-v6, read on 2026-12-27.
const cloudflareRanges = "173.245.48.0/20, 103.21.244.0/22, 103.22.200.0/22, 103.31.4.0/22, 141.101.64.0/18, 108.162.192.0/18, 190.93.240.0/20, 188.114.96.0/20, " +
	"197.234.240.0/22, 198.41.128.0/17, 162.158.0.0/15, 104.16.0.0/13, 104.24.0.0/14, 172.64.0.0/13, 131.0.72.0/22, " +
	"2400:cb00::/32, 2606:4700::/32, 2803:f800::/32, 2405:b500::/32, 2405:8100::/32, 2a06:98c0::/29, 2c0f:f248::/32"

func parseRanges(v string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, s := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\t' }) {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, fmt.Errorf("%q is not an address range: write it like 104.16.0.0/13 or 2606:4700::/32", s)
		}
		out = append(out, p)
	}
	return out, nil
}

// nameCheck is where the ports' names led when they were looked up last.
type nameCheck struct {
	mu     sync.Mutex
	names  map[string]portName
	asking bool // one round at a time
}

type portName struct {
	proxied bool
	leads   []netip.Addr
	asked   time.Time
}

// publicName is host when others on the internet look it up in DNS, else "".
func publicName(host string) string {
	h := CanonHost(host)
	if _, err := netip.ParseAddr(strings.Trim(h, "[]")); err == nil || !strings.Contains(h, ".") || internalSuffix(h) {
		return ""
	}
	return h
}

func l4ID(resID, kind string, publicPort int) string {
	return resID + ":" + kind + ":" + strconv.Itoa(publicPort)
}

// portHosts are the names people connect to a service's public ports by: L4 route
// id → host. have are those of its newer deployment that serves beside this one.
// Nobody connects to a closed port by its name (closed_ports.go).
func (e *Engine) portHosts(snap *Snapshot, resID, envID string, have map[string]string) map[string]string {
	out := maps.Clone(have)
	for _, dm := range specOf(snap.Resource).Config.Domains {
		if dm.Kind != "tcp" && dm.Kind != "udp" || dm.PublicPort == 0 || dm.Closed {
			continue
		}
		id := l4ID(resID, dm.Kind, dm.PublicPort)
		if out[id] != "" {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[id] = vars.TCPHost(dm.Host, config.UIDomainsTCPHost.Get(e.cfg, e.chain(snap.ProjectID, envID)), config.PublicHost(e.cfg))
	}
	return out
}

// nameRawPorts gives every exposure the names of public TCP and UDP ports, as L4
// routes with a name and no resource, port or endpoints: the exposure serves
// nothing there, and can tell who opens one in a browser that it is no website.
func nameRawPorts(tables map[string]*ingressv1.RouteSnapshot, exposures map[string]bool, meta map[string]RouteMeta) {
	names := map[string]bool{}
	for _, m := range meta {
		for _, h := range m.PortHosts {
			names[publicName(h)] = true
		}
	}
	for _, t := range tables {
		for _, r := range t.L4Routes { // the public address of a key-value store
			names[publicName(r.ServerName)] = true
		}
	}
	delete(names, "")
	for id, x := range exposures {
		if !x || tables[id] == nil {
			continue
		}
		for _, h := range slices.Sorted(maps.Keys(names)) {
			tables[id].L4Routes = append(tables[id].L4Routes, &ingressv1.L4Route{Id: "name:" + h, Protocol: "tcp", ServerName: h})
		}
	}
}

// NameProxied reports whether host led into Cloudflare's proxy when it was looked up last.
func (e *Engine) NameProxied(host string) bool {
	e.names.mu.Lock()
	defer e.names.mu.Unlock()
	return e.names.names[publicName(host)].proxied
}

// NameLeads are the addresses a public port's host led to when it was looked up
// last: itself when it is one. None while that is not known.
func (e *Engine) NameLeads(host string) []netip.Addr {
	if ip, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		return []netip.Addr{ip.Unmap()}
	}
	e.names.mu.Lock()
	defer e.names.mu.Unlock()
	return e.names.names[publicName(host)].leads
}

// IsCloudflare reports whether an address belongs to Cloudflare's proxy.
func (e *Engine) IsCloudflare(ip netip.Addr) bool {
	ranges, _ := parseRanges(setCloudflareRanges.Get(e.cfg, config.Instance))
	return slices.ContainsFunc(ranges, func(p netip.Prefix) bool { return p.Contains(ip.Unmap()) })
}

// nameRanges are the addresses to compare names with; none: the check is off.
func (e *Engine) nameRanges() []netip.Prefix {
	if setNameCheck.Get(e.cfg, config.Instance) <= 0 {
		return nil
	}
	out, _ := parseRanges(setCloudflareRanges.Get(e.cfg, config.Instance))
	return out
}

// ErrNoRecord: the name of a port has no DNS record.
var ErrNoRecord = errors.New("no DNS record")

// CheckPortName looks up now where the name of a public port leads and keeps the
// answer. checked is false for a name nobody looks up in DNS (an address, a name
// of this network only) and when net.ports.name_check is off.
func (e *Engine) CheckPortName(ctx context.Context, host string) (proxied, checked bool, err error) {
	h, ranges := publicName(host), e.nameRanges()
	if h == "" || len(ranges) == 0 {
		return false, false, nil
	}
	addrs, err := e.lookupHost(ctx, h)
	var leads []netip.Addr
	for _, a := range addrs {
		if ip, perr := netip.ParseAddr(a); perr == nil {
			leads = append(leads, ip.Unmap())
		}
	}
	proxied = err == nil && len(leads) > 0 && !slices.ContainsFunc(leads, func(ip netip.Addr) bool {
		return !slices.ContainsFunc(ranges, func(p netip.Prefix) bool { return p.Contains(ip) })
	})
	e.names.mu.Lock()
	defer e.names.mu.Unlock()
	if no := (*net.DNSError)(nil); errors.As(err, &no) && no.IsNotFound {
		err = ErrNoRecord
	} else if err != nil {
		proxied, leads = e.names.names[h].proxied, e.names.names[h].leads // DNS is out of order: what it said before stays
	}
	if e.names.names == nil {
		e.names.names = map[string]portName{}
	}
	e.names.names[h] = portName{proxied, leads, time.Now()}
	return proxied, true, err
}

// checkNames looks the names of the public ports up again when it is time to,
// beside the sync that asks: a slow DNS server holds up no route.
func (e *Engine) checkNames(infos map[string]routeInfo) {
	every, on := setNameCheck.Get(e.cfg, config.Instance), len(e.nameRanges()) > 0
	used := map[string]bool{}
	for _, in := range infos {
		if h := publicName(in.host); h != "" && on {
			used[h] = true
		}
	}
	n := &e.names
	n.mu.Lock()
	defer n.mu.Unlock()
	maps.DeleteFunc(n.names, func(h string, _ portName) bool { return !used[h] })
	maps.DeleteFunc(used, func(h string, _ bool) bool { return time.Since(n.names[h].asked) < every })
	if len(used) == 0 || n.asking || e.ctx == nil {
		return
	}
	n.asking = true
	e.wg.Go(func() {
		ctx, cancel := context.WithTimeout(e.ctx, every)
		defer cancel()
		changed := false
		for h := range used {
			was := e.NameProxied(h)
			now, _, _ := e.CheckPortName(ctx, h)
			changed = changed || now != was
		}
		n.mu.Lock()
		n.asking = false
		n.mu.Unlock()
		if changed {
			e.routes.request()
		}
	})
}

// sayProxied says that nobody can connect by the port's name, whatever answers behind it.
// dashboard: the name is the one Kild itself is opened at, which has to stay as it is.
func (p *RoutePort) sayProxied(dashboard bool) {
	more := ""
	if p.State != PortListening {
		more = " Besides that: " + p.Message
	}
	fix := "point the name straight at " + cmp.Or(p.ViaName, "this server") + ": a DNS record that is \"DNS only\" (grey cloud) with its IP address, and the port open to the internet."
	if dashboard {
		fix = "give ports a name of their own: a DNS record that is \"DNS only\" (grey cloud) with this server's IP address, then kild config set ui.forms.domains.tcp_host <name>."
	}
	if p.Kind == "tcp" {
		fix = "make an HTTP address for this port (people connect with Kild TCP), or " + fix
	}
	p.NameShared, p.AppState, p.AppMessage = dashboard, p.State, p.Message
	p.State = PortProxied
	p.Message = fmt.Sprintf("Nobody can connect to %s:%d: the name leads to Cloudflare, which carries websites only. %s%s", p.host, p.Port, upperFirst(fix), more)
}
