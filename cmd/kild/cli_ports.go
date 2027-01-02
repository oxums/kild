package main

// kild ports: the public TCP and UDP ports of services, how each is, and which
// server it opens on (core/api ops_ports_via.go, D436, D437).

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type cliPort struct {
	Service    string `json:"service"`
	ResourceID string `json:"resourceId"`
	Kind       string `json:"kind"`
	Port       int    `json:"port"`
	State      string `json:"state"`
	Message    string `json:"message,omitempty"`
	Address    string `json:"address,omitempty"`
	Via        string `json:"via,omitempty"`
	ViaName    string `json:"viaName,omitempty"`
}

func (p cliPort) name() string { return strings.ToUpper(p.Kind) + " " + strconv.Itoa(p.Port) }

// publicPorts lists the public ports in a service's config.
func publicPorts(cfg map[string]any) []cliPort {
	var out []cliPort
	list, _ := cfg["domains"].([]any)
	for _, raw := range list {
		d, _ := raw.(map[string]any)
		pp, _ := d["publicPort"].(float64)
		if kind, _ := d["kind"].(string); (kind == "tcp" || kind == "udp") && pp > 0 {
			via, _ := d["via"].(string)
			out = append(out, cliPort{Kind: kind, Port: int(pp), State: "not_running", Via: via})
		}
	}
	return out
}

// setPortVia is a service's domains with a public port on another server, "" for
// this one; changed is false when it was there already.
func setPortVia(cfg map[string]any, kind string, port int, via string) (domains []any, changed bool) {
	list, _ := cfg["domains"].([]any)
	for _, raw := range list {
		if d, ok := raw.(map[string]any); ok {
			if pp, _ := d["publicPort"].(float64); d["kind"] == kind && int(pp) == port {
				was, _ := d["via"].(string)
				changed = changed || was != via
				d = maps.Clone(d)
				if d["via"] = via; via == "" {
					delete(d, "via")
				}
				raw = d
			}
		}
		domains = append(domains, raw)
	}
	return domains, changed
}

// findPort is the public port of a service that arg names: 25565, or 25565/udp
// where it has that number for both.
func findPort(service, arg string, ports []cliPort, again func(port string) string) (cliPort, error) {
	num, kind, _ := strings.Cut(strings.ToLower(arg), "/")
	n, err := strconv.Atoi(num)
	if err != nil || n < 1 || n > 65535 || kind != "" && kind != "tcp" && kind != "udp" {
		return cliPort{}, &cliError{What: fmt.Sprintf("%q is no port", arg), Why: "A port is a number up to 65535, with /udp or /tcp after it where a service has both.", Fix: "For example:", Cmd: again("25565/udp"), Code: "usage"}
	}
	hits := slices.DeleteFunc(slices.Clone(ports), func(p cliPort) bool { return p.Port != n || kind != "" && p.Kind != kind })
	switch {
	case len(hits) == 1:
		return hits[0], nil
	case len(hits) > 1:
		return cliPort{}, &cliError{What: fmt.Sprintf("%s has port %d for TCP and for UDP", service, n), Why: "Each of the two opens on a server of its own.", Fix: "Say which one:", Cmd: again(num + "/udp"), Code: "usage"}
	case len(ports) == 0:
		return cliPort{}, &cliError{What: service + " has no public port", Why: "Only a public TCP or UDP port opens on a server.", Fix: "Add one in the service's Settings › Networking and apply the change, then run this again.", Code: "no_such_port"}
	}
	have := make([]string, len(ports))
	for i, p := range ports {
		have[i] = p.name()
	}
	return cliPort{}, &cliError{What: fmt.Sprintf("%s has no public port %s", service, arg), Why: "Its public ports: " + strings.Join(have, ", ") + ".", Fix: "Name one of them:", Cmd: again(strconv.Itoa(ports[0].Port) + "/" + ports[0].Kind), Code: "no_such_port"}
}

