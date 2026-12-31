package nodes

import (
	"cmp"
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/store"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
	"github.com/lu2000luk/kild/gen/kild/node/v1/nodev1connect"
)

// A machine connects over TCP, which is faster, or over HTTP, which needs no open
// port. Somebody picks one for it, and it keeps that (D426): where TCP does not get
// through, the machine says so and waits, instead of being slow without a word.

// Way is one of them, as this Kild can offer it now.
type Way struct {
	Via     string   `json:"via" enum:"tcp,http,tailscale"`
	Servers []string `json:"servers" nullable:"false" doc:"What machines dial, in order. Empty: this way cannot be used yet."`
	Problem string   `json:"problem,omitempty" doc:"What is in the way, and the fix. With servers it is a warning."`
	Asks    bool     `json:"asks" doc:"It takes an address of this server that other machines reach directly, and Kild knows none: name one (server)."`
}

// OwnAddress is an address of this server's own machine.
type OwnAddress struct {
	Address string `json:"address"`
	Kind    string `json:"kind" enum:"lan,tailscale,public" doc:"lan: machines in the same network reach it."`
}

// Blocked is what a machine says that uses TCP, or Tailscale, and does not get through.
type Blocked struct {
	Via      string    `json:"via" enum:"tcp,tailscale" doc:"What does not get through."`
	Hostname string    `json:"hostname,omitempty" doc:"What the machine calls itself."`
	Reason   string    `json:"reason" doc:"What is in the way."`
	Command  string    `json:"command,omitempty" doc:"Run on the server, it probably opens the way."`
	Rule     string    `json:"rule,omitempty" doc:"Added to the grants in the tailnet's access controls, it probably opens the way."`
	At       time.Time `json:"at" doc:"When the machine last said so."`
	Waits    bool      `json:"waits" doc:"The machine keeps trying, and goes on by itself once TCP works or somebody picks HTTP."`
	Switches bool      `json:"switches" doc:"Somebody picked another way or address for it: it takes that the next time it asks."`
}

// wish is what somebody wants of a node that is not connected. It takes it with its
// next report, or is told once it is back (honour).
type wish struct {
	via   string
	addrs []string
	named bool // addrs is an address somebody named
	given bool // a report was answered with it
}

// addresses are where other machines reach this server one way: what an admin set,
// else what this Kild knows of itself.
func (s *Service) addresses(ctx context.Context, via string) []string {
	if via == link.ViaHTTP {
		set := link.Only(via, link.Addresses(link.SetAdvertise.Get(s.cfg, config.Instance), s.port()))
		if web := s.web(ctx); len(set) == 0 && web != "" {
			set = []string{web}
		}
		if !link.SetHTTPS.Get(s.cfg, config.Instance) {
			set = nil
		}
		return set
	}
	if via == link.ViaTailscale {
		return s.tailnetServers()
	}
	set, guess := s.straight(ctx)
	if guess || link.SetListen.Get(s.cfg, config.Instance) == link.ListenOff {
		return nil
	}
	if s.tailnetOnly() {
		set = slices.DeleteFunc(slices.Clone(set), func(a string) bool { return !s.onlyThere(a) })
	}
	return set
}

// onlyThere: an address leads to this server's tailnet, where the port is open when it is
// open nowhere else.
func (s *Service) onlyThere(addr string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ip, err := netip.ParseAddr(hostOf(addr))
	return err == nil && slices.Contains(s.tailnet.ips, ip.Unmap()) || s.tailnet.name != "" && strings.EqualFold(hostOf(addr), s.tailnet.name)
}

// straight are the addresses that lead straight to this server: what an admin set,
// else where this Kild was opened. guess: that is the name of the dashboard's
// https:// address. Kild serves no HTTPS itself, so a tunnel or a proxy answers
// there, on this machine or on any other, and no command uses the name by itself.
// One that is known to lead to a tunnel is left out altogether, also when it was set.
func (s *Service) straight(ctx context.Context) (set []string, guess bool) {
	set = link.Only(link.ViaTCP, link.Addresses(link.SetAdvertise.Get(s.cfg, config.Instance), s.port()))
	host := s.o.Host(ctx)
	if len(set) == 0 && !itself(host) { // opened on the server itself, it has no address for others
		set = link.Addresses(host, s.port())
		web, err := url.Parse(s.web(ctx))
		guess = err == nil && strings.EqualFold(web.Hostname(), host)
	}
	if s.o.Proxied(ctx) {
		set = slices.DeleteFunc(set, func(a string) bool { return strings.EqualFold(hostOf(a), host) })
	}
	return set, guess
}

// Hosts are the same without ports, for what does not come in at the node port:
// the network between machines tries UDP there, whichever way nodes connect. A
// guess costs nothing there.
func (s *Service) Hosts(ctx context.Context) []string {
	out := []string{}
	set, _ := s.straight(ctx)
	for _, a := range set {
		out = append(out, hostOf(a))
	}
	return out
}

