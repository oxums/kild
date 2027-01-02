package main

// kild nodes: the machines of a Kild (core/api/ops_nodes.go, D350).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type nodeUsage struct {
	CPUCores        float64 `json:"cpuCores"`
	Load            float64 `json:"load"`
	MemoryTotal     int64   `json:"memoryTotal"`
	MemoryAvailable int64   `json:"memoryAvailable"`
	DiskTotal       int64   `json:"diskTotal"`
	DiskFree        int64   `json:"diskFree"`
}

// nodeBlocked: TCP or Tailscale does not get through to a machine, as it says itself.
type nodeBlocked struct {
	Via      string `json:"via"`
	Hostname string `json:"hostname"`
	Reason   string `json:"reason"`
	Command  string `json:"command"`
	Rule     string `json:"rule"`
	Waits    bool   `json:"waits"`
	Switches bool   `json:"switches"`
}

func (b *nodeBlocked) who() string { return firstNonEmpty(b.Hostname, "a machine") }

// way is what does not get through. A server from before Tailscale names none.
func (b *nodeBlocked) way() string { return viaWord(firstNonEmpty(b.Via, "tcp")) }

// opens prints what probably lets it through.
func (b *nodeBlocked) opens(o *tw) {
	for _, x := range [][2]string{{"This probably opens the way, on the server:", b.Command}, {"This probably opens the way, under grants in the tailnet's access controls:", b.Rule}} {
		if x[1] != "" {
			o.note("", x[0])
			o.printf("    %s\n", o.paint(rAccent, x[1]))
		}
	}
}

// viaWord is a way's name for people.
func viaWord(via string) string {
	if via == "tailscale" {
		return "Tailscale"
	}
	return strings.ToUpper(via)
}

type nodeView struct {
	ID       string       `json:"id"`
	Name     string       `json:"name"`
	Server   bool         `json:"server"`
	State    string       `json:"state"`
	Detail   string       `json:"detail"`
	Version  string       `json:"version"`
	Arch     string       `json:"arch"`
	OS       string       `json:"os"`
	Address  string       `json:"address"`
	Via      string       `json:"via"`
	JoinedAt *time.Time   `json:"joinedAt"`
	LastSeen *time.Time   `json:"lastSeen"`
	Stale    bool         `json:"stale"`
	Usage    *nodeUsage   `json:"usage"`
	Blocked  *nodeBlocked `json:"blocked"`
	Drain    *struct {
		AsksAt time.Time `json:"asksAt"`
		Asks   bool      `json:"asks"`
		Done   bool      `json:"done"`
	} `json:"drain"`
	Role   string `json:"role"`
	Checks []struct {
		Name    string `json:"name"`
		OK      bool   `json:"ok"`
		Detail  string `json:"detail"`
		Fix     string `json:"fix"`
		Command string `json:"command"`
	} `json:"checks"`
	Steps []struct {
		Title string `json:"title"`
		State string `json:"state"`
	} `json:"steps"`
	Warnings        []string `json:"warnings"`
	Region          string   `json:"region"`
	Public          bool     `json:"public"`
	PublicAddresses []string `json:"publicAddresses"`
	CarriesPorts    *bool    `json:"carriesPorts"` // an older server does not say
	PortName        string   `json:"portName"`
	Labels          []string `json:"labels"`
	Ports           []struct {
		Kind  string `json:"kind"`
		Port  int    `json:"port"`
		Name  string `json:"name"`
		State string `json:"state"`
	} `json:"ports"`
	Work []struct {
		Kind    string `json:"kind"`
		Name    string `json:"name"`
		State   string `json:"state"`
		Running bool   `json:"running"`
		InUse   bool   `json:"inUse"`
	} `json:"work"`
}

type nodeListener struct {
	Open    bool     `json:"open"`
	Address string   `json:"address"`
	Servers []string `json:"servers"`
	Error   string   `json:"error"`
	Warning string   `json:"warning"`
	Own     []struct {
		Address string `json:"address"`
		Kind    string `json:"kind"`
	} `json:"own"`
	Tailscale json.RawMessage `json:"tailscale"`
}

type nodeList struct {
	Nodes    []nodeView   `json:"nodes"`
	Listener nodeListener `json:"listener"`
	Joining  []struct {
		ID        string       `json:"id"`
		Name      string       `json:"name"`
		ExpiresAt time.Time    `json:"expiresAt"`
		Blocked   *nodeBlocked `json:"blocked"`
	} `json:"joining"`
	Adding bool `json:"adding"`
}

