package main

// kild gpus, and the GPU of a service for kild service set (core/api/ops_gpu.go, D381).

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

type apiGPU struct {
	ID          string `json:"id"`
	Vendor      string `json:"vendor"`
	Model       string `json:"model"`
	MemoryBytes int64  `json:"memoryBytes,omitempty"`
	Driver      string `json:"driver,omitempty"`
	ByName      bool   `json:"byName"`
	State       string `json:"state"`
	Reason      string `json:"reason,omitempty"`
	Use         *struct {
		Name            string   `json:"name"`
		ResourceID      string   `json:"resourceId,omitempty"`
		DeploymentID    string   `json:"deploymentId,omitempty"`
		Percent         *float64 `json:"percent,omitempty"`
		MemoryUsedBytes *int64   `json:"memoryUsedBytes,omitempty"`
		Temperature     *float64 `json:"temperature,omitempty"`
		Idle            bool     `json:"idle"`
	} `json:"use,omitempty"`
}

type apiGPUMachine struct {
	Node   string   `json:"node"`
	Name   string   `json:"name"`
	Ready  bool     `json:"ready"`
	Reason string   `json:"reason,omitempty"`
	GPUs   []apiGPU `json:"gpus"`
}

func (g *apiGPU) title() string {
	t := cmp.Or(g.Model, g.ID)
	if g.MemoryBytes > 0 {
		t += " " + humanBytes(g.MemoryBytes)
	}
	return t
}

// row is a GPU in the table: who has it, and what it does.
func (g *apiGPU) row(machine string) []string {
	has, busy, about := "-", "", []string{}
	if u := g.Use; u != nil {
		has = u.Name
		if u.Percent != nil {
			busy = fmt.Sprintf("%.0f %%", *u.Percent)
		}
		if u.MemoryUsedBytes != nil {
			about = append(about, humanBytes(*u.MemoryUsedBytes)+" used")
		}
		if u.Temperature != nil {
			about = append(about, fmt.Sprintf("%.0f °C", *u.Temperature))
		}
		if u.Idle {
			about = append(about, "not used for a long time")
		}
	}
	if g.ByName {
		about = append(about, "only for who names it")
	}
	if g.Reason != "" {
		about = append(about, g.Reason)
	}
	return []string{machine, g.title(), g.State, has, busy, stdout.paint(rDim, strings.Join(about, ", "))}
}

func init() {
	cmd := &cobra.Command{
		Use: "gpus", Short: "GPUs of all machines, and which service has them",
		Long: `Each GPU belongs to one service at a time. Admins see every machine, also why one gives no GPUs.
Everybody else sees the machines that have some, once one of their projects may use GPUs.
A service asks for one with kild service set <service> --gpu 1.`,
		Example: "  kild gpus\n  kild service set web --gpu 1 --gpu-model \"RTX 4090\"",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var out struct {
				Machines []apiGPUMachine `json:"machines"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/gpus", nil, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			var rows [][]string
			for _, m := range out.Machines {
				for _, g := range m.GPUs {
					rows = append(rows, g.row(m.Name))
				}
			}
			if len(rows) > 0 {
				table(stdout, []string{"MACHINE", "GPU", "STATE", "FOR", "BUSY", ""}, rows)
			}
			for _, m := range out.Machines {
				if m.Reason != "" {
					stdout.step(m.Name, gInfo, "Services get no GPU there: "+m.Reason)
				}
			}
			if len(out.Machines) == 0 {
				stdout.step("gpus", gInfo, "There are none that your projects may use")
				stdout.note("", "An admin sees more here, and allows a project to use them: kild config set gpu.allowed true --scope project --id <project id>")
			}
			return nil
		},
	}
	root.AddCommand(verb(cmd))
}

// gpuFlags are the GPU of a service on the command line.
type gpuFlags struct {
	count         int
	vendor, model string
	cmd           *cobra.Command
}

func (f *gpuFlags) add(c *cobra.Command) {
	f.cmd = c
	c.Flags().IntVar(&f.count, "gpu", 0, "how many GPUs each replica gets for itself; 0 takes them off")
	c.Flags().StringVar(&f.model, "gpu-model", "", `which GPU, such as "RTX 4090"; empty: any`)
	c.Flags().StringVar(&f.vendor, "gpu-vendor", "", "whose GPU: nvidia, amd or intel; empty: any")
	_ = c.RegisterFlagCompletionFunc("gpu-vendor", cobra.FixedCompletions([]string{"nvidia", "amd", "intel"}, cobra.ShellCompDirectiveNoFileComp))
}

func (f *gpuFlags) given() bool {
	return f.cmd.Flags().Changed("gpu") || f.cmd.Flags().Changed("gpu-model") || f.cmd.Flags().Changed("gpu-vendor")
}

// setting is the service's setting gpu with the flags in it. was: as it is now.
func (f *gpuFlags) setting(was any) any {
	if f.cmd.Flags().Changed("gpu") && f.count == 0 {
		return nil
	}
	q := map[string]any{"count": 1}
	if m, ok := was.(map[string]any); ok {
		maps.Copy(q, m)
	}
	if f.cmd.Flags().Changed("gpu") {
		q["count"] = f.count
	} else if q["count"] == 0.0 {
		q["count"] = 1
	}
	for name, v := range map[string]string{"model": f.model, "vendor": strings.ToLower(f.vendor)} {
		switch {
		case !f.cmd.Flags().Changed("gpu-" + name):
		case v == "":
			delete(q, name)
		default:
			q[name] = v
		}
	}
	return q
}

// gpuNote is what to know about a service with that GPU, such as that it will wait. The setting itself says what is wrong with it.
func gpuNote(ctx context.Context, c *apiClient, e apiEnv, service string, gpu any) string {
	q, ok := gpu.(map[string]any)
	if !ok {
		return ""
	}
	in := url.Values{"environment": {e.ID}, "service": {service}, "count": {fmt.Sprint(q["count"])}}
	for _, k := range []string{"vendor", "model"} {
		if v, _ := q[k].(string); v != "" {
			in.Set(k, v)
		}
	}
	var out struct {
		Note string `json:"note"`
	}
	if c.do(ctx, http.MethodGet, "/v1/projects/"+url.PathEscape(e.ProjectID)+"/gpus/options", in, nil, &out) != nil {
		return ""
	}
	return out.Note
}