var portStates = map[string]struct {
	g     glyph
	words string
}{
	"listening":   {gOK, "open"},
	"no_replica":  {gWarn, "open, but nothing runs behind it"},
	"asleep":      {gDone, "asleep"},
	"starting":    {gActive, "starting"},
	"refusing":    {gFail, "open, but the app does not answer"},
	"proxied":     {gFail, "nobody can connect by its name"},
	"unreachable": {gFail, "nobody outside gets to it"},
	"closed":      {gDone, "closed"},
	"error":       {gFail, "not open"},
	"not_running": {gInfo, "not running, or not deployed yet"},
}

func printPort(p cliPort) {
	st, ok := portStates[p.State]
	if !ok { // of a newer server
		st.g, st.words = gInfo, p.State
	}
	s := p.name()
	if p.Address != "" {
		s += stdout.dot() + p.Address
	}
	if p.Via != "" {
		s += stdout.dot() + "on " + firstNonEmpty(p.ViaName, p.Via)
	}
	stdout.step(p.Service, st.g, s+stdout.dot()+st.words)
	if p.Message != "" && (st.g == gFail || st.g == gWarn) {
		stdout.note("", p.Message)
	}
}

// cliPortServer is one of GET /v1/resources/{id}/ports/servers.
type cliPortServer struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	State    string  `json:"state"`
	Usable   bool    `json:"usable"`
	Current  bool    `json:"current"`
	RunsHere bool    `json:"runsHere"`
	CantRun  string  `json:"cannotRun"`
	Address  string  `json:"address"`
	Reason   string  `json:"reason"`
	Fix      string  `json:"fix"`
	Command  string  `json:"command"`
	On       string  `json:"on"`
	DelayMs  float64 `json:"delayMs"`
}

var portServerStates = map[string]string{
	"reached":     "people outside get to it",
	"not_reached": "nobody outside gets to it",
	"not_checked": "nobody could try it",
	"taken":       "the port is taken there",
	"not_allowed": "carries no ports",
	"offline":     "cannot carry it now",
}

func (v cliPortServer) facts() string {
	s := firstNonEmpty(portServerStates[v.State], v.State)
	if v.Address != "" {
		s += stdout.dot() + v.Address
	}
	if v.RunsHere {
		s += stdout.dot() + "the service runs there"
	} else if v.DelayMs > 0 {
		s += stdout.dot() + fmt.Sprintf("%.0f ms away from the service", max(v.DelayMs, 1))
	}
	if v.Current {
		s += stdout.dot() + "open there now"
	}
	return s
}

// fix is what to do about it, for a line of its own; the command comes after it.
func (v cliPortServer) fix() string {
	s := strings.TrimSpace(v.Fix)
	if v.On != "" && v.Command != "" {
		s += " (on " + v.On + ")"
	}
	if s != "" {
		s += ":"
	}
	return s
}

// portServers asks which servers a port could open on. The server tries them from
// outside, which takes some seconds.
func (s *scope) portServers(resID, kind string, port int, again bool) (raw json.RawMessage, list []cliPortServer, err error) {
	q := url.Values{"kind": {kind}, "port": {strconv.Itoa(port)}}
	if again {
		q.Set("check", "true")
	}
	sp := stderr.spin("check", "Trying from outside which servers people get to…")
	defer sp.end(gNone, "")
	if err := s.c.do(s.cmd.Context(), http.MethodGet, "/v1/resources/"+url.PathEscape(resID)+"/ports/servers", q, nil, &raw); err != nil {
		return nil, nil, err
	}
	var v struct {
		Items []cliPortServer `json:"items"`
	}
	err = json.Unmarshal(raw, &v)
	return raw, v.Items, err
}