// nodeState is a state in words, with its glyph.
func nodeState(n *nodeView) (glyph, string) {
	switch n.State {
	case "ready":
		return gOK, "ready"
	case "unreachable":
		if n.LastSeen != nil {
			return gFail, "unreachable since " + n.LastSeen.Local().Format("Jan 2 15:04")
		}
		return gFail, "unreachable"
	case "cordoned":
		return gInfo, "no new work"
	case "draining":
		left := 0
		for _, w := range n.Work {
			if w.Running {
				left++
			}
		}
		return gActive, fmt.Sprintf("draining, %d left", left)
	case "drained":
		return gDone, "drained: nothing runs there"
	case "needs_update":
		return gWarn, "needs update"
	case "not_ready":
		return gWarn, "not ready"
	case "joining":
		return gActive, "joining"
	}
	return gInfo, n.State
}

func (u *nodeUsage) String() string {
	if u == nil {
		return ""
	}
	return fmt.Sprintf("%g CPU, %s of %s memory free, %s of %s disk free", u.CPUCores, humanBytes(u.MemoryAvailable), humanBytes(u.MemoryTotal), humanBytes(u.DiskFree), humanBytes(u.DiskTotal))
}

func nodePath(ref, action string) string {
	p := "/v1/nodes/" + url.PathEscape(ref)
	if action != "" {
		p += "/" + action
	}
	return p
}

