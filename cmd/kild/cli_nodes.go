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

type nodeView struct {
	ID       string     `json:"id"`
	Name     string     `json:"name"`
	Server   bool       `json:"server"`
	State    string     `json:"state"`
	Detail   string     `json:"detail"`
	Version  string     `json:"version"`
	Arch     string     `json:"arch"`
	OS       string     `json:"os"`
	Address  string     `json:"address"`
	JoinedAt *time.Time `json:"joinedAt"`
	LastSeen *time.Time `json:"lastSeen"`
	Stale    bool       `json:"stale"`
	Usage    *nodeUsage `json:"usage"`
	Drain    *struct {
		AsksAt time.Time `json:"asksAt"`
		Asks   bool      `json:"asks"`
		Done   bool      `json:"done"`
	} `json:"drain"`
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
	Work            []struct {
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
}

type nodeList struct {
	Nodes    []nodeView   `json:"nodes"`
	Listener nodeListener `json:"listener"`
	Joining  []struct {
		ID        string    `json:"id"`
		Name      string    `json:"name"`
		ExpiresAt time.Time `json:"expiresAt"`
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
			}
			rows = append(rows, []string{stdout.glyph(g) + " " + n.Name, words, firstNonEmpty(n.Arch, "-"), firstNonEmpty(n.Version, "-"), runs, stdout.paint(rDim, n.ID)})
		}
		table(stdout, []string{"NODE", "STATE", "ARCH", "VERSION", "RUNNING", "ID"}, rows)
		for _, j := range l.Joining {
			stdout.step("open", gActive, "A join command nobody ran yet"+stdout.paint(rDim, stdout.dot()+firstNonEmpty(j.Name, "any name")+stdout.dot()+"until "+j.ExpiresAt.Local().Format("15:04")+stdout.dot()+j.ID))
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
services, databases, sandboxes, coding tasks and dev boxes. All machines share
one private network.

The node opens the connection to the server, so it needs no open port. The
server listens on cluster.listen.default (:7443) from the first kild nodes add.`,
		Example: `  kild nodes
  kild nodes add
  kild nodes show berlin-1
  kild nodes drain berlin-1
  kild nodes emulation berlin-1 add amd64
  kild nodes remove berlin-1`,
	}
	root.AddCommand(noun(n, nil, list, show, nil))
	ls := &cobra.Command{Use: "list", Aliases: []string{"ls"}, Short: "List nodes", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return list(cmd, "") }}
	sh := &cobra.Command{Use: "show <node>", Short: "A node's state, checks and what runs there", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error { return show(cmd, args[0]) }}

	var replace string
	var noWait bool
	add := &cobra.Command{
		Use: "add [name]", Short: "Make the command that adds a machine",
		Long: `Prints one command to run on the new machine: it installs Kild's agent there and
joins. It works once and for cluster.join.ttl (1 hour). On a terminal, kild then
waits and shows the machine's progress; stop with Ctrl+C, the command keeps working.`,
		Example: `  kild nodes add
  kild nodes add berlin-1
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
			var raw json.RawMessage
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/nodes/join-tokens", nil, body, &raw); err != nil {
				return err
			}
			var j struct {
				ID        string       `json:"id"`
				Command   string       `json:"command"`
				Rejoin    string       `json:"rejoin"`
				ExpiresAt time.Time    `json:"expiresAt"`
				Listener  nodeListener `json:"listener"`
			}
			if printed, err := rawOut(raw, &j); printed || err != nil {
				return err
			}
			stderr.step("run", gActive, "On the new machine, as root or with sudo. It installs Kild's agent and joins; it works once, until "+j.ExpiresAt.Local().Format("15:04"))
			stdout.printf("\n%s\n\n", j.Command) // plain and unwrapped, to copy or pipe
			stderr.note("", "Kild is installed there already? "+j.Rejoin)
			if j.Listener.Warning != "" {
				stderr.step("address", gWarn, j.Listener.Warning)
			}
			if noWait || !stderr.tty {
				return nil
			}
			return waitJoin(cmd.Context(), c, j.ID, j.ExpiresAt)
		},
	}
	add.Flags().StringVar(&replace, "replace", "", "a node whose place the machine takes, with its name: after a new disk or a restored backup")
	add.Flags().BoolVar(&noWait, "no-wait", false, "only print the command")

	rename := &cobra.Command{Use: "rename <node> <new name>", Short: "Rename a node", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		return nodeAction(cmd, http.MethodPatch, nodePath(args[0], ""), nil, map[string]string{"name": args[1]})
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
			if _, err := nodeConfirm(cmd.Context(), c, http.MethodPost, nodePath(args[0], "drain"), q, "Drain "+args[0]+"?", "Yes, move work away", again); err != nil {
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
you no longer trust: it does not wait for the machine to delete anything.`,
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
			return nil
		},
	}
	remove.Flags().BoolVar(&leaveWork, "leave-work", false, "stop nothing on the machine, even if it is connected; its sandboxes are marked lost")

	for _, c := range []*cobra.Command{ls, sh, add, rename, nodeSetCommand(), nodeWhereCommand(), simple("cordon", "Stop new work on a node; what runs there stays"), simple("uncordon", "Allow new work on a node again"),
		drain, remove, simple("check", "Look again at what a node has installed"), simple("update", "Update a node to the server's version"), meshCommand(), nodeEmulationCommand()} {
		n.AddCommand(verb(c))
	}
}