func hostOf(addr string) string { h, _, _ := net.SplitHostPort(addr); return h }
func portOf(addr string) string { _, p, _ := net.SplitHostPort(addr); return p }

// elsewhere: one of these addresses means this server on other machines too.
func elsewhere(addrs []string) bool {
	return slices.ContainsFunc(addrs, func(a string) bool { return !itself(hostOf(a)) })
}

// itself: every machine calls itself that.
func itself(host string) bool {
	ip, err := netip.ParseAddr(host)
	return host == "localhost" || strings.HasSuffix(host, ".localhost") || err == nil && (ip.IsLoopback() || ip.IsUnspecified())
}

// web is the dashboard's address as nodes can use it, "" when they cannot.
func (s *Service) web(ctx context.Context) string {
	if web := link.Only(link.ViaHTTP, link.Addresses(s.o.Public(ctx), s.port())); len(web) > 0 {
		return web[0]
	}
	return ""
}

// way is how machines would connect that way. given is an address somebody named
// for TCP, "" for none.
func (s *Service) way(ctx context.Context, via, given string) Way {
	w := Way{Via: via, Servers: append([]string{}, s.addresses(ctx, via)...)}
	if given != "" {
		w.Servers = link.Only(via, append([]string{given}, w.Servers...))
	}
	off := s.off(via)
	if via == link.ViaTCP && len(w.Servers) > 0 && s.tailnetOnly() {
		off = "" // an address on the tailnet, which somebody named
	}
	if off == "" && via == link.ViaTailscale {
		s.mu.Lock()
		off = s.tailnetShut()
		s.mu.Unlock()
	}
	switch {
	case off != "":
		w.Servers, w.Problem = []string{}, off
	case via == link.ViaTailscale && len(w.Servers) == 0:
		w.Problem = "This server has not heard from its Tailscale yet. Try again in a few seconds"
	case via == link.ViaTailscale:
		s.mu.Lock()
		if s.tailnet.state == stateUp && !s.tailnet.known {
			w.Problem = nobodyKnows + ". If it is not Tailscale but, say, a Headscale, sign the machine in there first: sudo tailscale up --login-server <its address>"
		}
		s.mu.Unlock()
	case via == link.ViaHTTP && len(w.Servers) == 0:
		w.Problem = "HTTP uses the https:// address the dashboard opens with, and this Kild does not know it. Set it: kild config set server.public_url https://<name>"
	case via == link.ViaHTTP:
		w.Problem = s.standsInFront(w.Servers[0])
	case !elsewhere(w.Servers): // an admin may have set one all the same
		w.Asks, w.Problem = true, "This Kild knows no address of this server that other machines reach"
		if _, guess := s.straight(ctx); guess || s.o.Proxied(ctx) {
			w.Problem = "This Kild is reached through a tunnel or proxy, which does not carry TCP"
		}
	}
	return w
}

// off is why no machine connects that way: somebody switched it off. "" while it is on.
func (s *Service) off(via string) string {
	switch {
	case via == link.ViaHTTP && !link.SetHTTPS.Get(s.cfg, config.Instance):
		return "HTTP is switched off for nodes. Turn it on: kild config set cluster.https.enabled true"
	case via == link.ViaTCP && link.SetListen.Get(s.cfg, config.Instance) == link.ListenOff:
		return "TCP is switched off for nodes. Turn it on: kild config set cluster.listen :" + link.DefaultPort
	case via == link.ViaTCP && s.tailnetOnly():
		return "Nodes are let in over Tailscale only: pick that way (--via tailscale). Or let them in at every address: kild config set cluster.listen :" + link.DefaultPort
	case via == link.ViaTailscale && link.SetListen.Get(s.cfg, config.Instance) == link.ListenOff:
		return "The node port, which Tailscale needs too, is switched off. Turn it on: kild config set cluster.listen :" + link.DefaultPort
	}
	return ""
}

// shut is why this server takes no machine that way now, "" when it does. Callers hold mu.
func (s *Service) shut(via string) string {
	why := s.off(via)
	if why == "" && via == link.ViaTailscale {
		why = s.tailnetShut()
	}
	if why == "" && via != link.ViaHTTP {
		return s.lisErr
	}
	return why
}