func portsList(cmd *cobra.Command, args []string) error {
	s, err := newScope(cmd)
	if err != nil {
		return err
	}
	var e apiEnv
	only := ""
	if len(args) == 1 {
		var r treeRes
		if _, e, r, err = s.service(args[0]); err != nil {
			return err
		}
		only = r.ID
	} else if _, e, err = s.env(""); err != nil {
		return err
	}
	var view struct {
		Resources []struct {
			ID         string         `json:"id"`
			Name       string         `json:"name"`
			Config     map[string]any `json:"config"`
			RoutePorts []cliPort      `json:"routePorts"`
		} `json:"resources"`
	}
	if err := s.c.do(cmd.Context(), http.MethodGet, envPath(e.ID, "/view"), nil, nil, &view); err != nil {
		return err
	}
	out := []cliPort{}
	for _, r := range view.Resources {
		if only != "" && r.ID != only {
			continue
		}
		ports := r.RoutePorts // as they are; then those of the settings that nothing serves
		for _, p := range publicPorts(r.Config) {
			if !slices.ContainsFunc(ports, func(o cliPort) bool { return o.Kind == p.Kind && o.Port == p.Port }) {
				ports = append(ports, p)
			}
		}
		for _, p := range ports {
			p.Service, p.ResourceID = r.Name, r.ID
			out = append(out, p)
		}
	}
	slices.SortStableFunc(out, func(a, b cliPort) int { return strings.Compare(strings.ToLower(a.Service), strings.ToLower(b.Service)) })
	if flagJSON {
		return printJSON(out)
	}
	if len(out) == 0 {
		stdout.step("ports", gInfo, "No public TCP or UDP ports in "+s.envLabel(e)+". Add one in a service's Settings › Networking.")
	}
	for _, p := range out {
		printPort(p)
	}
	return nil
}

func portsCommand() *cobra.Command {
	ports := &cobra.Command{
		Use: "ports [service]", Short: "Public TCP and UDP ports, how they are, and which server each opens on",
		Long: `Lists the public TCP and UDP ports of the environment's services, or of one
service: the address people connect to, whether they get there, and what to do
when they do not.

With a second server, a port can open there instead of here (kild ports via):
for a service on a machine that nobody outside can reach. Its traffic goes over
the network between the servers to where the service runs. Or let the service run
on that server too (kild ports switch).`,
		Example: `  kild ports
  kild ports game
  kild ports suggest web
  kild ports servers game
  kild ports via game 25565 fra
  kild ports via game 25565 --here
  kild ports switch game 25565 fra`,
		Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices, RunE: portsList}
	envRefFlags(ports)
	return ports
}

func portServersCommand() *cobra.Command {
	var check, udp bool
	servers := &cobra.Command{
		Use: "servers <service> [port]", Short: "Which servers a port could open on, and whether people outside get to them",
		Long: `Opens the port for a moment on every server and tries it there from another one,
at the address people would use. Without a port it takes the service's only one,
or any free one. The best server comes first.`,
		Example: `  kild ports servers game
  kild ports servers game 25565 --check
  kild ports servers voice 9987/udp`,
		Args: cobra.RangeArgs(1, 2), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, r, err := s.service(args[0])
			if err != nil {
				return err
			}
			p := cliPort{Kind: "tcp"}
			if udp {
				p.Kind = "udp"
			}
			cfg, err := s.tcpConfig(e.ID, r.ID)
			if err != nil {
				return err
			}
			have := publicPorts(cfg)
			switch {
			case len(args) == 2:
				if p, err = findPort(r.Name, args[1], have, func(port string) string { return "kild ports servers " + quoteArg(r.Name) + " " + port }); err != nil {
					return err
				}
			case len(have) == 1 && !cmd.Flags().Changed("udp"):
				p = have[0]
			}
			raw, list, err := s.portServers(r.ID, p.Kind, p.Port, check)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(raw)
			}
			what := "any free " + strings.ToUpper(p.Kind) + " port"
			if p.Port > 0 {
				what = p.name()
			}
			stderr.note("", "Where "+what+" of "+r.Name+" could open, best first")
			for _, v := range list {
				g := gFail
				switch {
				case v.State == "reached":
					g = gOK
				case v.Usable:
					g = gWarn
				case v.State == "not_allowed":
					g = gDone
				}
				stdout.step(v.Name, g, v.facts())
				if v.Reason != "" {
					stdout.note("", strings.TrimSpace(strings.TrimSuffix(v.Reason, ".")+". "+v.fix()))
				}
				if v.Command != "" {
					stdout.printf("    %s\n", stdout.paint(rAccent, v.Command))
				}
				if v.CantRun != "" && v.Usable {
					stdout.note("", "The port can open there, but "+r.Name+" cannot run there: "+strings.TrimSuffix(v.CantRun, ".")+".")
				}
			}
			return nil
		}}
	servers.Flags().BoolVar(&check, "check", false, "try every server again, instead of taking an answer of a moment ago")
	servers.Flags().BoolVar(&udp, "udp", false, "a UDP port, when none is named")
	return servers
}

