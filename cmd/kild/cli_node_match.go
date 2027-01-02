package main

// kild nodes match: which nodes have what something needs (core/api/ops_node_match.go, D514).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/oxums/kild/core/nodematch"
)

func nodeMatchCommand() *cobra.Command {
	var required, prefers []string
	var o nodematch.Options
	var env, service string
	c := &cobra.Command{
		Use: "match", Short: "Which nodes have what is needed now, which is the best, and why not the others", Args: cobra.NoArgs,
		Long: `Asks every node for what --required says, and sorts those that have it by
--prefers, as router rules, workflow steps and Where it runs do. Nothing is changed.

A need is its type and its values. Repeat the flag for more, all have to be met:
  ram 5gb+             free memory; add swap to count that too, total for all it has
  cpu 4+ arm64         free cores, and the kind of processor
  gpu available        add 2, model=RTX 4090 or memory=16gb+
  disk 50gb+ ssd       add volume=<name> for what is free in a volume
  load 70%             the processor is less busy than that
  label ssd,nvme       any of them; label not office: none of them. Also node and region
  near db              where that service or volume of the linked environment is
Amounts are 5gb+ (at least), 5gb- (at most) or 5gb..20gb. JSON works too.

--prefers takes the same, as a wish, and measurements, of which more is better:
` + "  " + strings.Join(nodematch.Measurements[:6], ", ") + ",\n  " + strings.Join(nodematch.Measurements[6:], ", ") + `
The first that makes a real difference (--significant) decides, then the next.

--service looks with the eyes of a service: only nodes it runs on, with the GPUs it
has there, as for its workflow steps.`,
		Example: `  kild nodes match --required 'ram 5gb+'
  kild nodes match --required 'gpu available' --prefers ramFree
  kild nodes match --required 'label ssd' --prefers 'near db' --prefers diskIOFree
  kild nodes match --required 'ram 5gb+' --service api`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			n := nodematch.Needs{Options: o}
			usage := func(err error) error {
				return &cliError{What: "That cannot be read", Why: upperFirst(err.Error()) + ".", Fix: "For example:", Cmd: "kild nodes match --required 'ram 5gb+' --prefers cpuFree", Code: "usage"}
			}
			for _, s := range required {
				x, err := nodematch.ParseNeed(s)
				if err != nil {
					return usage(err)
				}
				n.Required = append(n.Required, x)
			}
			for _, s := range prefers {
				x, err := nodematch.ParseWish(s)
				if err != nil {
					return usage(err)
				}
				n.Prefers = append(n.Prefers, x)
			}
			if list := n.Check(nodematch.Known{}); len(list) > 0 {
				return usage(fmt.Errorf("%s: %s", list[0].Path, list[0].Message))
			}
			var body struct {
				nodematch.Needs
				Environment string `json:"environment,omitempty"`
				Service     string `json:"service,omitempty"`
			}
			body.Needs, body.Service = n, service
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			if env != "" || service != "" || slices.ContainsFunc(n.Entries(), func(x nodematch.Need) bool { return x.Service != "" || x.Volume != "" }) {
				var e apiEnv
				if c, e, _, err = linkedEnv(cmd, env); err != nil {
					return err
				}
				body.Environment = e.ID
			}
			return printMatch(cmd.Context(), c, body)
		},
	}
	f := c.Flags()
	f.StringArrayVar(&required, "required", nil, "what a node has to have, such as 'ram 5gb+' (repeat for more)")
	f.StringArrayVar(&prefers, "prefers", nil, "what sorts them, such as ramFree or 'label nvme' (repeat for more, in order)")
	f.StringVar(&o.Default, "default", "", "between equals: roundrobin, random or fewestSteps")
	f.StringVar(&o.ResourcesFreeType, "compare", "", "compare free resources by percentage or amount")
	f.StringVar(&o.Significant, "significant", "", "a smaller difference counts as equal, such as 10% or, with --compare amount, 1gb")
	f.StringVar(&env, "env", "", "the environment that near and volume are about (default: the linked one)")
	f.StringVar(&service, "service", "", "only nodes this service runs on")
	return c
}

func printMatch(ctx context.Context, c *apiClient, body any) error {
	var raw json.RawMessage
	if err := c.do(ctx, http.MethodPost, "/v1/nodes/match", nil, body, &raw); err != nil {
		return err
	}
	var v struct {
		nodematch.Answer
		Fit int `json:"fit"`
		Of  int `json:"of"`
	}
	if printed, err := rawOut(raw, &v); printed || err != nil {
		return err
	}
	rows := [][]string{}
	for i, p := range v.Order {
		g, at := gFail, ""
		switch p.State {
		case nodematch.Fits:
			g, at = gOK, fmt.Sprint(i+1)
		case nodematch.Later:
			g = gActive
		}
		rows = append(rows, []string{stdout.glyph(g) + " " + p.Name, at, stdout.paint(rDim, p.Reason)})
	}
	table(stdout, []string{"Node", "Place", "Why"}, rows)
	words := fmt.Sprintf("%d of %d nodes fit now", v.Fit, v.Of)
	if v.Of == 1 {
		words = map[bool]string{true: "The only node fits now", false: "The only node does not fit now"}[v.Fit == 1]
	}
	if v.State == nodematch.Never {
		words += ", and none can as they are"
	}
	stdout.printf("\n%s.\n", words)
	return nil
}