func init() {
	list := func(cmd *cobra.Command, _ string) error {
		c, err := newClient(cmd, true)
		if err != nil {
			return err
		}
		var raw json.RawMessage
		if err := c.do(cmd.Context(), http.MethodGet, "/v1/nodes", nil, nil, &raw); err != nil {
			return err
		}
		var l nodeList
		if printed, err := rawOut(raw, &l); printed || err != nil {
			return err
		}
		rows := [][]string{}
		for i := range l.Nodes {
			n := &l.Nodes[i]
			g, words := nodeState(n)
			on := 0
			for _, w := range n.Work {
				if w.Running {
					on++
				}
			}
			runs := fmt.Sprint(on)
			if n.Server {
				words, runs = "ready, the server's own machine", "-"
			} else if n.Blocked != nil {
				words += ", " + n.Blocked.way() + " is blocked"
			}
			rows = append(rows, []string{stdout.glyph(g) + " " + n.Name, words, firstNonEmpty(viaWord(n.Via), "-"), firstNonEmpty(n.Arch, "-"), firstNonEmpty(n.Version, "-"), n.forWhat(), runs, stdout.paint(rDim, n.ID)})
		}
		table(stdout, []string{"NODE", "STATE", "VIA", "ARCH", "VERSION", "FOR", "RUNNING", "ID"}, rows)
		for _, j := range l.Joining {
			about := stdout.paint(rDim, stdout.dot()+firstNonEmpty(j.Name, "any name")+stdout.dot()+"until "+j.ExpiresAt.Local().Format("15:04")+stdout.dot()+j.ID)
			if b := j.Blocked; b != nil && b.Switches {
				stdout.step("open", gActive, b.next()+about)
				continue
			} else if b != nil {
				stdout.step("open", gWarn, b.way()+" does not get through to "+b.who()+about)
				stdout.note("", upperFirst(b.Reason)+". Open the way, or use HTTP instead: kild nodes set "+j.ID+" --via http")
				continue
			}
			stdout.step("open", gActive, "A join command nobody ran yet"+about)
		}
		if l.Listener.Error != "" {
			stdout.step("address", gFail, l.Listener.Error)
		} else if l.Listener.Open && l.Listener.Warning != "" {
			stdout.step("address", gWarn, l.Listener.Warning)
		}
		if len(l.Nodes) == 1 && l.Adding {
			stdout.note("", "Add a machine with: kild nodes add")
		}
		return nil
	}
	show := func(cmd *cobra.Command, ref string) error {
		c, err := newClient(cmd, true)
		if err != nil {
			return err
		}
		return showNode(cmd.Context(), c, http.MethodGet, nodePath(ref, ""), nil, nil)
	}

	n := &cobra.Command{
		Use: "nodes", Aliases: []string{"node"},
		Short: "Machines of this Kild: add, drain, remove",
		Long: `Adds machines to a Kild and looks after them (instance admins). Nodes run
services, databases, sandboxes, coding tasks and dev boxes, and build images when
you let them (kild nodes role). All machines share one private network.

The node opens the connection to the server, so it needs no open port. You pick
how it connects, with --via. tcp is faster and best for moving built images; the
server listens for it on cluster.listen.default (:7443). http is slower and goes
to the dashboard's own https:// address, so it works behind Cloudflare Tunnel or
a reverse proxy, with no port open on either side. tailscale is tcp over the
tailnet that both machines are on (kild nodes tailnet).`,
		Example: `  kild nodes
  kild nodes add --via tcp
  kild nodes show berlin-1
  kild nodes role berlin-1 both
  kild nodes set berlin-1 --via http
  kild nodes drain berlin-1
  kild nodes emulation berlin-1 add amd64
  kild nodes remove berlin-1`,
	}
	root.AddCommand(noun(n, nil, list, show, nil))
	ls := &cobra.Command{Use: "list", Aliases: []string{"ls"}, Short: "List nodes", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return list(cmd, "") }}
	sh := &cobra.Command{Use: "show <node>", Short: "A node's state, checks and what runs there", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error { return show(cmd, args[0]) }}

	rename := &cobra.Command{Use: "rename <node> <new name>", Short: "Rename a node", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := newClient(cmd, true)
		if err != nil {
			return err
		}
		return changeNode(cmd.Context(), c, args[0], map[string]any{"name": args[1]}, "kild nodes rename "+quoteArg(args[0])+" "+quoteArg(args[1]))
	}}
	simple := func(verb, short string) *cobra.Command {
		return &cobra.Command{Use: verb + " <node>", Short: short, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			return nodeAction(cmd, http.MethodPost, nodePath(args[0], verb), nil, nil)
		}}
	}

	var force, cancel bool
	drain := &cobra.Command{
		Use: "drain <node>", Short: "Move work away, so the machine can be switched off",
		Long: `Closes the node for new work and pauses sandboxes nobody uses, memory and files
kept. Services without a volume start on other nodes first, then stop here. A
service with a volume stays until you move it (kild volumes move). Sandboxes in use are waited for, up to cluster.drain.timeout; after that the node
asks: --force pauses them too and moves services with their data, --cancel goes back. The node stays closed for new
work until kild nodes uncordon.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			q, again := url.Values{}, "kild nodes drain "+args[0]
			if cancel {
				return showNode(cmd.Context(), c, http.MethodPost, nodePath(args[0], "drain"), url.Values{"cancel": {"true"}}, nil)
			}
			if force {
				q.Set("force", "true")
				again += " --force"
			}
			if _, err := nodeConfirm(cmd.Context(), c, http.MethodPost, nodePath(args[0], "drain"), q, nil, "Drain "+args[0]+"?", "Yes, move work away", again); err != nil {
				return err
			}
			q.Set("confirm", "true")
			return showNode(cmd.Context(), c, http.MethodPost, nodePath(args[0], "drain"), q, nil)
		},
	}
	drain.Flags().BoolVar(&force, "force", false, "now: pause sandboxes in use too, and move services with their data")
	drain.Flags().BoolVar(&cancel, "cancel", false, "end the drain and go back to how the node was")
	drain.MarkFlagsMutuallyExclusive("force", "cancel")

	var leaveWork bool
	remove := &cobra.Command{
		Use: "remove <node>", Aliases: []string{"rm"}, Short: "Remove a node and delete what is on it",
		Long: `Services without a volume start on other nodes first. Then the sandboxes, snapshots
and dev boxes on the node are deleted, and its certificate stops working. A node
with a volume, or with a copy of one that may hold data nothing else has, is
refused: move or delete that first (kild nodes where, kild volumes move). On a node nobody can reach nothing can be stopped: what was on it
is marked lost, and kild says what may still run there.

--leave-work does the same with a connected node, for one that is broken or that
you no longer trust: it does not wait for the machine to delete anything.

While a deployment that no other node can take is on its way to the node, the
removal is refused and nothing changes: cancel that deployment or wait for it
(kild service <service> deployments abort), then remove the node.`,
		Example: `  kild nodes remove berlin-1
  kild nodes remove berlin-1 --leave-work`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var n nodeView
			if err := c.do(cmd.Context(), http.MethodGet, nodePath(args[0], ""), nil, nil, &n); err != nil {
				return err
			}
			work, again := "delete", "kild nodes remove "+n.Name
			// joining: it never connected, so there is nobody to ask.
			if leaveWork || n.State == "unreachable" || n.State == "joining" && n.Stale {
				work = "leave"
			}
			if leaveWork {
				again += " --leave-work"
			}
			if !n.Server { // the server says why that one stays
				for _, w := range n.Work {
					stderr.step("", gNone, w.Name+stderr.paint(rDim, stderr.dot()+w.Kind+stderr.dot()+w.State))
				}
				what := "removing node " + n.Name + " and deleting the sandboxes, snapshots and dev boxes on it"
				if work == "leave" {
					what = "removing node " + n.Name + " without stopping anything there: what runs on it goes on, and Kild marks it lost"
				}
				if err := confirmDanger(what, n.Name, again); err != nil {
					return err
				}
			}
			sp := stderr.spin("remove", "Removing "+n.Name+"…")
			var out struct {
				Left string `json:"left"`
			}
			// What was agreed to is what is sent: a node that comes or goes meanwhile changes nothing silently.
			if err := c.do(cmd.Context(), http.MethodDelete, nodePath(n.ID, ""), url.Values{"confirm": {n.Name}, "work": {work}}, nil, &out); err != nil {
				sp.end(gFail, "")
				return err
			}
			sp.end(gOK, "Removed "+n.Name)
			if flagJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
			}
			if out.Left != "" {
				stderr.step("", gWarn, out.Left)
			}
			if n.Via == "tailscale" {
				stderr.note("", "That machine is still on the tailnet. To take it off that too, run there: sudo tailscale logout")
			}
			return nil
		},
	}
	remove.Flags().BoolVar(&leaveWork, "leave-work", false, "stop nothing on the machine, even if it is connected; its sandboxes are marked lost")

	for _, c := range []*cobra.Command{ls, sh, nodeAddCommand(), rename, nodeSetCommand(), nodeRoleCommand(), nodeMemoryCommand(), nodeSwapCommand(), nodeWhereCommand(), nodeMatchCommand(), simple("cordon", "Stop new work on a node; what runs there stays"), simple("uncordon", "Allow new work on a node again"),
		drain, remove, simple("check", "Look again at what a node has installed"), simple("update", "Update a node to the server's version"), meshCommand(), nodeEmulationCommand(), nodeTailnetCommand()} {
		n.AddCommand(verb(c))
	}
}

// nodeTailnetCommand lists the machines of the tailnet that Add a node offers (D463).
func nodeTailnetCommand() *cobra.Command {
	return &cobra.Command{
		Use: "tailnet", Short: "Machines of this server's tailnet that could become nodes",
		Long: `Asks the server's own Tailscale for the Linux machines of its tailnet that are no
nodes yet, those that are online first. Add one over Tailscale with
kild nodes add <name> --via tailscale: no port has to be open for that.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var l nodeList
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/nodes", url.Values{"fresh": {"true"}}, nil, &l); err != nil {
				return err
			}
			if l.Listener.Tailscale == nil {
				return &cliError{What: "The server does not list the machines of its tailnet", Why: "It is older than this CLI (" + versionString() + ").",
					Fix: "Update Kild on the server, then run this again.", Code: "server_too_old"}
			}
			var t struct {
				State    string `json:"state"`
				Address  string `json:"address"`
				Name     string `json:"name"`
				Problem  string `json:"problem"`
				Machines []struct {
					Name    string `json:"name"`
					Node    string `json:"node"`
					Address string `json:"address"`
					Online  bool   `json:"online"`
				} `json:"machines"`
			}
			if printed, err := rawOut(l.Listener.Tailscale, &t); printed || err != nil {
				return err
			}
			if t.Problem != "" {
				stdout.step("tailnet", gWarn, t.Problem)
			}
			if t.State != "up" {
				return nil
			}
			stdout.step("server", gInfo, firstNonEmpty(t.Name, t.Address)+stdout.paint(rDim, stdout.dot()+t.Address))
			if len(t.Machines) == 0 {
				stdout.note("", "Every Linux machine of the tailnet is a node already, or there is no other one")
				return nil
			}
			rows := [][]string{}
			for _, m := range t.Machines {
				g, words := gOK, "online"
				if !m.Online {
					g, words = gNone, "offline"
				}
				rows = append(rows, []string{stdout.glyph(g) + " " + m.Name, words, m.Address})
			}
			table(stdout, []string{"MACHINE", "STATE", "ADDRESS"}, rows)
			if t.Problem == "" {
				stdout.note("", "Make one a node: kild nodes add "+t.Machines[0].Node+" --via tailscale")
			}
			return nil
		},
	}
}