// Trouble is why machines that this Kild has, or holds a command for, cannot connect
// the way they use, as far as it knows. That a new command for TCP would have to ask
// for an address is no trouble of theirs.
func (s *Service) Trouble(ctx context.Context) string {
	var out []string
	web, prefers := s.addresses(ctx, link.ViaHTTP), s.preferred(ctx)
	s.mu.Lock()
	http := s.uses(link.ViaHTTP)
	for _, via := range []string{link.ViaTCP, link.ViaTailscale} {
		why := ""
		if prefers == via && s.expected() {
			why = s.shut(via)
		}
		for _, m := range s.members { // the same for all of one way, but those that come over the tailnet by an address for TCP
			if m.rec.via() == via {
				why = cmp.Or(why, s.closed(&m.rec))
			}
		}
		if !slices.Contains(out, why) {
			out = append(out, why)
		}
	}
	if http {
		out = append(out, s.shut(link.ViaHTTP))
	}
	s.mu.Unlock()
	if http && len(web) > 0 {
		s.look(web[0], false)
		out = append(out, s.standsInFront(web[0]))
	}
	return strings.Join(slices.DeleteFunc(out, func(why string) bool { return why == "" }), ". ")
}

// ways are the ones there are, for machines that take one now. given is an address
// somebody named for TCP.
func (s *Service) ways(ctx context.Context, given string) []Way {
	out := []Way{s.offer(s.way(ctx, link.ViaTCP, given)), s.way(ctx, link.ViaHTTP, "")}
	s.mu.Lock()
	on := s.onTailnet()
	s.mu.Unlock()
	if on {
		out = append(out, s.offer(s.way(ctx, link.ViaTailscale, "")))
	}
	return out
}

// offer is a way for a machine that takes it now: only over HTTP can one while the
// port is not open.
func (s *Service) offer(w Way) Way {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w.Via != link.ViaHTTP && s.lisErr != "" {
		w.Servers, w.Asks, w.Problem = []string{}, false, s.lisErr
	}
	return w
}

// suggest names this server's own addresses.
func (s *Service) suggest() string {
	words := map[string]string{"lan": "in its network", "tailscale": "Tailscale", "public": "public"}
	var out []string
	for _, a := range s.own() {
		out = append(out, a.Address+" ("+words[a.Kind]+")")
	}
	if len(out) == 0 {
		return ", such as its IP or Tailscale address"
	}
	return ". It has " + strings.Join(out, ", ")
}

// example is one of them for a command.
func (s *Service) example() string {
	if own := s.own(); len(own) > 0 {
		return own[0].Address
	}
	return "<address>"
}

// preferred is the way a new command uses unless somebody picks another one:
// Tailscale where machines wait on the tailnet that could become nodes. HTTP where the
// dashboard opens over HTTPS, since Kild never serves that itself: a tunnel or proxy
// is in front. TCP otherwise, and where an admin set a direct address, unless the port
// is open on the tailnet alone.
func (s *Service) preferred(ctx context.Context) string {
	set := link.Only(link.ViaTCP, link.Addresses(link.SetAdvertise.Get(s.cfg, config.Instance), s.port()))
	only := s.tailnetOnly()
	if only {
		set = nil
	}
	if len(set) == 0 && len(s.way(ctx, link.ViaTailscale, "").Servers) > 0 && s.waiting() {
		return link.ViaTailscale
	}
	if len(s.addresses(ctx, link.ViaHTTP)) > 0 && (len(set) == 0 || len(s.addresses(ctx, link.ViaTCP)) == 0) {
		return link.ViaHTTP
	}
	if only {
		return link.ViaTailscale
	}
	return link.ViaTCP
}

// own are this server's addresses as suggestions for TCP: only who picks one knows
// where the other machine is. IPv6 only where there is no IPv4 of that kind.
func (s *Service) own() []OwnAddress {
	const most = 6
	only, _ := netip.ParseAddr(hostOf(link.SetListen.Get(s.cfg, config.Instance)))
	kinds := []string{"lan", "tailscale", "public"}
	s.mu.Lock()
	up, tailnet := s.tailnet.state == stateUp, s.tailnet.ips
	s.mu.Unlock()
	by := map[string][]netip.Addr{}
	for _, a := range s.o.Own() {
		ip, err := netip.ParseAddr(a)
		ip = ip.Unmap()
		if err != nil || !ip.IsGlobalUnicast() || only.IsValid() && !only.IsUnspecified() && ip != only || s.tailnetOnly() && !slices.Contains(tailnet, ip) {
			continue
		}
		kind := kinds[0]
		switch {
		case up && slices.Contains(tailnet, ip) || !up && link.Tailnet(ip.String()):
			kind = kinds[1]
		case Public(ip.String()):
			kind = kinds[2]
		}
		by[kind] = append(by[kind], ip)
	}
	out := []OwnAddress{}
	for _, kind := range kinds {
		is4 := slices.ContainsFunc(by[kind], netip.Addr.Is4)
		for _, ip := range by[kind] {
			if ip.Is4() == is4 && len(out) < most {
				out = append(out, OwnAddress{ip.String(), kind})
			}
		}
	}
	return out
}

