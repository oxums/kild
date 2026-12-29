package main

// kild nodes mesh: the network between nodes (core/api/ops_mesh.go, D353).

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

type meshPath struct {
	AName       string  `json:"aName"`
	BName       string  `json:"bName"`
	State       string  `json:"state"`
	Via         string  `json:"via"`
	LatencyMs   float64 `json:"latencyMs"`
	Reason      string  `json:"reason"`
	Fix         string  `json:"fix"`
	Command     string  `json:"command"`
	On          string  `json:"on"`
	PreferRelay bool    `json:"preferRelay"`
}

type meshMove struct {
	NodeName      string `json:"nodeName"`
	EnvironmentID string `json:"environmentId"`
	From          string `json:"from"`
	To            string `json:"to"`
}

type meshView struct {
	On      bool   `json:"on"`
	Enabled bool   `json:"enabled"`
	Problem string `json:"problem"`
	Members []struct {
		Name      string `json:"name"`
		Connected bool   `json:"connected"`
		Address   string `json:"address"`
		Port      int    `json:"port"`
		Networks  int    `json:"networks"`
		Refused   uint64 `json:"refused"`
		Problem   string `json:"problem"`
		Fix       string `json:"fix"`
		Command   string `json:"command"`
	} `json:"members"`
	Total  int        `json:"total"`
	Direct int        `json:"direct"`
	Paths  []meshPath `json:"paths"`
	Listed bool       `json:"listed"`
	Moves  []meshMove `json:"moves"`
	Pool   struct {
		Ranges []string `json:"ranges"`
		Total  int      `json:"total"`
		Used   int      `json:"used"`
		IPv6   string   `json:"ipv6"`
	} `json:"pool"`
}

// latency is a round trip in few characters.
func latency(ms float64) string {
	switch {
	case ms <= 0:
		return "-"
	case ms < 1:
		return "<1 ms"
	case ms < 1000:
		return fmt.Sprintf("%.0f ms", ms)
	}
	return fmt.Sprintf("%.1f s", ms/1000)
}

func (p *meshPath) words() (glyph, string) {
	switch p.State {
	case "direct":
		return gOK, "direct"
	case "carried":
		return gInfo, "over " + strings.ToUpper(p.Via)
	case "relayed":
		if p.PreferRelay {
			return gInfo, "through the server, as you chose"
		}
		return gInfo, "through the server"
	case "down":
		return gFail, "cannot talk"
	case "starting":
		return gActive, "looking for a way"
	}
	return gNone, "not known: a machine is away"
}

// explain says why a path is not direct, and the command that changes it.
func (p *meshPath) explain() {
	if p.Reason == "" && p.Command == "" {
		return
	}
	g, _ := p.words()
	why := strings.TrimSpace(p.Reason + ". " + p.Fix)
	if p.Command != "" && p.On != "" {
		why += " (on " + p.On + ")"
	}
	stdout.step("", g, p.AName+" and "+p.BName+": "+why)
	if p.Command != "" {
		stdout.printf("    %s\n", stdout.paint(rAccent, p.Command))
	}
}

func showMoves(moves []meshMove) {
	for _, m := range moves {
		to := firstNonEmpty(m.To, "another range")
		stdout.step("moves", gInfo, m.EnvironmentID+" on "+m.NodeName+" gets "+to+" instead of "+firstNonEmpty(m.From, "its range")+" with its next deployment")
	}
}