func nodeAddCommand() *cobra.Command {
	var replace, role string
	var noWait, signIn bool
	var how nodeVia
	add := &cobra.Command{
		Use: "add [name]", Short: "Make the command that adds a machine",
		Long: `Prints one command to run on the new machine: it installs Kild's agent there and
joins. It works once and for cluster.join.ttl (1 hour). On a terminal, kild then
waits and shows the machine's progress; stop with Ctrl+C, the command keeps working.

--via says how the machine connects, and it keeps to that. tcp is faster and best
for moving built images. http is slower and works without an open port. tailscale
is tcp over the tailnet both machines are on, with no port to open. Left out, it
is tailscale where machines of the tailnet could become nodes (kild nodes
tailnet), http where this Kild is reached through a tunnel or proxy, and tcp
otherwise. Behind one, tcp needs --at: an address of this server that the machine
reaches directly.

--sign-in is for a machine that is on no tailnet yet: the command brings it there,
with a key that Tailscale makes for it. The key works for one machine and no longer
than the command; whoever has the command can use it. Without --sign-in the machine
shows a link to sign in with.

--role says what the machine is for: services, builds or both. ` + buildsSee + `.
On a terminal kild asks. Elsewhere a machine without --role is for services only.`,
		Example: `  kild nodes add
  kild nodes add berlin-1 --via http
  kild nodes add berlin-1 --via tailscale
  kild nodes add berlin-1 --sign-in   # over Tailscale, and onto the tailnet first
  kild nodes add builder-1 --role builds
  kild nodes add --via tcp --at 192.168.1.5 --keep
  kild nodes add --replace berlin-1   # the machine takes that node's place`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			body := map[string]any{}
			if len(args) == 1 {
				body["name"] = args[0]
			}
			if replace != "" {
				body["replace"] = replace
			}
			if err := how.into(body, "kild nodes add"); err != nil {
				return err
			}
			if signIn {
				if how.via != "" && how.via != "tailscale" || how.at != "" {
					return &cliError{What: "--sign-in is for a node over Tailscale", Why: "It brings the new machine onto the tailnet.", Fix: "Leave --via and --at out:", Cmd: "kild nodes add --sign-in", Code: "usage"}
				}
				body["via"], body["signIn"] = "tailscale", true
			}
			if role != "" {
				if body["role"], err = nodeRole(role); err != nil {
					return err
				}
			} else if replace == "" && interactive() { // one that takes a place is for what that was for
				if body["role"], err = pickRole("What is the new machine for?"); err != nil {
					return err
				}
			}
			var raw json.RawMessage
			if err := withAddress(cmd.Context(), c, body, func() error {
				return c.do(cmd.Context(), http.MethodPost, "/v1/nodes/join-tokens", nil, body, &raw)
			}); err != nil {
				return err
			}
			var j struct {
				ID        string    `json:"id"`
				Via       string    `json:"via"`
				Command   string    `json:"command"`
				Rejoin    string    `json:"rejoin"`
				ExpiresAt time.Time `json:"expiresAt"`
				SignIn    bool      `json:"signIn"`
				Problem   string    `json:"signInProblem"`
				Ways      []struct {
					Via     string `json:"via"`
					Command string `json:"command"`
					Problem string `json:"problem"`
				} `json:"ways"`
				Listener nodeListener `json:"listener"`
			}
			if printed, err := rawOut(raw, &j); printed || err != nil {
				return err
			}
			stderr.step("run", gActive, "On the new machine, as root or with sudo. It installs Kild's agent and joins; it works once, until "+j.ExpiresAt.Local().Format("15:04"))
			stdout.printf("\n%s\n\n", j.Command) // plain and unwrapped, to copy or pipe
			if j.SignIn {
				stderr.note("", "It connects over Tailscale, and is signed in to the tailnet with a key that is in the command: only show it to who may bring a machine there")
			} else {
				stderr.note("", viaWords[j.Via])
			}
			if j.Problem != "" {
				stderr.step("tailnet", gWarn, "The machine has to sign in by itself: "+j.Problem)
			}
			if body["role"] == nil && replace == "" {
				stderr.note("", "It will run services and build nothing. To let it build images too: kild nodes add --role both")
			}
			stderr.note("", "Kild is installed there already? "+j.Rejoin)
			if j.Listener.Warning != "" {
				stderr.step("address", gWarn, j.Listener.Warning)
			}
			http := ""
			for _, w := range j.Ways {
				if w.Via == "http" {
					http = w.Command
				}
				if w.Via == "tailscale" && w.Via == j.Via && w.Problem != "" && j.Problem == "" {
					stderr.step("tailnet", gWarn, w.Problem)
				}
			}
			if noWait || !stderr.tty {
				return nil
			}
			return waitJoin(cmd.Context(), c, j.ID, http, j.ExpiresAt)
		},
	}
	how.flags(add)
	add.Flags().BoolVar(&signIn, "sign-in", false, "for Tailscale: the command also brings the machine onto the tailnet, with a key made for it")
	add.Flags().StringVar(&role, "role", "", "what the machine is for: services, builds or both")
	add.Flags().StringVar(&replace, "replace", "", "a node whose place the machine takes, with its name: after a new disk or a restored backup")
	add.Flags().BoolVar(&noWait, "no-wait", false, "only print the command")
	return add
}