// direct checks an address somebody named for TCP.
func (s *Service) direct(ctx context.Context, typed string) (string, error) {
	bad := func(why string) error {
		return problem(422, "invalid", "This address does not work for TCP", why+". Name one that leads straight to this server: its IP in the network both machines are in, its Tailscale address, or its public IP")
	}
	a, err := link.Address(typed, s.port())
	switch {
	case err != nil:
		return "", problem(422, "invalid", "Not an address", sentence(upper(err.Error())))
	case link.HTTPS(a):
		return "", bad(a + " is an address for web requests, which machines use over HTTP")
	case itself(hostOf(a)):
		return "", bad(hostOf(a) + " is what every machine calls itself")
	case s.tailnetOnly() && !s.onlyThere(a):
		return "", problem(409, "way_closed", "No machine can connect at this address", hostOf(a)+" is not this server's Tailscale address. "+s.off(link.ViaTCP))
	case s.o.Proxied(ctx) && strings.EqualFold(hostOf(a), s.o.Host(ctx)):
		return "", bad(hostOf(a) + " leads to the tunnel or proxy in front of this Kild, which does not pass TCP on")
	}
	return a, nil
}

func upper(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// keepAddress puts addr first in cluster.advertise: new commands use it, and nodes
// hear of it.
func (s *Service) keepAddress(ctx context.Context, addr, otherwise string) error {
	list := []string{strings.TrimSuffix(addr, ":"+s.port())}
	for _, a := range link.Addresses(link.SetAdvertise.Get(s.cfg, config.Instance), s.port()) {
		if a != addr {
			list = append(list, strings.TrimSuffix(a, ":"+s.port()))
		}
	}
	err := s.cfg.Set(config.Ref{Scope: config.ScopeInstance}, link.SetAdvertise.Key, strings.Join(list, ", "), store.Actor(ctx))
	if err != nil {
		return problem(409, "conflict", "The address could not be kept", "Kild could not write "+link.SetAdvertise.Key+": "+sentence(err.Error())+" "+otherwise)
	}
	return nil
}

// ---- TCP does not get through ----

// reasons are what a machine found at the address it dialled, in this server's own
// words.
var reasons = map[string]string{
	"refused": "%s refused the connection: it leads to another machine, or something in between does not pass the port on",
	"timeout": "%s does not answer: a firewall in between probably drops TCP port %s",
	"dns":     "that machine cannot find the address behind the name in %s",
	"route":   "that machine has no route to %s",
	"pin":     "at %s it found another server than this one",
	"tls":     "at %s it found something else than Kild's node address",
	"cut":     "%s took the connection and then ended it, as some firewalls do",
	"other":   "it cannot connect to %s",

	"tailscale_missing":   "Tailscale is not installed on that machine",
	"tailscale_off":       "Tailscale on that machine is off, or signed in to no tailnet. Run on it: sudo tailscale up",
	"tailscale_expired":   "the sign-in of that machine to Tailscale ran out. Run on it: sudo tailscale up --force-reauth",
	"tailscale_dead":      "Tailscale is installed on that machine and does not run. Run on it: sudo systemctl enable --now tailscaled",
	"tailscale_approval":  "that machine waits for approval by an admin of the tailnet",
	"tailscale_starting":  "Tailscale on that machine is still connecting",
	"tailscale_userspace": "Tailscale has no network device (/dev/net/tun) on that machine, so Kild cannot use it there",
	"tailscale_other":     "that machine is on another tailnet than this server",
	"tailscale_rules":     "%s does not answer: the tailnet's rules, or a firewall on this server, probably keep that machine from TCP port %s",
}

// blockedBy puts a machine's report into words. Nobody vouches for that machine, and
// an admin acts on what stands here. So the command opens the port this server
// listens on, whatever the machine says, and its address is repeated only with a port
// that is one of this server's, as an IP address or as a name this Kild gives out.
// named is the address somebody gave the machine, and via the way it was told to use.
func (s *Service) blockedBy(ctx context.Context, m *nodev1.ReportBlockedRequest, named, via string) *Blocked {
	b := &Blocked{Hostname: Clean(m.Hostname, 64), At: s.now().UTC(), Waits: m.Waits, Via: link.ViaTCP}
	addr, port, tailnet := "this server's address", s.port(), s.tailnetServers()
	ours := slices.Concat(link.Addresses(link.SetAdvertise.Get(s.cfg, config.Instance), port), []string{named, net.JoinHostPort(s.o.Host(ctx), port)}, tailnet)
	if a, err := link.Address(Clean(m.Address, 300), port); err == nil {
		_, noIP := netip.ParseAddr(hostOf(a))
		if slices.ContainsFunc(ours, func(o string) bool { return portOf(a) != "" && portOf(o) == portOf(a) }) &&
			(noIP == nil || slices.ContainsFunc(ours, func(o string) bool { return strings.EqualFold(hostOf(o), hostOf(a)) })) {
			addr, port = a, portOf(a)
		}
	}
	kind := m.Kind
	if via == link.ViaTailscale || slices.ContainsFunc(tailnet, func(o string) bool { return hostOf(o) == hostOf(addr) }) {
		b.Via = link.ViaTailscale
		if kind == "timeout" {
			kind = "tailscale_rules" // no firewall in between stands inside a tailnet
		}
	} else if strings.HasPrefix(kind, "tailscale_") { // that range of addresses is not only Tailscale's
		kind = "timeout"
	}
	why, ok := reasons[kind]
	if !ok {
		why = reasons["other"]
	}
	b.Reason = strings.Replace(strings.Replace(why, "%s", addr, 1), "%s", port, 1)
	switch {
	case kind == "timeout":
		b.Command = "sudo ufw allow " + s.port() + "/tcp"
	case kind == "tailscale_rules" && len(tailnet) > 0:
		b.Rule = link.TailnetRule(hostOf(tailnet[0]), s.port())
	}
	return b
}

// today puts a report right where this server knows better: while it takes no machine
// that way itself, nothing in between is to blame. Callers hold mu.
func (s *Service) today(b Blocked) *Blocked {
	if why := s.shut(b.Via); why != "" {
		b.Reason, b.Command, b.Rule = why, "", ""
	}
	return &b
}

// ReportBlocked lets a machine say, at the dashboard's address, that TCP does not
// get through. The answer tells it whether somebody picked HTTP for it.
func (h rpc) ReportBlocked(ctx context.Context, req *connect.Request[nodev1.ReportBlockedRequest]) (*connect.Response[nodev1.ReportBlockedResponse], error) {
	s, who, m, res := h.s, callerOf(ctx), req.Msg, &nodev1.ReportBlockedResponse{}
	if m.TokenId != "" {
		err := s.withToken(ctx, who, Clean(m.Hostname, 64), func(ctx context.Context) (*nodev1.Refusal, error) {
			id, d, ref, err := s.heldToken(ctx, m.TokenId, m.Secret)
			if ref == nil && err == nil {
				ref = s.over(d, false)
			}
			if ref != nil || err != nil {
				return ref, err
			}
			via := "" // its token also works for a command of another way
			if strings.HasPrefix(m.Kind, "tailscale_") {
				via = d.Via
			}
			b := s.blockedBy(ctx, m, d.Server, via)
			s.mu.Lock()
			old := s.asking[id]
			b.Switches = old != nil && old.Switches || link.SetFallback.Get(s.cfg, config.Instance)
			s.asking[id] = b
			s.mu.Unlock()
			res.UseHttp = b.Switches
			if old == nil || old.Reason != b.Reason {
				s.log.Info(link.Word(b.Via)+" does not get through to a machine that wants to join", "address", who.addr, "why", b.Reason)
				s.changed("")
			}
			return nil, nil
		})
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(res), nil
	}
	_, mem, _, ref := s.authenticate(ctx, who, dur(s.cfg, link.SetExpiredGrace))
	if ref != nil {
		return nil, refuse(ref)
	}
	s.mu.Lock()
	rec := mem.rec
	s.mu.Unlock()
	boot, b, fallback := Clean(m.BootId, 64), s.blockedBy(ctx, m, rec.Direct, rec.via()), link.SetFallback.Get(s.cfg, config.Instance)
	s.mu.Lock()
	if slices.Contains(mem.rec.Refused, boot) { // a copy of its disk
		name := mem.rec.Name
		s.mu.Unlock()
		return nil, refuse(s.duplicate(name, ""))
	}
	if s.connected(mem) { // it came back this moment, or this is a copy that has not been noticed yet
		s.mu.Unlock()
		return connect.NewResponse(res), nil
	}
	old, name, https := mem.blocked, mem.rec.Name, mem.rec.HTTPS
	mem.blocked = b
	if m.Kind == "cut" {
		mem.breaks = b
	}
	failed := mem.wish != nil && mem.wish.given && mem.wish.via != link.ViaHTTP
	if failed { // it has that address by now, and does not get through there either
		mem.wish = nil
	}
	alone := fallback && mem.wish == nil
	if alone {
		mem.wish = &wish{via: link.ViaHTTP}
	}
	if w := mem.wish; w != nil {
		w.given = true
		res.UseHttp, res.ServerAddresses = w.via == link.ViaHTTP, w.addrs
	}
	s.mu.Unlock()
	res.ServerAddresses = append(slices.Clone(res.ServerAddresses), s.told(&rec, true)...)
	if https { // it does use TCP, whatever was saved: the port has to be open for it
		if err := s.update(ctx, mem.id, func(r *record) error { r.HTTPS = false; return nil }); err != nil {
			s.log.Error("saving how a node connects", "node", mem.id, "err", err)
		}
	}
	if alone {
		s.audit(context.WithoutCancel(ctx), "node.via", mem.id, name, map[string]string{"via": link.ViaHTTP, "why": "cluster.https.fallback"})
	}
	if old == nil || old.Reason != b.Reason || alone || failed {
		s.log.Info(link.Word(b.Via)+" does not get through to a node", "node", mem.id, "why", b.Reason)
		s.changed(mem.id)
	}
	return connect.NewResponse(res), nil
}

// fresh: a node said so lately. Callers hold mu.
func (s *Service) fresh(b *Blocked) bool {
	return b != nil && s.now().Sub(b.At) <= 3*max(dur(s.cfg, link.SetAsk), dur(s.cfg, link.SetMaxBackoff))
}

// blockedNow is what a node that is away last said about TCP, nil when that is old.
// One whose connection keeps breaking off is never away for long: breaksNow has that.
// Callers hold mu.
func (s *Service) blockedNow(m *member) *Blocked {
	if !s.fresh(m.blocked) || s.connected(m) || m.blocked == m.breaks && !m.rec.ConnectedAt.IsZero() && !s.away(m) {
		return nil
	}
	b := s.today(*m.blocked)
	b.Switches = m.wish != nil
	return b
}

// breaksNow warns about a node that TCP lets through and then cuts off, again and
// again. "" for every other. Callers hold mu.
func (s *Service) breaksNow(m *member) string {
	if !s.fresh(m.breaks) || s.blockedNow(m) != nil {
		return ""
	}
	return "Its connection over " + link.Word(m.breaks.Via) + " breaks off again and again: " + m.breaks.Reason + ". If that goes on, use HTTP instead: kild nodes set " + m.rec.Name + " --via http"
}

// blockedAt is the same for a machine that has a join command. What it said stays
// true after somebody stopped it there; that it waits does not.
func (s *Service) blockedAt(token string) *Blocked {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.asking[token] == nil {
		return nil
	}
	b := s.today(*s.asking[token])
	b.Waits = b.Waits && s.now().Sub(b.At) < 3*max(dur(s.cfg, link.SetAsk), dur(s.cfg, link.SetDialTimeout))
	return b
}

// SetTokenVia lets the machine with a join command whose TCP is blocked use HTTP, or
// takes that back. One that waits goes on by itself; on any other the same command
// connects over HTTP when somebody runs it again.
func (s *Service) SetTokenVia(ctx context.Context, id, via string) (*JoinToken, error) {
	d, err := getToken(ctx, s.st, id)
	if err != nil {
		return nil, err
	}
	if ref := s.over(d, false); ref != nil {
		return nil, problem(409, "conflict", "This command is over", sentence(upper(ref.Message))+" "+ref.Fix)
	}
	s.mu.Lock()
	b := s.asking[id]
	if b != nil {
		b.Switches = via == link.ViaHTTP
	}
	s.mu.Unlock()
	if b == nil {
		return nil, problem(409, "conflict", "No machine waits with this command", "None has said that it does not get through. Run the command for the way you want: kild nodes add --via "+via)
	}
	s.audit(ctx, "node.join_token.via", id, d.Name, map[string]string{"via": via})
	s.changed("")
	return s.Token(ctx, id)
}

// ---- another way for a node that is there ----

// Via says how a node connects from now on.
type Via struct {
	Via    string // link.ViaTCP, link.ViaHTTP or link.ViaTailscale
	Server string // for TCP: an address of this server that the node reaches directly; "": those this Kild knows
	Keep   bool   // and use it for the next nodes too (cluster.advertise)
}

// SetVia moves a node to another way without adding it again. The node proves
// that way first, so one that does not work changes nothing, and the error says why.
func (s *Service) SetVia(ctx context.Context, ref string, v Via) error {
	ctx = context.WithoutCancel(ctx) // half a change is worse than a slow one
	m, err := s.find(ref)
	if err != nil {
		return err
	}
	given := ""
	if v.Server != "" {
		if v.Via != link.ViaTCP {
			return onlyTCP()
		}
		if given, err = s.direct(ctx, v.Server); err != nil {
			return err
		}
	}
	if v.Via == link.ViaTailscale {
		s.readTailnet(ctx)
	}
	m.turn.Lock()
	defer m.turn.Unlock()
	s.mu.Lock()
	name, there, at := m.rec.Name, s.first(m), m.rec.Direct
	blocked := s.blockedNow(m) != nil || s.fresh(m.breaks)
	asIs := there != nil && m.rec.via() == v.Via && given == ""
	if asIs {
		m.wish = nil // picked before
	}
	s.mu.Unlock()
	if asIs {
		return nil
	}
	if v.Via != link.ViaTCP {
		at = ""
	} else if given != "" {
		at = given
	}
	if v.Via != link.ViaHTTP { // open before the node tries it
		s.mu.Lock()
		s.moving++
		s.mu.Unlock()
		defer func() { s.mu.Lock(); s.moving--; s.mu.Unlock() }() // the loop closes the port again if nobody needs it
		s.syncListener(ctx)
	}
	w := s.offer(s.way(ctx, v.Via, at))
	if given != "" && len(w.Servers) > 0 {
		w.Servers = []string{given} // one that somebody names has to work, or they hear of it
	}
	want := &wish{via: v.Via, addrs: w.Servers, named: given != ""}
	unknown := wayClosed(w)
	if w.Asks {
		unknown = s.addressNeeded(w, "kild nodes set "+name)
	}
	// The node may know an address that this server does not: a machine whose TCP is
	// blocked says so at the dashboard's.
	may := w.Asks || v.Via == link.ViaHTTP && link.SetHTTPS.Get(s.cfg, config.Instance)
	switch {
	case len(w.Servers) == 0 && !may:
		return unknown
	case there == nil && !blocked:
		return s.asProblem(s.unreachable(m.id))
	case there != nil && !there.both:
		return problem(409, "conflict", "Its version is too old", "Node "+name+" does not know the two ways yet. Update it first: kild nodes update "+name)
	case there == nil && len(w.Servers) == 0 && v.Via != link.ViaHTTP:
		return unknown
	case there == nil && v.Keep && given != "":
		return problem(409, "conflict", "This address cannot be kept yet", "Node "+name+" is away, so nobody knows whether "+given+" leads here. Leave out keep now, and keep it once the node is connected")
	case there == nil:
		s.mu.Lock()
		if there = s.first(m); there == nil { // it asks now and then
			m.wish, m.stays = want, ""
		}
		s.mu.Unlock()
		if there == nil {
			break
		}
		fallthrough // it came back this moment
	default:
		err = s.move(ctx, m, there, want)
		if connect.CodeOf(err) == connect.CodeNotFound { // it knows none either
			return unknown
		}
		if err != nil && !unanswered(err) {
			return err
		}
	}
	if given != "" {
		if err := s.update(ctx, m.id, func(r *record) error { r.Direct = given; return nil }); err != nil {
			return err
		}
	}
	s.audit(ctx, "node.via", m.id, name, map[string]string{"via": v.Via, "server": given})
	s.changed(m.id)
	if err == nil && given != "" && v.Keep {
		return s.keepAddress(ctx, given, "This node uses it all the same")
	}
	return err
}

// move has a connected node go over. When its answer gets lost, w is kept for the
// next time it is there. Callers hold m.turn, and w is the last thing somebody picked.
func (s *Service) move(ctx context.Context, m *member, t *tunnel, w *wish) error {
	name, via := s.Name(m.id), w.via
	s.mu.Lock()
	m.wish = nil
	s.mu.Unlock()
	cctx, cancel := context.WithTimeout(ctx, 3*dur(s.cfg, link.SetDialTimeout)+dur(s.cfg, link.SetCallTimeout))
	defer cancel()
	_, err := t.pulse.SetVia(cctx, connect.NewRequest(&nodev1.SetViaRequest{Http: via == link.ViaHTTP, ServerAddresses: w.addrs}))
	switch code := connect.CodeOf(err); {
	case err == nil:
	case code == connect.CodeNotFound:
		return err
	case code == connect.CodeFailedPrecondition || code == connect.CodeInternal: // the node's own no
		s.mu.Lock()
		old := m.rec.via()
		s.mu.Unlock()
		return problem(502, "way_failed", "It stays on "+link.Word(old), "Node "+name+" tried "+link.Word(via)+" first, so nothing changed. It says: "+sentence(Clean(connectMessage(err), 600)))
	default: // it may have gone over all the same
		s.mu.Lock()
		m.wish = w
		s.mu.Unlock()
		return problem(502, outcomeUnknown, "The node did not answer", "Node "+name+" was told to use "+link.Word(via)+", and its connection ended before it answered. Kild tells it again as soon as it is back, and its page says how it connects then")
	}
	s.mu.Lock()
	m.stays, m.breaks = "", nil
	s.mu.Unlock()
	return s.update(ctx, m.id, func(r *record) error {
		r.HTTPS, r.Tailscale = via == link.ViaHTTP, via == link.ViaTailscale
		return nil
	})
}

// outcomeUnknown is the code of a call whose answer got lost.
const outcomeUnknown = "node_outcome_unknown"

func unanswered(err error) bool {
	var p *Problem
	return errors.As(err, &p) && p.Code == outcomeUnknown
}

// honour has a node that is back do what somebody picked for it while it was away,
// when its old way worked again before it asked. Where that does not work, its page
// says so, as nobody waits for the answer any more.
func (s *Service) honour(ctx context.Context, m *member, t *tunnel, w *wish) {
	m.turn.Lock()
	defer m.turn.Unlock()
	s.mu.Lock()
	over := m.wish != w // told over its other connection, or somebody picked again
	s.mu.Unlock()
	if over {
		return
	}
	if err := s.move(ctx, m, t, w); err != nil && !unanswered(err) {
		var p *Problem
		if !errors.As(err, &p) {
			p = wayClosed(s.way(ctx, w.via, ""))
		}
		s.log.Warn("a node stays on its way", "node", m.id, "err", err)
		s.mu.Lock()
		m.stays = strings.TrimSuffix(p.Title+". "+p.Detail, ".")
		s.mu.Unlock()
	}
	s.changed(m.id)
}

func onlyTCP() *Problem {
	return problem(422, "invalid", "Only TCP takes an address", "Over HTTP machines use the address the dashboard opens with, and over Tailscale this server's address there. Leave server out, or pick tcp")
}

func wayClosed(w Way) *Problem {
	return problem(409, "way_closed", "No machine can connect over "+link.Word(w.Via)+" now", w.Problem)
}

func (s *Service) addressNeeded(w Way, command string) *Problem {
	return problem(422, "address_needed", "TCP needs a direct address", w.Problem+". Name an address of this server that the machine reaches directly"+s.suggest()+". For example: "+command+" --via tcp --at "+s.example())
}

// serveTrial is a node's try of another way: one call there and back, and nothing
// else changes. Only the machine that is connected as the node may do that. It keeps
// its place among the unproven connections, which bounds how many there are.
func (s *Service) serveTrial(w http.ResponseWriter, m *member, boot string) {
	s.mu.Lock()
	same, base := m.boot == boot && s.connected(m), s.ctx
	s.mu.Unlock()
	if !same {
		link.WriteRefusal(w, http.StatusForbidden, s.refusal("not_connected", "this machine is not connected as node "+s.Name(m.id)+" right now", "Try again once it is"))
		return
	}
	limit := dur(s.cfg, link.SetDialTimeout)
	conn, err := link.AcceptTunnel(w, &nodev1.TunnelWelcome{ServerVersion: s.o.Version}, limit)
	if err != nil {
		return // it went away
	}
	ctx, cancel := context.WithTimeout(base, limit)
	defer cancel()
	cc, err := link.NewClient(ctx, conn, limit)
	if err != nil {
		return
	}
	defer func() { _ = cc.Close() }()
	if _, err := nodev1connect.NewNodeAgentServiceClient(&tunnel{cc: cc}, base0).Heartbeat(ctx, connect.NewRequest(&nodev1.HeartbeatRequest{ServerVersion: s.o.Version})); err != nil {
		s.log.Debug("a node's try of another way", "node", m.id, "err", err)
	}
}

// first is a node's first live connection. Callers hold mu.
func (s *Service) first(m *member) *tunnel {
	if i := slices.IndexFunc(m.conns, (*tunnel).live); i >= 0 {
		return m.conns[i]
	}
	return nil
}

// needsPort: a node or an open command may use TCP, or a node is about to.
func (s *Service) needsPort() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.moving > 0 || s.expected() || s.uses(link.ViaTCP) || s.uses(link.ViaTailscale)
}