func nodeAction(cmd *cobra.Command, method, path string, q url.Values, body any) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	return showNode(cmd.Context(), c, method, path, q, body)
}

// nodeConfirm asks before something that stops work: the server's own answer names what stops. done: nothing did, so it has happened already.
func nodeConfirm(ctx context.Context, c *apiClient, method, path string, q url.Values, title, yes, again string) (done bool, err error) {
	if flagYes {
		return false, nil
	}
	err = c.do(ctx, method, path, q, nil, nil)
	var ce *cliError
	if !errors.As(err, &ce) || ce.Code != "confirmation_required" {
		return err == nil, err
	}
	why, _, _ := strings.Cut(ce.Why, " Repeat the request with ?confirm=true")
	if !interactive() {
		return false, &cliError{What: "This needs confirmation", Why: why, Fix: "Run it again with --yes once you are sure:", Cmd: again + " --yes", Code: "confirmation_required"}
	}
	stderr.step("", gWarn, why)
	picked, err := pick("", title, []choice{{key: "yes", label: yes}, {key: "no", label: "No"}})
	if err != nil {
		return false, err
	}
	if picked.key != "yes" {
		return false, &cliError{What: "Nothing changed", Code: "cancelled"}
	}
	return false, nil
}

func showNode(ctx context.Context, c *apiClient, method, path string, q url.Values, body any) error {
	var raw json.RawMessage
	if err := c.do(ctx, method, path, q, body, &raw); err != nil {
		return err
	}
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
	facts := []string{}
	for _, f := range []string{n.OS, n.Arch, "kild " + firstNonEmpty(n.Version, "of an unknown version"), n.Address} {
		if f != "" {
			facts = append(facts, f)
		}
	}
	stdout.step("machine", gNone, strings.Join(facts, stdout.dot()))
	if u := n.Usage.String(); u != "" {
		if n.Stale && !n.Server {
			u += " (its last answer)"
		}
		stdout.step("load", gNone, u)
	}
	if n.Region != "" {
		stdout.step("region", gNone, n.Region)
	}
	if n.Public && !n.Server {
		at := "at the address its connection comes from"
		if len(n.PublicAddresses) > 0 {
			at = "at " + strings.Join(n.PublicAddresses, ", ")
		}
		stdout.step("public", gNone, "Serves public traffic, "+at)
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

// waitJoin follows a join command until the machine that ran it is ready.
func waitJoin(ctx context.Context, c *apiClient, id string, until time.Time) error {
	const poll = time.Second
	sp := stderr.spin("wait", "Waiting for the machine to run it (Ctrl+C stops waiting; the command keeps working)…")
	node := ""
	for time.Now().Before(until.Add(time.Minute)) {
		select {
		case <-ctx.Done():
			sp.end(gNone, "")
			return nil
		case <-time.After(poll):
		}
		if node == "" {
			var t struct {
				NodeID string `json:"nodeId"`
			}
			if err := c.do(ctx, http.MethodGet, "/v1/nodes/join-tokens/"+url.PathEscape(id), nil, nil, &t); err != nil {
				sp.end(gFail, "")
				return err
			}
			node = t.NodeID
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
			sp.end(gOK, n.Name+" is ready"+stderr.paint(rDim, stderr.dot()+n.Usage.String()))
			return nil
		}
	}
	sp.end(gNone, "")
	return &cliError{What: "Nobody ran the command in time", Why: "It worked until " + until.Local().Format("15:04") + ".", Fix: "Make a new one:", Cmd: "kild nodes add", Code: "expired"}
}
