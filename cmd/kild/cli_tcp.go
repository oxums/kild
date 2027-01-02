package main

// kild tcp: HTTPS addresses for a service's TCP and UDP ports, which kild-tcp opens
// on someone's own machine (core/api ops_tcphttp.go, D324).

import (
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

type cliTCPAddress struct {
	ID          string     `json:"id"`
	URL         string     `json:"url"`
	Command     string     `json:"command"`
	Form        string     `json:"form"`
	Why         string     `json:"why,omitempty"`
	Service     string     `json:"service"`
	ResourceID  string     `json:"resourceId"`
	Protocol    string     `json:"protocol"` // empty from a Kild that carries TCP only
	PublicPort  int        `json:"publicPort"`
	Port        int        `json:"port"`
	Note        string     `json:"note,omitempty"`
	Disabled    bool       `json:"disabled"`
	Serving     bool       `json:"serving"`
	SignIn      bool       `json:"signIn"`
	Open        int        `json:"open"`
	Connections int64      `json:"connections"`
	BytesIn     int64      `json:"bytesIn"`
	BytesOut    int64      `json:"bytesOut"`
	Dropped     int64      `json:"dropped,omitempty"`
	LastUsedAt  *time.Time `json:"lastUsedAt,omitempty"`
	LastUsedBy  string     `json:"lastUsedBy,omitempty"`
}

func tcpPath(id string) string { return "/v1/tcp-addresses/" + url.PathEscape(id) }

func tcpFacts(a cliTCPAddress) string {
	s := "port " + strconv.Itoa(a.Port)
	if a.Protocol == "udp" {
		s = "UDP " + s
	}
	switch {
	case a.Disabled:
		s += stdout.dot() + "switched off"
	case !a.Serving:
		s += stdout.dot() + "the service no longer has this port"
	case a.Open > 0:
		s += stdout.dot() + plural(a.Open, "connection") + " open"
	}
	if a.Dropped > 0 {
		s += stdout.dot() + strconv.FormatInt(a.Dropped, 10) + " datagrams dropped, as the line was too slow"
	}
	if a.SignIn {
		s += stdout.dot() + "asks to sign in"
	} else {
		s += stdout.dot() + "open to anyone who has it"
	}
	if a.LastUsedAt != nil {
		s += stdout.dot() + "used " + ago(*a.LastUsedAt)
		if a.LastUsedBy != "" {
			s += " by " + a.LastUsedBy
		}
	}
	if a.Note != "" {
		s += stdout.dot() + strconv.Quote(a.Note)
	}
	return s
}

func printTCPAddress(a cliTCPAddress) {
	g := gOK
	switch {
	case a.Disabled:
		g = gDone
	case !a.Serving || !a.SignIn:
		g = gWarn
	}
	name := a.Service
	if name == "" {
		name = a.ResourceID
	}
	stdout.step(name, g, a.URL+stdout.dot()+tcpFacts(a)+stdout.dot()+a.ID)
}

// String is "23456", or "23456 (UDP)".
func (p cliPort) String() string {
	if p.Kind == "udp" {
		return strconv.Itoa(p.Port) + " (UDP)"
	}
	return strconv.Itoa(p.Port)
}

// flags name the port to a command.
func (p cliPort) flags() string {
	if p.Kind == "udp" {
		return fmt.Sprintf("--port %d --udp", p.Port)
	}
	return fmt.Sprintf("--port %d", p.Port)
}

// setPortClosed is a service's domains with a public port closed or open;
// changed is false when it was that already.
func setPortClosed(cfg map[string]any, port cliPort, closed bool) (domains []any, changed bool) {
	list, _ := cfg["domains"].([]any)
	for _, raw := range list {
		if d, ok := raw.(map[string]any); ok {
			if pp, _ := d["publicPort"].(float64); d["kind"] == port.Kind && int(pp) == port.Port {
				was, _ := d["closed"].(bool)
				changed = changed || was != closed
				d = maps.Clone(d)
				if d["closed"] = true; !closed {
					delete(d, "closed")
				}
				raw = d
			}
		}
		domains = append(domains, raw)
	}
	return domains, changed
}

// tcpConfig reads a service's config, your staged edits included.
func (s *scope) tcpConfig(envID, resID string) (map[string]any, error) {
	var view struct {
		Resources []struct {
			ID     string         `json:"id"`
			Config map[string]any `json:"config"`
		} `json:"resources"`
	}
	if err := s.c.do(s.cmd.Context(), http.MethodGet, envPath(envID, "/view"), nil, nil, &view); err != nil {
		return nil, err
	}
	for _, v := range view.Resources {
		if v.ID == resID {
			return v.Config, nil
		}
	}
	return nil, nil
}

func closePortText(name string, port cliPort) string {
	return fmt.Sprintf("Everyone who connects straight to port %s of this server loses access, other services and programs included, and open connections may end. Only %s's HTTP addresses will reach it, with kild-tcp. This deploys %s; the number stays reserved.", port, name, name)
}

// closePort closes or opens the public port, and says so.
func (s *scope) closePort(e apiEnv, r treeRes, cfg map[string]any, port cliPort, closed bool, o editOpts) error {
	done := fmt.Sprintf("%s's public port %s is closed; its HTTP addresses still reach it", r.Name, port)
	if !closed {
		done = fmt.Sprintf("%s's public port %s is open", r.Name, port)
	}
	domains, changed := setPortClosed(cfg, port, closed)
	if !changed { // in the draft it is what was asked for; what runs decides whether anything is left to do
		return s.portAsSaved(e, r, port, closed, done, o)
	}
	res, err := s.edit(e, r.ID, map[string]any{"op": "update", "resourceId": r.ID, "patch": map[string]any{"config": map[string]any{"domains": domains}}}, false, o)
	if err != nil {
		return err
	}
	return printEdit(done, res, "kild service apply", "kild logs")
}

// apiPorts is GET /v1/resources/{id}/ports.
type apiPorts struct {
	Items []struct {
		Kind  string `json:"kind"`
		Port  int    `json:"port"`
		State string `json:"state"`
	} `json:"items"`
}

// differs reports whether the running port is not as asked. A port that nothing serves is closed, and opens with the service.
func (p apiPorts) differs(port cliPort, closed bool) bool {
	for _, x := range p.Items {
		if x.Kind == port.Kind && x.Port == port.Port {
			return (x.State == "closed") != closed
		}
	}
	return false
}

// portAsSaved finishes a port whose setting is right already: it may still wait in the draft, or for a deployment.
func (s *scope) portAsSaved(e apiEnv, r treeRes, port cliPort, closed bool, done string, o editOpts) error {
	var live apiPorts
	if err := s.c.do(s.cmd.Context(), http.MethodGet, "/v1/resources/"+url.PathEscape(r.ID)+"/ports", nil, nil, &live); err != nil {
		return err
	}
	if !live.differs(port, closed) {
		return printEdit(done+" already", &applyResult{Instant: true}, "", "")
	}
	cs, err := s.changeset(e)
	if err != nil {
		return err
	}
	if len(cs.of(r.ID)) == 0 {
		state := "open"
		if !closed {
			state = "closed"
		}
		return &cliError{What: fmt.Sprintf("%s's public port %s is still %s", r.Name, port, state), Why: "The change is saved, but what runs was deployed before it, or its deployment is not finished.",
			Fix: "See kild service deployments, and if none is on its way, deploy it:", Cmd: "kild redeploy " + r.Name, Code: "not_deployed"}
	}
	if o.stage {
		return printEdit(done, &applyResult{Staged: true}, "kild service apply", "")
	}
	res, err := s.apply(e, []string{r.ID}, false, o)
	if err != nil {
		return err
	}
	return printEdit(done, res, "kild service apply", "kild logs")
}

// pickPort takes the only port, the only TCP one, or the one named by num (0: none) and udp, or
// says which there are. again is the command to say it to.
func pickPort(name string, ports []cliPort, num int, udp bool, again string) (cliPort, error) {
	var fit []cliPort
	var all []string
	for _, p := range ports {
		all = append(all, p.String())
		if (num == 0 || p.Port == num) && (!udp || p.Kind == "udp") {
			fit = append(fit, p)
		}
	}
	// The only TCP port needs no name, as before UDP ports had addresses; --udp asks for the other.
	if tcp := slices.DeleteFunc(slices.Clone(fit), func(p cliPort) bool { return p.Kind == "udp" }); len(tcp) == 1 {
		fit = tcp
	}
	switch {
	case len(fit) == 1:
		return fit[0], nil
	case len(ports) == 0:
		return cliPort{}, &cliError{What: name + " has no public TCP or UDP port", Why: "An address carries one of the service's public ports.",
			Fix: "Add a TCP or UDP port in the service's Settings › Networking and apply the change, then run this again.", Code: "no_such_port"}
	case len(fit) == 0:
		kind := "TCP or UDP"
		if udp {
			kind = "UDP"
		}
		what := name + " has no public " + kind + " port"
		if num != 0 {
			what += " " + strconv.Itoa(num)
		}
		return cliPort{}, &cliError{What: what, Why: "Its public ports: " + strings.Join(all, ", ") + ".",
			Fix: "Name one of them:", Cmd: again + " " + ports[0].flags(), Code: "no_such_port"}
	}
	return cliPort{}, &cliError{What: "Which port of " + name + "?", Why: "It has several public ports: " + strings.Join(all, ", ") + ".", Fix: "Name one:", Cmd: again + " " + fit[0].flags(), Code: "usage"}
}

func portFlags(f *pflag.FlagSet, num *int, udp *bool) {
	f.IntVar(num, "port", 0, "the public port (default: the only one, or the only TCP one)")
	f.BoolVar(udp, "udp", false, "a UDP port; needed when the service has a TCP port too")
}

// tooOldForUDP says what a Kild from before UDP means by not knowing the field.
func tooOldForUDP(err error, port cliPort) error {
	if port.Kind == "udp" && err != nil && strings.Contains(err.Error(), "unexpected property") {
		return &cliError{What: "This Kild can't carry UDP yet", Why: "HTTP addresses for UDP ports came in a later version than the server runs.",
			Fix: "Update Kild on the server, then run this again:", Cmd: "kild update", Code: "server_too_old"}
	}
	return err
}

func init() {
	var num int
	var udp bool
	var form, note string
	tcpCmd := &cobra.Command{
		Use:   "tcp [service]",
		Short: "Reach a service's TCP or UDP port over HTTPS, where only HTTPS gets out (HTTP addresses)",
		Long: "Makes an HTTPS address for one of a service's public TCP or UDP ports (a database's or a game server's, say). Whoever has it runs kild-tcp <address>, which opens the port on " +
			"their own machine. It works at once, without a deploy. Who may connect is the service's access policy; without one, anyone with the address gets in. " +
			"Make one address per person, so each can be revoked alone. Needs deploy rights.",
		Example: `  kild tcp postgres
  kild tcp postgres --note "Ana's laptop"
  kild tcp game --port 23456 --form path
  kild tcp game --port 23456 --udp
  kild tcp list
  kild tcp off postgres-7k2xq9ab
  kild tcp revoke postgres-7k2xq9ab
  kild tcp close-port postgres`,
		Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, r, err := s.service(firstOr(args, ""))
			if err != nil {
				return err
			}
			cfg, err := s.tcpConfig(e.ID, r.ID)
			if err != nil {
				return err
			}
			port, err := pickPort(r.Name, publicPorts(cfg), num, udp, "kild tcp "+r.Name)
			if err != nil {
				return err
			}
			body := map[string]any{"publicPort": port.Port, "note": note}
			if port.Kind == "udp" { // a Kild from before UDP does not know the field
				body["protocol"] = "udp"
			}
			if form != "" {
				body["form"] = form
			}
			var a cliTCPAddress
			if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/resources/"+url.PathEscape(r.ID)+"/tcp-addresses", nil, body, &a); err != nil {
				return tooOldForUDP(err, port)
			}
			if flagJSON {
				return printJSON(a)
			}
			stdout.step("tcp", gOK, fmt.Sprintf("This opens %s's port %s on the machine it runs on", r.Name, cliPort{Kind: a.Protocol, Port: a.Port}))
			bigLine(a.Command)
			if a.Why != "" {
				stdout.step("", gInfo, map[string]string{"host": "On its own name: ", "path": "On Kild's own address: "}[a.Form]+a.Why)
			}
			if !a.SignIn {
				stdout.step("", gWarn, r.Name+" has no access policy, so anyone with this address gets in. Add one: kild access set "+r.Name)
			}
			if num == 0 && port.Kind == "tcp" && slices.ContainsFunc(publicPorts(cfg), func(p cliPort) bool { return p.Kind == "udp" }) {
				stdout.note("", "This is the TCP port. For the UDP one, add --udp.")
			}
			stdout.note("", "Where to get kild-tcp: kild tcp client"+stdout.dot()+"Revoke: kild tcp revoke "+a.ID)
			if _, open := setPortClosed(cfg, port, true); !open {
				return nil
			}
			// --yes answers questions this command must ask; this one is an offer.
			if flagYes || !interactive() {
				stdout.note("", fmt.Sprintf("Port %s itself is still open to everyone who reaches this server. Close it: kild tcp close-port %s %s", port, r.Name, port.flags()))
				return nil
			}
			ok, err := confirm("port", fmt.Sprintf("Port %s itself is still open. Close it? ", port)+closePortText(r.Name, port), false)
			if err != nil || !ok {
				return err
			}
			return s.closePort(e, r, cfg, port, true, editOpts{})
		}}
	f := tcpCmd.Flags()
	portFlags(f, &num, &udp)
	f.StringVar(&form, "form", "", "host: a name of its own; path: /tcp/<id> on Kild's own address (default: tcp_http.form)")
	f.StringVar(&note, "note", "", "who or what it is for (at most 200 characters)")
	envRefFlags(tcpCmd)

	list := &cobra.Command{Use: "list [service]", Short: "HTTP addresses in the environment (or of one service), newest first", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			var e apiEnv
			q := url.Values{}
			if len(args) == 1 {
				var r treeRes
				if _, e, r, err = s.service(args[0]); err != nil {
					return err
				}
				q.Set("resource", r.ID)
			} else if _, e, err = s.env(""); err != nil {
				return err
			}
			var out []cliTCPAddress
			if err := s.c.do(cmd.Context(), http.MethodGet, envPath(e.ID, "/tcp-addresses"), q, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			if len(out) == 0 {
				stdout.step("tcp", gInfo, "No HTTP addresses in "+s.envLabel(e)+". Make one: kild tcp <service>")
			}
			for _, a := range out {
				printTCPAddress(a)
			}
			return nil
		}}

	// turn switches an address on or off.
	turn := func(use, short, done string, disabled bool) *cobra.Command {
		return &cobra.Command{Use: use + " <address id>", Short: short, Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				c, err := newClient(cmd, true)
				if err != nil {
					return err
				}
				var a cliTCPAddress
				if err := c.do(cmd.Context(), http.MethodPatch, tcpPath(args[0]), nil, map[string]any{"disabled": disabled}, &a); err != nil {
					return err
				}
				if flagJSON {
					return printJSON(a)
				}
				stdout.step(a.ID, gOK, done)
				return nil
			}}
	}

	revoke := &cobra.Command{Use: "revoke <address id>", Short: "Delete an address and close its connections (asks first; --yes for scripts)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			ok, err := mustConfirm("Revoke "+args[0]+"?", "It stops working for good and its open connections close. To pause it instead: kild tcp off "+args[0], "kild tcp revoke "+args[0])
			if err != nil || !ok {
				return err
			}
			if err := c.do(cmd.Context(), http.MethodDelete, tcpPath(args[0]), url.Values{"confirm": {"true"}}, nil, nil); err != nil {
				return err
			}
			stdout.step(args[0], gOK, "revoked")
			return nil
		}}

	// gate closes or opens the public port an address carries.
	gate := func(use, short string, closed bool) *cobra.Command {
		var num int
		var udp bool
		var o editOpts
		c := &cobra.Command{Use: use + " [service]", Short: short, Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
			RunE: func(cmd *cobra.Command, args []string) error {
				s, err := newScope(cmd)
				if err != nil {
					return err
				}
				_, e, r, err := s.service(firstOr(args, ""))
				if err != nil {
					return err
				}
				cfg, err := s.tcpConfig(e.ID, r.ID)
				if err != nil {
					return err
				}
				again := "kild tcp " + use + " " + r.Name
				port, err := pickPort(r.Name, publicPorts(cfg), num, udp, again)
				if err != nil {
					return err
				}
				again += " " + port.flags()
				title, text := fmt.Sprintf("Close port %s?", port), closePortText(r.Name, port)
				if !closed {
					title, text = fmt.Sprintf("Open port %s?", port), fmt.Sprintf("Anyone who reaches this server can then connect to it directly: the access policy guards %s's HTTP addresses, not the port. This deploys %s.", r.Name, r.Name)
				}
				if ok, err := mustConfirm("port", title+" "+text, again); err != nil || !ok {
					return err
				}
				return s.closePort(e, r, cfg, port, closed, o)
			}}
		portFlags(c.Flags(), &num, &udp)
		envRefFlags(c)
		addEditFlags(c, &o)
		return c
	}

	client := &cobra.Command{Use: "client", Short: "Where to download kild-tcp, the program that opens these addresses", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var out struct {
				Version string `json:"version"`
				Page    string `json:"page"`
				Items   []struct {
					OS   string `json:"os"`
					Arch string `json:"arch"`
					URL  string `json:"url"`
				} `json:"items"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/tcp-client", nil, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			for _, i := range out.Items {
				stdout.step(i.OS+" "+i.Arch, gInfo, i.URL)
			}
			switch {
			case len(out.Items) == 0 && out.Page != "":
				stdout.step("client", gInfo, "This Kild is a development build, so it has no kild-tcp of its own. Take one from "+out.Page)
			case len(out.Items) == 0:
				stdout.step("client", gInfo, "This Kild is a development build, so it has no kild-tcp of its own. Build it: cargo build --release in tools/kild-tcp")
			}
			return nil
		}}

	for _, c := range []*cobra.Command{list, turn("off", "Refuse everyone and close open connections, until switched on again", "switched off; its connections are closed", true),
		turn("on", "Let clients in again", "switched on", false), revoke, client,
		gate("close-port", "Close a public TCP or UDP port, so only the service's HTTP addresses reach it (asks first)", true),
		gate("open-port", "Open a closed public TCP or UDP port again (asks first)", false)} {
		tcpCmd.AddCommand(cli(clientFlags(c)))
	}
	root.AddCommand(cli(clientFlags(tcpCmd)))
}