// nodeVia is how a machine connects, as flags. --server is taken: it says which
// Kild a command talks to.
type nodeVia struct {
	via, at string
	keep    bool
}

var viaWords = map[string]string{
	"tcp":       "It connects over TCP: faster, best for moving built images. The other way: kild nodes add --via http",
	"http":      "It connects over HTTP: slower, works without an open port. The other way: kild nodes add --via tcp",
	"tailscale": "It connects over Tailscale, which has to be signed in to this server's tailnet there. Another way: kild nodes add --via tcp, or --via http",
}

func (v *nodeVia) flags(c *cobra.Command) {
	c.Flags().StringVar(&v.via, "via", "", "how the machine connects: tcp (faster, best for moving built images), http (slower, works without an open port) or tailscale (tcp over the tailnet both are on)")
	c.Flags().StringVar(&v.at, "at", "", "for tcp: an address of the Kild server that the machine reaches directly, such as its LAN, Tailscale or public IP")
	c.Flags().BoolVar(&v.keep, "keep", false, "use --at for the next nodes too (the setting cluster.advertise)")
}

// into puts them into a request for the command named.
func (v *nodeVia) into(body map[string]any, command string) error {
	if v.keep && v.at == "" {
		return &cliError{What: "--keep needs --at", Why: "It keeps the address that --at names for the next nodes.", Fix: "Name the address:", Cmd: command + " --via tcp --at <address> --keep", Code: "usage"}
	}
	if v.via != "" {
		body["via"] = v.via
	}
	if v.at != "" {
		body["server"], body["keep"] = v.at, v.keep
	}
	return nil
}

