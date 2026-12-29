package main

// kild nodes emulation: images of other processors on a machine (core/api/ops_emulation.go, D391).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type emulatorView struct {
	Architecture string `json:"architecture"`
	State        string `json:"state"`
	By           string `json:"by"`
	Version      string `json:"version"`
	Detail       string `json:"detail"`
	Fix          string `json:"fix"`
	Command      string `json:"command"`
	Services     []struct {
		Name string `json:"name"`
	} `json:"services"`
}

type machineEmulation struct {
	Name         string         `json:"name"`
	Architecture string         `json:"architecture"`
	Emulators    []emulatorView `json:"emulators"`
	Stale        bool           `json:"stale"`
	Detail       string         `json:"detail"`
}

// processorNames are other names people type for a processor.
var processorNames = map[string]string{"x86_64": "amd64", "x86-64": "amd64", "x64": "amd64", "aarch64": "arm64", "arm": "arm64", "riscv": "riscv64"}

func processor(s string) (string, error) {
	s = strings.ToLower(strings.TrimPrefix(s, "linux/"))
	if n := processorNames[s]; n != "" {
		s = n
	}
	switch s {
	case "amd64", "arm64", "riscv64":
		return s, nil
	}
	return "", &cliError{What: "No such processor: " + s, Why: "Kild runs images for amd64, arm64 and riscv64.", Fix: "Name one of them:", Cmd: "kild nodes emulation server add arm64", Code: "invalid"}
}

func nodeEmulationCommand() *cobra.Command {
	c := &cobra.Command{
		Use: "emulation [node]", Short: "Run images of other processors on a machine",
		Long: `Shows which processors a machine can run, and turns emulation (QEMU) on or off.
Emulated programs are several times slower than on their own processor. Without
a node, every machine is shown. The server's own machine is called server.`,
		Example: `  kild nodes emulation
  kild nodes emulation node-1
  kild nodes emulation node-1 add amd64
  kild nodes emulation node-1 remove amd64`,
		Args: cobra.MatchAll(cobra.MaximumNArgs(3), func(_ *cobra.Command, args []string) error {
			if len(args) < 2 || len(args) == 3 && (args[1] == "add" || args[1] == "remove") {
				return nil
			}
			return &cliError{What: "This is not complete", Why: "After the node comes add or remove, then the processor.", Fix: "For example:", Cmd: "kild nodes emulation " + args[0] + " add amd64", Code: "invalid"}
		}),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			switch len(args) {
			case 0:
				return showEmulation(ctx, c, "")
			case 1:
				return showEmulation(ctx, c, args[0])
			}
			arch, err := processor(args[2])
			if err != nil {
				return err
			}
			if args[1] == "add" {
				return addEmulation(ctx, c, args[0], arch)
			}
			path := nodePath(args[0], "emulation/"+arch)
			done, err := nodeConfirm(ctx, c, http.MethodDelete, path, nil, nil, "Turn it off all the same?", "Yes, turn it off", "kild nodes emulation "+strings.Join(args, " "))
			if err != nil {
				return err
			}
			if !done {
				if err := c.do(ctx, http.MethodDelete, path, url.Values{"confirm": {"true"}}, nil, nil); err != nil {
					return err
				}
			}
			return showEmulation(ctx, c, args[0])
		},
	}
	return c
}

const emulationPath = "/v1/nodes/emulation"

type emulationList struct {
	Machines []machineEmulation `json:"machines"`
}

// showEmulation prints one machine, or every one when node is empty.
func showEmulation(ctx context.Context, c *apiClient, node string) error {
	q := url.Values{}
	if node != "" {
		q.Set("node", node)
	}
	var raw json.RawMessage
	if err := c.do(ctx, http.MethodGet, emulationPath, q, nil, &raw); err != nil {
		return err
	}
	var l emulationList
	if printed, err := rawOut(raw, &l); printed || err != nil {
		return err
	}
	for i := range l.Machines {
		l.Machines[i].print()
	}
	return nil
}

func addEmulation(ctx context.Context, c *apiClient, node, arch string) error {
	if err := c.do(ctx, http.MethodPost, nodePath(node, "emulation/"+arch), nil, nil, nil); err != nil {
		return err
	}
	sp := stderr.spin("emulation", "Turning on emulation of "+arch+" on "+node+"…")
	for {
		select {
		case <-ctx.Done():
			sp.end(gNone, "")
			return nil
		case <-time.After(time.Second):
		}
		var l emulationList
		if err := c.do(ctx, http.MethodGet, emulationPath, url.Values{"node": {node}}, nil, &l); err != nil {
			sp.end(gFail, "")
			return err
		}
		var m machineEmulation
		if len(l.Machines) > 0 {
			m = l.Machines[0]
		}
		x := emulatorView{State: "unknown", Detail: m.Detail} // the machine left out what it was asked for
		if i := slices.IndexFunc(m.Emulators, func(x emulatorView) bool { return x.Architecture == arch }); i >= 0 {
			x = m.Emulators[i]
		}
		switch x.State {
		case "installing":
		case "on":
			sp.end(gOK, m.Name+" runs "+arch+" images now, emulated")
			if flagJSON {
				return showEmulation(ctx, c, node)
			}
			return nil
		default:
			sp.end(gFail, "")
			return &cliError{What: "Emulation of " + arch + " is not on", Why: firstNonEmpty(x.Detail, "The machine did not say why."), Fix: firstNonEmpty(x.Fix, "Try again:"), Cmd: firstNonEmpty(x.Command, "kild nodes emulation "+node+" add "+arch), Code: "emulation_" + x.State}
		}
	}
}

func (m *machineEmulation) print() {
	stdout.step(m.Name, gOK, m.Architecture+stdout.paint(rDim, stdout.dot()+"its own processor"))
	if m.Detail != "" {
		stdout.step("", gWarn, m.Detail)
	}
	for _, x := range m.Emulators {
		g, words := gNone, x.State
		switch x.State {
		case "on":
			g, words = gOK, "emulated"
			if x.Version != "" {
				words += stdout.paint(rDim, stdout.dot()+"QEMU "+x.Version)
			}
			if x.By == "system" {
				words += stdout.paint(rDim, stdout.dot()+"installed on the machine, not by Kild")
			}
			if n := len(x.Services); n > 0 {
				words += stdout.paint(rDim, stdout.dot()+fmt.Sprintf("used by %d", n))
			}
		case "installing":
			g, words = gActive, "being turned on"
		case "problem", "blocked":
			g, words = gWarn, strings.TrimSpace(x.Detail+" "+x.Fix)
		}
		stdout.step("", g, x.Architecture+stdout.paint(rDim, stdout.dot())+words)
		if x.Command != "" {
			stdout.printf("    %s\n", stdout.paint(rAccent, x.Command))
		}
	}
}