func portViaCommand() *cobra.Command {
	var here bool
	var o editOpts
	via := &cobra.Command{
		Use: "via <service> <port> [server]", Short: "Open a public port on another server, or on this one again (--here)",
		Long: `Opens a service's public TCP or UDP port on another server of this Kild, which
sends the traffic on to where the service runs. It takes effect at once and
restarts nothing, also with --stage unless an admin turned that off for changes
like this (envs.changes.instant_apply). The port closes where it was open, so
people need the new address. A server that people outside do not get to is asked
about first.`,
		Example: `  kild ports via game 25565 fra
  kild ports via voice 9987/udp fra
  kild ports via game 25565 --here`,
		Args: cobra.RangeArgs(2, 3), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			line := "kild ports via " + quoteArg(args[0]) + " " + args[1]
			if named := len(args) == 3; here && named || !here && !named && !interactive() {
				return &cliError{What: "Which server?", Why: "A port opens on one server: another one by its name, or this one with --here.", Fix: "See which there are with kild ports servers " + quoteArg(args[0]) + ", then name one:", Cmd: line + " <server>", Code: "usage"}
			}
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, r, err := s.service(args[0])
			if err != nil {
				return err
			}
			cfg, err := s.tcpConfig(e.ID, r.ID)
			if err != nil {
				return err
			}
			p, err := findPort(r.Name, args[1], publicPorts(cfg), func(port string) string { return "kild ports via " + quoteArg(args[0]) + " " + port + " <server>" })
			if err != nil {
				return err
			}
			_, list, err := s.portServers(r.ID, p.Kind, p.Port, false)
			if err != nil {
				return err
			}
			v, err := pickPortServer(r.Name, p, list, here, args[2:])
			if err != nil {
				return err
			}
			return s.openOn(e, r, cfg, p, v, list, line, o)
		}}
	via.Flags().BoolVar(&here, "here", false, "open it on this server, the one Kild runs on")
	addEditFlags(via, &o)
	return via
}

type cliPortSwitch struct {
	ID      string `json:"id"`
	ToName  string `json:"toName"`
	State   string `json:"state"`
	Message string `json:"message"`
}

func portSwitchCommand() *cobra.Command {
	var noWait bool
	var poll time.Duration
	sw := &cobra.Command{
		Use: "switch <service> [port] [server]", Short: "Run a service on the server its public port can open on",
		Long: `Starts the service on that server, with the data of its volumes, and opens the
port there once it runs. Until then people get to it the way they do now, and if
it does not start there everything stays as it was. Ctrl+C stops following; the
switch goes on. With the service alone: how its last switch is doing, or ended.

To leave the service where it is and only open the port elsewhere: kild ports via.`,
		Example: `  kild ports switch game 25565 fra
  kild ports switch voice 9987/udp fra --no-wait
  kild ports switch game 25565 server
  kild ports switch game`,
		Args: cobra.RangeArgs(1, 3), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			line := "kild ports switch " + quoteArg(args[0])
			if len(args) > 1 {
				line += " " + args[1]
			}
			if len(args) == 2 && !interactive() {
				return &cliError{What: "Which server?", Why: "The service runs on one server, which you name.", Fix: "See which there are with kild ports servers " + quoteArg(args[0]) + ", then name one:", Cmd: line + " <server>", Code: "usage"}
			}
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, r, err := s.service(args[0])
			if err != nil {
				return err
			}
			if len(args) == 1 {
				var last cliPortSwitch
				if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/resources/"+url.PathEscape(r.ID)+"/ports/switch", nil, nil, &last); err != nil {
					return err
				}
				if flagJSON {
					return printJSON(last)
				}
				stdout.step("switch", map[string]glyph{"moving": gActive, "failed": gFail, "done": gOK}[last.State], last.Message)
				return nil
			}
			cfg, err := s.tcpConfig(e.ID, r.ID)
			if err != nil {
				return err
			}
			p, err := findPort(r.Name, args[1], publicPorts(cfg), func(port string) string { return "kild ports switch " + quoteArg(args[0]) + " " + port + " <server>" })
			if err != nil {
				return err
			}
			to := ""
			if len(args) == 3 {
				to = args[2]
			} else {
				_, list, err := s.portServers(r.ID, p.Kind, p.Port, false)
				if err != nil {
					return err
				}
				v, err := pickPortServer(r.Name, p, slices.DeleteFunc(list, func(v cliPortServer) bool { return v.CantRun != "" || v.RunsHere && v.Current }), false, nil)
				if err != nil {
					return err
				}
				to = v.Name
			}
			return s.switchPort(r, p, to, line, noWait, poll)
		}}
	sw.Flags().BoolVar(&noWait, "no-wait", false, "do not wait until it runs there")
	sw.Flags().DurationVar(&poll, "poll", time.Second, "how often to look")
	return sw
}