// withAddress runs do, which sends body. Where TCP needs an address of the server
// that Kild does not know, somebody at a terminal is asked for it.
func withAddress(ctx context.Context, c *apiClient, body map[string]any, do func() error) error {
	err := do()
	var ce *cliError
	if !errors.As(err, &ce) || ce.Code != "address_needed" || !interactive() {
		return err
	}
	var l nodeList
	if err := c.do(ctx, http.MethodGet, "/v1/nodes", nil, nil, &l); err != nil {
		return err
	}
	kinds := map[string]string{"lan": "in its network", "tailscale": "Tailscale", "public": "public"}
	list := []choice{}
	for _, a := range l.Listener.Own {
		list = append(list, choice{key: a.Address, label: a.Address, hint: kinds[a.Kind]})
	}
	at := ""
	if len(list) > 0 {
		picked, err := pick("tcp", "Which address of the server does that machine reach directly?", append(list, choice{label: "Another one"}))
		if err != nil {
			return err
		}
		at = picked.key
	}
	if at == "" {
		if err := ask("tcp", "An address of the server that machine reaches directly", "203.0.113.7", &at, false, func(s string) error {
			if strings.TrimSpace(s) == "" {
				return errors.New("a host name or an IP address")
			}
			return nil
		}); err != nil {
			return err
		}
	}
	keep, err := confirm("tcp", "Use it for the next nodes too?", false)
	if err != nil {
		return err
	}
	body["via"], body["server"], body["keep"] = "tcp", strings.TrimSpace(at), keep
	return do()
}

func nodeAction(cmd *cobra.Command, method, path string, q url.Values, body any) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	return showNode(cmd.Context(), c, method, path, q, body)
}

// nodeConfirm asks before something that somebody has to know of: the server's own answer says what. done: there was nothing, so it has happened already.
func nodeConfirm(ctx context.Context, c *apiClient, method, path string, q url.Values, body any, title, yes, again string) (done bool, err error) {
	if flagYes {
		return false, nil
	}
	err = c.do(ctx, method, path, q, body, nil)
	if err == nil {
		return true, nil
	}
	return false, askServer(err, title, yes, again)
}

