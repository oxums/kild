package main

// kild box pool (core/api/ops_sandbox_pool.go, D359): what waits for the next sandboxes.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	"github.com/spf13/cobra"
)

type boxPoolView struct {
	Enabled          bool   `json:"enabled"`
	Reason           string `json:"reason"`
	Snapshots        int    `json:"snapshots"`
	Running          int    `json:"running"`
	MaxMemoryPercent int    `json:"maxMemoryPercent"`
	Served           int64  `json:"served"`
	Missed           int64  `json:"missed"`
	Nodes            []struct {
		Name        string `json:"name"`
		Waiting     int    `json:"waiting"`
		MemoryBytes int64  `json:"memoryBytes"`
		MemoryLimit int64  `json:"memoryLimit"`
		SizeBytes   int64  `json:"sizeBytes"`
		Short       bool   `json:"short"`
	} `json:"nodes"`
	Templates []struct {
		ID          string `json:"id"`
		Image       string `json:"image"`
		NodeName    string `json:"nodeName"`
		State       string `json:"state"`
		Error       string `json:"error"`
		Stale       string `json:"stale"`
		WarmupError string `json:"warmupError"`
		SizeBytes   int64  `json:"sizeBytes"`
		Copies      int    `json:"copies"`
		Waiting     int    `json:"waiting"`
		Served      int64  `json:"served"`
		Missed      int64  `json:"missed"`
	} `json:"templates"`
}

func boxPoolCommand() *cobra.Command {
	var snapshots, running, memory int
	c := &cobra.Command{
		Use: "pool", Short: "Show or size the warm pool sandboxes start from",
		Long: `Sandboxes on c/microvm start from a template: a machine that booted the same image
before and was saved. This shows the templates, what waits for the next sandboxes, what
that takes, and how many starts it served. The flags change it, for the whole instance
(sandbox.pool.snapshots, sandbox.pool.running, sandbox.pool.max_memory). Admins only.`,
		Example: `  kild box pool
  kild box pool --snapshots 5
  kild box pool --running 1 --max-memory 20
  kild box pool delete sbtpl_1f0c…`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			body := map[string]any{}
			for flag, v := range map[string]struct {
				key string
				n   int
			}{"snapshots": {"snapshots", snapshots}, "running": {"running", running}, "max-memory": {"maxMemoryPercent", memory}} {
				if cmd.Flags().Changed(flag) {
					body[v.key] = v.n
				}
			}
			var raw json.RawMessage
			if len(body) > 0 {
				err = cl.do(cmd.Context(), http.MethodPut, "/v1/sandboxes/pool", nil, body, &raw)
			} else {
				err = cl.do(cmd.Context(), http.MethodGet, "/v1/sandboxes/pool", nil, nil, &raw)
			}
			if err != nil {
				return err
			}
			var p boxPoolView
			if printed, err := rawOut(raw, &p); printed || err != nil {
				return err
			}
			showBoxPool(&p)
			return nil
		},
	}
	c.Flags().IntVar(&snapshots, "snapshots", 0, "copies of each template that wait on disk (0: every sandbox starts cold)")
	c.Flags().IntVar(&running, "running", 0, "machines per template that run already and wait")
	c.Flags().IntVar(&memory, "max-memory", 0, "the most of a machine's memory those may take, in percent")
	c.AddCommand(&cobra.Command{
		Use: "delete <template>", Short: "Delete a template; the next cold start of its kind makes a new one", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			if err := cl.do(cmd.Context(), http.MethodDelete, "/v1/sandboxes/pool/templates/"+url.PathEscape(args[0]), nil, nil, nil); err != nil {
				return err
			}
			stdout.step("", gOK, "Deleted. Sandboxes that started from it go on.")
			return nil
		},
	})
	return c
}

func showBoxPool(p *boxPoolView) {
	if !p.Enabled {
		stdout.step("", gInfo, "No warm starts: "+p.Reason)
	}
	for _, n := range p.Nodes {
		text := fmt.Sprintf("%s: templates take %s of disk", n.Name, humanBytes(n.SizeBytes))
		if n.Waiting > 0 || p.Running > 0 {
			text += fmt.Sprintf(", %d machines wait with %s of the %s of memory they may take", n.Waiting, humanBytes(n.MemoryBytes), humanBytes(n.MemoryLimit))
		}
		g := gOK
		if n.Short {
			g = gWarn
			text += ". Memory is short, so fewer wait than sandbox.pool.running asks for"
		}
		stdout.step("", g, text+".")
	}
	if n := p.Served + p.Missed; n > 0 {
		stdout.step("", gInfo, fmt.Sprintf("%d of %d starts were warm.", p.Served, n))
	} else if p.Enabled {
		stdout.step("", gInfo, "No starts yet. The first sandbox of an image starts cold and makes its template.")
	}
	rows := [][]string{}
	for _, t := range p.Templates {
		g, state := gOK, t.State
		switch {
		case t.State == "failed":
			g, state = gFail, t.Error
		case t.State == "making":
			g = gActive
		case t.Stale != "":
			g, state = gActive, "ready; a new one is on its way: "+t.Stale
		case t.WarmupError != "":
			g, state = gWarn, "ready, without its warm-up: "+t.WarmupError
		}
		rows = append(rows, []string{stdout.glyph(g) + " " + t.Image, t.ID, firstNonEmpty(t.NodeName, "Server"), fmt.Sprintf("%d + %d", t.Copies, t.Waiting), fmt.Sprintf("%d/%d", t.Served, t.Served+t.Missed), humanBytes(t.SizeBytes), stdout.paint(rDim, state)})
	}
	if len(rows) > 0 {
		table(stdout, []string{"IMAGE", "TEMPLATE", "NODE", "READY + RUNNING", "WARM", "DISK", "STATE"}, rows)
	}
}