func (s *scope) switchPort(r treeRes, p cliPort, to, line string, noWait bool, poll time.Duration) error {
	ctx, at := s.cmd.Context(), "/v1/resources/"+url.PathEscape(r.ID)+"/ports/"
	var sw cliPortSwitch
	start := func(q url.Values) error {
		return s.c.do(ctx, http.MethodPost, fmt.Sprintf("%s%s/%d/switch", at, p.Kind, p.Port), q, map[string]string{"to": to}, &sw)
	}
	var q url.Values
	if flagYes {
		q = url.Values{"confirm": {"true"}}
	}
	err := start(q)
	if ce := (*cliError)(nil); errors.As(err, &ce) && ce.Code == "confirmation_required" {
		what, _, _ := strings.Cut(ce.Why, " Repeat the request")
		if ok, err := mustConfirm("switch", what+" Go on?", line+" "+quoteArg(to)); err != nil || !ok {
			return err
		}
		err = start(url.Values{"confirm": {"true"}})
	}
	if err != nil {
		return err
	}
	if sw.State == "moving" && !noWait {
		sp := stderr.spin("switch", sw.Message+" (Ctrl+C stops following; it goes on)…")
		for sw.State == "moving" {
			select {
			case <-ctx.Done():
				sp.end(gNone, "")
				stderr.note("", "Stopped following; it goes on. See how it is: kild ports switch "+quoteArg(r.Name))
				return nil
			case <-time.After(max(poll, time.Millisecond)):
			}
			if err := s.c.do(ctx, http.MethodGet, at+"switch", nil, nil, &sw); err != nil && ctx.Err() == nil {
				sp.end(gFail, "")
				stderr.note("", "The switch goes on without this command. See how it is: kild ports switch "+quoteArg(r.Name))
				return err
			}
		}
		sp.end(gNone, "")
	}
	switch {
	case sw.State == "failed":
		return &cliError{What: r.Name + " did not switch to " + sw.ToName, Why: sw.Message, Fix: "Try again once that is solved:", Cmd: line + " " + quoteArg(to), Code: "switch_failed"}
	case flagJSON:
		return printJSON(sw)
	case sw.State == "moving":
		stdout.step("switch", gActive, sw.Message+". See how it is: kild ports switch "+quoteArg(r.Name))
	default:
		stdout.step("switch", gOK, sw.Message)
	}
	return nil
}

func init() {
	ports := portsCommand()
	for _, c := range []*cobra.Command{portSuggestCommand(), portServersCommand(), portViaCommand(), portSwitchCommand()} {
		ports.AddCommand(cli(clientFlags(c)))
	}
	root.AddCommand(cli(clientFlags(ports)))
}