// askServer asks what the server wants to have confirmed: nil after a yes. Another error stays as it is.
func askServer(err error, title, yes, again string) error {
	var ce *cliError
	if !errors.As(err, &ce) || ce.Code != "confirmation_required" {
		return err
	}
	why, _, _ := strings.Cut(ce.Why, " Repeat the request with ?confirm=true")
	if !interactive() {
		return &cliError{What: "This needs confirmation", Why: why, Fix: "Run it again with --yes once you are sure:", Cmd: again + " --yes", Code: "confirmation_required"}
	}
	stderr.step("", gWarn, why)
	picked, err := pick("", title, []choice{{key: "yes", label: yes}, {key: "no", label: "No"}})
	if err != nil {
		return err
	}
	if picked.key != "yes" {
		return &cliError{What: "Nothing changed", Code: "cancelled"}
	}
	return nil
}

func showNode(ctx context.Context, c *apiClient, method, path string, q url.Values, body any) error {
	var raw json.RawMessage
	if err := c.do(ctx, method, path, q, body, &raw); err != nil {
		return err
	}
	return printNode(raw)
}

func printNode(raw json.RawMessage) error {
	var n nodeView
	if printed, err := rawOut(raw, &n); printed || err != nil {
		return err
	}
	g, words := nodeState(&n)
	stdout.step(n.Name, g, words+stdout.paint(rDim, stdout.dot()+n.ID))
	if n.Detail != "" {
		stdout.note("", n.Detail)
	}
	if n.Drain != nil && !n.Drain.Done {
		if n.Drain.Asks {
			stdout.step("drain", gWarn, "Sandboxes in use or services with a volume are still there. Pause and move them now: kild nodes drain "+n.Name+" --force; or go back: kild nodes drain "+n.Name+" --cancel")
		} else {
			stdout.step("drain", gActive, "Waits for sandboxes in use and services with a volume until "+n.Drain.AsksAt.Local().Format("Jan 2 15:04")+", then asks")
		}
	}
	if n.Blocked != nil {
		n.Blocked.opens(stdout)
	}
	facts := []string{}
	at := n.Address
	if n.Via != "" {
		at = strings.TrimSpace(at + " over " + viaWord(n.Via))
	}
	for _, f := range []string{n.OS, n.Arch, "kild " + firstNonEmpty(n.Version, "of an unknown version"), at} {
		if f != "" {
			facts = append(facts, f)
		}
	}
	stdout.step("machine", gNone, strings.Join(facts, stdout.dot()))
	n.printRole()
	if u := n.Usage.String(); u != "" {
		if n.Stale && !n.Server {
			u += " (its last answer)"
		}
		stdout.step("load", gNone, u)
	}
	if n.Region != "" {
		stdout.step("region", gNone, n.Region)
	}
	if len(n.Labels) > 0 {
		stdout.step("labels", gNone, strings.Join(n.Labels, ", "))
	}
	if n.Public && !n.Server {
		at := "at the address its connection comes from"
		if len(n.PublicAddresses) > 0 {
			at = "at " + strings.Join(n.PublicAddresses, ", ")
		} else if n.Via == "http" || n.Via == "tailscale" {
			at = "and Kild does not know at which address: kild nodes set " + n.Name + " --address <public IP>"
		}
		stdout.step("public", gNone, "Serves public traffic, "+at)
	}
	if n.CarriesPorts != nil && !n.Server {
		switch {
		case !*n.CarriesPorts && n.Role != "builds":
			stdout.step("ports", gNone, "Carries no ports of services on other machines"+stdout.paint(rDim, stdout.dot()+"to let it: kild nodes set "+n.Name+" --carries-ports on"))
		case n.PortName != "":
			stdout.step("ports", gNone, "People connect to ports here by "+n.PortName)
		}
		for _, p := range n.Ports {
			stdout.step("port", gNone, fmt.Sprintf("%s %d of %s", strings.ToUpper(p.Kind), p.Port, p.Name)+stdout.paint(rDim, stdout.dot()+firstNonEmpty(portStates[p.State].words, p.State)))
		}
	}
	for _, ck := range n.Checks {
		if ck.OK {
			stdout.step("", gOK, ck.Name+stdout.paint(rDim, stdout.dot()+ck.Detail))
			continue
		}
		stdout.step("", gFail, ck.Name+": "+firstNonEmpty(ck.Fix, ck.Detail))
		if ck.Command != "" {
			stdout.printf("    %s\n", stdout.paint(rAccent, ck.Command))
		}
	}
	for _, w := range n.Warnings {
		stdout.step("", gWarn, w)
	}
	for _, w := range n.Work {
		state := w.State
		if w.InUse {
			state += ", in use"
		}
		stdout.step("runs", gNone, w.Name+stdout.paint(rDim, stdout.dot()+w.Kind+stdout.dot()+state))
	}
	return nil
}