// uses: a node connects that way. Callers hold mu.
func (s *Service) uses(via string) bool {
	for _, m := range s.members {
		if m.rec.via() == via {
			return true
		}
	}
	return false
}

// expected: a join command is open. Callers hold mu.
func (s *Service) expected() bool { return s.tokens > 0 && s.now().Before(s.tokensEnd) }

// told is what a node is told to dial: the address somebody named for it, those an
// admin set, and the dashboard's own, where one whose TCP is blocked says so. The
// instance's own host is not among them: it may lead to a proxy. A node on Tailscale
// hears where this server is on the tailnet instead. An agent that does not know HTTP
// gets the direct ones only.
func (s *Service) told(r *record, both bool) []string {
	set := link.Addresses(link.SetAdvertise.Get(s.cfg, config.Instance), s.port())
	if r.Direct != "" {
		set = append([]string{r.Direct}, set...)
	}
	if r.via() == link.ViaTailscale {
		set = s.tailnetServers()
	}
	out := link.Only(link.ViaTCP, set)
	if both {
		s.mu.Lock()
		base := s.ctx
		s.mu.Unlock()
		out = append(out, s.addresses(base, link.ViaHTTP)...)
	}
	return out
}

// via names a record's way.
func (r *record) via() string {
	switch {
	case r.HTTPS:
		return link.ViaHTTP
	case r.Tailscale:
		return link.ViaTailscale
	}
	return link.ViaTCP
}