// pickPortServer finds the server that was named for a port of a service, or asks.
func pickPortServer(service string, p cliPort, list []cliPortServer, here bool, named []string) (cliPortServer, error) {
	if !here && len(named) == 0 {
		var cs []choice
		for _, v := range list {
			if v.Usable || v.State == "not_reached" {
				cs = append(cs, choice{v.ID, v.Name, v.facts()})
			}
		}
		if len(cs) == 0 {
			return cliPortServer{}, &cliError{What: "No server can open " + p.name(), Why: "None of them is free for it and connected.", Fix: "See why:", Cmd: fmt.Sprintf("kild ports servers %s %d/%s", quoteArg(service), p.Port, p.Kind), Code: "no_server"}
		}
		c, err := pick("server", "Where should "+p.name()+" open?", cs)
		if err != nil {
			return cliPortServer{}, err
		}
		named = []string{c.key}
	}
	want := firstOr(named, "server") // --here
	names := make([]string, len(list))
	for i, v := range list {
		if v.ID == want || strings.EqualFold(v.Name, want) {
			return v, nil
		}
		names[i] = v.Name
	}
	return cliPortServer{}, &cliError{What: fmt.Sprintf("There is no server %q", want), Why: "There are: " + strings.Join(names, ", ") + ".", Fix: "Check the spelling (names ignore case).", Code: "not_found"}
}

// openOn opens a port on a server, after a question when nobody outside gets there.
func (s *scope) openOn(e apiEnv, r treeRes, cfg map[string]any, p cliPort, v cliPortServer, list []cliPortServer, line string, o editOpts) error {
	why := v.Reason
	if why == "" {
		why = v.Name + " " + firstNonEmpty(portServerStates[v.State], v.State)
	}
	switch {
	case v.Usable || v.Current:
	case v.State != "not_reached":
		return &cliError{What: v.Name + " cannot open " + p.name(), Why: strings.TrimSuffix(why, ".") + ".", Fix: v.fix(), Cmd: v.Command, Code: v.State}
	default:
		q := why
		if v.Command != "" {
			q += ". " + v.fix() + " " + v.Command
		}
		if ok, err := mustConfirm("port", q+". Open it there all the same?", line+" "+v.Name); err != nil || !ok {
			return err
		}
	}
	to := v.ID
	if to == "server" {
		to = ""
	}
	done := fmt.Sprintf("%s of %s opens on %s", p.name(), r.Name, v.Name)
	domains, changed := setPortVia(cfg, p.Kind, p.Port, to)
	o.calm = true
	var res *applyResult
	var err error
	switch {
	case changed:
		res, err = s.edit(e, r.ID, map[string]any{"op": "update", "resourceId": r.ID, "patch": map[string]any{"config": map[string]any{"domains": domains}}}, false, o)
	case v.Current:
		done, res = done+" already", &applyResult{Instant: true}
	case o.stage:
		res = &applyResult{Staged: true}
	default: // it waits in the draft
		var cs apiChangeset
		if cs, err = s.changeset(e); err == nil && cs.restarts(r.ID) {
			res = &applyResult{Staged: true}
		} else if err == nil {
			res, err = s.apply(e, []string{r.ID}, false, o)
		}
	}
	if err != nil {
		return err
	}
	apply := "kild service apply " + quoteArg(r.Name)
	if res.Staged && !o.stage {
		return &cliError{What: fmt.Sprintf("%s of %s does not open on %s yet", p.name(), r.Name, v.Name), Why: "Other changes to " + r.Name + " wait in your draft too, and applying them restarts it, so this one waits there with them.",
			Fix: "Apply them all when a restart is fine:", Cmd: apply, Code: "waits_in_draft"}
	}
	if err := printEdit(done, res, apply, ""); err != nil || flagJSON {
		return err
	}
	if v.State == "not_checked" {
		stdout.step("", gWarn, "Nobody could try whether people outside get to it. "+why)
	}
	switch {
	case v.Address != "":
		stdout.step("", gInfo, "People connect to "+v.Address)
	case to != "":
		stdout.step("", gWarn, "Kild does not know at which address people reach "+v.Name+": kild nodes set "+v.Name+" --address <its public IP>")
	}
	if i := slices.IndexFunc(list, func(o cliPortServer) bool { return o.Current }); changed && i >= 0 && list[i].Address != "" && list[i].Address != v.Address {
		stdout.note("", list[i].Address+" stops working. Variables with the address get the new one with the next deployment: kild redeploy "+quoteArg(r.Name))
	}
	return nil
}