// waitJoin follows a join command until the machine that ran it is ready. viaHTTP
// is the same command for the other way, "" when there is none.
func waitJoin(ctx context.Context, c *apiClient, id, viaHTTP string, until time.Time) error {
	const poll = time.Second
	waiting := "Waiting for the machine to run it (Ctrl+C stops waiting; the command keeps working)…"
	sp := stderr.spin("wait", waiting)
	node, told := "", false
	for time.Now().Before(until.Add(time.Minute)) {
		select {
		case <-ctx.Done():
			sp.end(gNone, "")
			return nil
		case <-time.After(poll):
		}
		if node == "" {
			var t struct {
				NodeID  string       `json:"nodeId"`
				Blocked *nodeBlocked `json:"blocked"`
			}
			at := "/v1/nodes/join-tokens/" + url.PathEscape(id)
			if err := c.do(ctx, http.MethodGet, at, nil, nil, &t); err != nil {
				sp.end(gFail, "")
				return err
			}
			if node = t.NodeID; node != "" || t.Blocked == nil || told {
				continue
			}
			told = true
			sp.end(gWarn, t.Blocked.way()+" does not get through to "+t.Blocked.who())
			if err := t.Blocked.offer(ctx, c, at, viaHTTP); err != nil {
				return err
			}
			sp = stderr.spin("wait", waiting)
			continue
		}
		var n nodeView
		if err := c.do(ctx, http.MethodGet, nodePath(node, ""), nil, nil, &n); err != nil {
			sp.end(gFail, "")
			return err
		}
		for _, s := range n.Steps {
			switch s.State {
			case "running":
				sp.set(n.Name + ": " + s.Title + "…")
			case "failed":
				sp.end(gWarn, n.Name+" joined and is not ready yet")
				return showNode(ctx, c, http.MethodGet, nodePath(node, ""), nil, nil)
			}
		}
		if n.State == "ready" {
			sp.end(gOK, n.Name+" is ready, over "+viaWord(n.Via)+stderr.paint(rDim, stderr.dot()+n.Usage.String()))
			for _, w := range n.Warnings {
				stderr.step("", gWarn, w)
			}
			return nil
		}
	}
	sp.end(gNone, "")
	return &cliError{What: "Nobody ran the command in time", Why: "It worked until " + until.Local().Format("15:04") + ".", Fix: "Make a new one:", Cmd: "kild nodes add", Code: "expired"}
}

// next is what happens once somebody picked a way for a machine that does not get through.
func (b *nodeBlocked) next() string {
	via := b.way()
	if b.Switches {
		via = "HTTP"
	}
	switch who := firstNonEmpty(b.Hostname, "The machine"); {
	case !b.Waits:
		return "Run the same command on " + firstNonEmpty(b.Hostname, "that machine") + " again: it uses " + via + " then"
	case b.Switches:
		return who + " goes on over HTTP within a few seconds"
	default:
		return who + " keeps trying " + via
	}
}

// offer says why TCP does not get through to a machine that joins, and what to do:
// one that waits goes on over HTTP by itself, another needs the other command.
func (b *nodeBlocked) offer(ctx context.Context, c *apiClient, token, viaHTTP string) error {
	stderr.note("", upperFirst(b.Reason)+".")
	b.opens(stderr)
	switch {
	case viaHTTP == "":
	case !b.Waits:
		stderr.note("", "Or run this there instead. It uses HTTP, which is slower and needs no open port:")
		stdout.printf("\n%s\n\n", viaHTTP)
	case interactive():
		picked, err := pick("way", "How should it connect?", []choice{{"tcp", "Keep trying " + b.way(), "once the way is open it goes on"}, {"http", "Use HTTP instead", "slower, works without an open port"}})
		if err != nil {
			return err
		}
		if picked.key == "http" {
			return c.do(ctx, http.MethodPatch, token, nil, map[string]string{"via": "http"}, nil)
		}
	}
	return nil
}