// meshCommand is added to kild nodes.
func meshCommand() *cobra.Command {
	m := &cobra.Command{
		Use: "mesh [node]", Short: "How the machines reach each other",
		Long: `Shows the private network between the machines of this Kild (instance admins):
how each two talk, and what is in the way when they cannot. It starts by itself
with the second machine. Every path is encrypted. Two nodes that cannot reach
each other talk through the server. Where UDP does not get through between the
server and a node, they talk over that node's own connection. Both work, slower.`,
		Example: `  kild nodes mesh
  kild nodes mesh berlin-1                   # only that machine's paths
  kild nodes mesh test berlin-1 server
  kild nodes mesh relay berlin-1 lab-2 on
  kild nodes mesh renumber`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			q := url.Values{}
			if len(args) == 1 {
				q.Set("node", args[0])
			}
			var raw json.RawMessage
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/nodes/mesh", q, nil, &raw); err != nil {
				return err
			}
			var v meshView
			if printed, err := rawOut(raw, &v); printed || err != nil {
				return err
			}
			if v.Problem != "" {
				stdout.step("network", gFail, v.Problem)
			}
			if !v.On {
				if !v.Enabled {
					stdout.step("network", gInfo, "The network between nodes is off. Turn it on: kild config set mesh.enabled true")
				} else if v.Problem == "" {
					stdout.step("network", gInfo, "There is one machine, so there is nothing to connect. Add another: kild nodes add")
				}
				return nil
			}
			rows := [][]string{}
			for i := range v.Paths {
				p := &v.Paths[i]
				g, words := p.words()
				rows = append(rows, []string{stdout.glyph(g) + " " + p.AName, p.BName, words, latency(p.LatencyMs)})
			}
			if len(rows) > 0 {
				table(stdout, []string{"FROM", "TO", "PATH", "THERE AND BACK"}, rows)
			}
			if !v.Listed {
				stdout.note("", fmt.Sprintf("%d of %d paths are direct and not listed. One machine's: kild nodes mesh <node>", v.Direct, v.Total))
			}
			for i := range v.Paths {
				if v.Paths[i].State != "direct" {
					v.Paths[i].explain()
				}
			}
			for _, x := range v.Members {
				if x.Problem != "" {
					stdout.step(x.Name, gFail, strings.TrimSpace(x.Problem+". "+x.Fix))
					if x.Command != "" {
						stdout.printf("    %s\n", stdout.paint(rAccent, x.Command))
					}
				}
				if x.Refused > 0 {
					stdout.step(x.Name, gInfo, fmt.Sprintf("Dropped %d packets from other machines that were not for the environment they came from", x.Refused))
				}
			}
			showMoves(v.Moves)
			pool := fmt.Sprintf("%d of %d address ranges in use (%s)", v.Pool.Used, v.Pool.Total, strings.Join(v.Pool.Ranges, ", "))
			if v.Pool.IPv6 != "" {
				pool += stdout.dot() + v.Pool.IPv6
			}
			stdout.step("addresses", gNone, pool)
			return nil
		},
	}
	one := func(cmd *cobra.Command, method, path string, body any, doing string) error {
		c, err := newClient(cmd, true)
		if err != nil {
			return err
		}
		sp := stderr.spin("path", doing)
		var raw json.RawMessage
		err = c.do(cmd.Context(), method, path, nil, body, &raw)
		sp.end(gNone, "")
		if err != nil {
			return err
		}
		var p meshPath
		if printed, err := rawOut(raw, &p); printed || err != nil {
			return err
		}
		g, words := p.words()
		if p.LatencyMs > 0 {
			words += ", " + latency(p.LatencyMs) + " there and back"
		}
		stdout.step("path", g, p.AName+" and "+p.BName+": "+words)
		if p.State != "direct" {
			p.explain()
		}
		return nil
	}
	test := &cobra.Command{Use: "test <node> <node>", Short: "Try every address of two machines now, and measure", Args: cobra.ExactArgs(2),
		Long:    "Both machines try every address of the other now. The server's own machine is called server.",
		Example: "  kild nodes mesh test berlin-1 server",
		RunE: func(cmd *cobra.Command, args []string) error {
			return one(cmd, http.MethodPost, "/v1/nodes/mesh/test", map[string]string{"a": args[0], "b": args[1]}, "Testing the path between "+args[0]+" and "+args[1]+"…")
		}}
	relay := &cobra.Command{Use: "relay <node> <node> on|off", Short: "Send a path through the server, or directly again", Args: cobra.ExactArgs(3), ValidArgs: []string{"on", "off"},
		Long: `Sends the traffic between two nodes through the server even though they reach each
other, for a direct path that works and is bad. The server passes that traffic on
and could read it. For all paths at once: kild config set mesh.relay always.`,
		Example: "  kild nodes mesh relay berlin-1 lab-2 on",
		RunE: func(cmd *cobra.Command, args []string) error {
			if args[2] != "on" && args[2] != "off" {
				return &cliError{What: "on or off?", Why: fmt.Sprintf("The last word is %q.", args[2]), Fix: "Say on to go through the server, off to go directly:", Cmd: "kild nodes mesh relay " + args[0] + " " + args[1] + " on"}
			}
			return one(cmd, http.MethodPut, "/v1/nodes/mesh/relay", map[string]any{"a": args[0], "b": args[1], "relay": args[2] == "on"}, "Changing the path…")
		}}
	renumber := &cobra.Command{Use: "renumber", Short: "Give environments new address ranges", Args: cobra.NoArgs,
		Long: `For address ranges that are in use in one of your own networks, or after
network.ipv4_pool changed. Environments whose range is still good keep it.
No container moves at once: an environment changes with its next deployment, and
both ranges work until its last old container is gone. Only the machines' own
addresses change right away, when one of your networks has them.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			if err := confirmDanger("giving environments new address ranges, each with its next deployment (programs that remember an address instead of a name have to be changed)", "renumber", "kild nodes mesh renumber"); err != nil {
				return err
			}
			var raw json.RawMessage
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/network/renumber", url.Values{"confirm": {"true"}}, nil, &raw); err != nil {
				return err
			}
			var out struct {
				IPv6  string     `json:"ipv6"`
				Moves []meshMove `json:"moves"`
			}
			if printed, err := rawOut(raw, &out); printed || err != nil {
				return err
			}
			showMoves(out.Moves)
			if len(out.Moves) == 0 {
				stdout.step("renumber", gOK, "Every IPv4 range is good: no environment moves")
			} else {
				stdout.step("renumber", gOK, plural(len(out.Moves), "range")+" change, each with its environment's next deployment")
			}
			return nil
		}}
	for _, c := range []*cobra.Command{test, relay, renumber} {
		m.AddCommand(verb(c))
	}
	return m
}
