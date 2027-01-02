package main

// kild nodes memory and kild nodes swap: how a machine is off for memory, and who
// manages its swap (core/api/ops_memory.go, D408, D417).

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type nodeMemory struct {
	Host struct {
		TotalBytes     int64   `json:"totalBytes"`
		AvailableBytes int64   `json:"availableBytes"`
		PressureSome   float64 `json:"pressureSome"`
	} `json:"host"`
	State  string `json:"state"`
	Reason string `json:"reason"`
	Error  string `json:"error"`
	Steps  []struct {
		At         time.Time `json:"at"`
		Text       string    `json:"text"`
		FreedBytes int64     `json:"freedBytes"`
	} `json:"steps"`
	Swap *struct {
		ManagedBy  string `json:"managedBy"`
		TotalBytes int64  `json:"totalBytes"`
		FreeBytes  int64  `json:"freeBytes"`
		Areas      []struct {
			Name      string `json:"name"`
			Device    string `json:"device"`
			Speed     string `json:"speed"`
			SizeBytes int64  `json:"sizeBytes"`
			UsedBytes int64  `json:"usedBytes"`
			Encrypted bool   `json:"encrypted"`
			ZFS       bool   `json:"zfs"`
		} `json:"areas"`
		Services []struct {
			Name       string `json:"name"`
			Priority   string `json:"priority"`
			Setting    string `json:"setting"`
			UsedBytes  *int64 `json:"usedBytes"`
			LimitBytes *int64 `json:"limitBytes"`
			Over       bool   `json:"over"`
			Paused     bool   `json:"paused"`
			Later      string `json:"later"`
		} `json:"services"`
		Paused *struct {
			Services    int    `json:"services"`
			MemoryBytes int64  `json:"memoryBytes"`
			SwapBytes   int64  `json:"swapBytes"`
			Why         string `json:"why"`
		} `json:"pausedMemory"`
		Suggestion *struct {
			Text    string `json:"text"`
			Command string `json:"command"`
		} `json:"suggestion"`
	} `json:"swap"`
	SwapFile *swapFileView `json:"swapFile"`
}

func (m *nodeMemory) print(node string) {
	if m.Error != "" {
		stdout.step("memory", gFail, upperFirst(m.Error))
		return
	}
	g, words := gDone, "Enough memory"
	switch m.State {
	case "tight":
		g, words = gInfo, "Little memory is left, and nothing waits for it"
	case "short":
		g, words = gWarn, "Short of memory"
	}
	if m.Reason != "" && m.State != "fine" {
		words += ": " + m.Reason
	}
	stdout.step("memory", g, words)
	stdout.note("", humanBytes(m.Host.AvailableBytes)+" of "+humanBytes(m.Host.TotalBytes)+" available")
	s := m.Swap
	if s == nil {
		return
	}
	by := "Kild shares it out by memory priority"
	if s.ManagedBy == "system" {
		by = "left to the system"
	}
	if s.TotalBytes == 0 {
		stdout.step("swap", gInfo, "This machine has no swap"+stdout.paint(rDim, stdout.dot()+by))
		f := m.SwapFile
		if f != nil && f.State == "none" {
			stdout.note("", "Add a file of "+humanBytes(f.SuggestedBytes)+": kild nodes swap "+quoteArg(node)+" add")
		}
		if h := s.Suggestion; h != nil {
			stdout.note("", h.Text)
			if h.Command != "" && (f == nil || f.State == "blocked") {
				stdout.printf("    %s\n", stdout.paint(rAccent, h.Command))
			}
		}
	} else {
		stdout.step("swap", gDone, humanBytes(s.FreeBytes)+" of "+humanBytes(s.TotalBytes)+" free"+stdout.paint(rDim, stdout.dot()+by))
	}
	if f := m.SwapFile; f != nil {
		switch f.State {
		case "adding":
			stdout.note("", "A swap file of "+humanBytes(f.SizeBytes)+" is being made")
		case "keeping":
			stdout.note("", f.Path+" stays, once what is being read back is done")
		case "removing":
			stdout.note("", f.Path+" is being taken away: "+humanBytes(f.UsedBytes)+" to go back into memory")
		case "off":
			stdout.note("", f.Path+" is there and not in use. Turn it on: kild nodes swap "+quoteArg(node)+" add")
		}
		if f.Detail != "" && f.State != "blocked" {
			stdout.step("", gWarn, f.Detail+" "+f.Fix)
			if f.Command != "" {
				stdout.printf("    %s\n", stdout.paint(rAccent, f.Command))
			}
		}
	}
	for _, a := range s.Areas {
		about := []string{a.Name, humanBytes(a.UsedBytes) + " of " + humanBytes(a.SizeBytes) + " used", map[string]string{"fast": "fast", "slow": "slow", "memory": "in memory"}[a.Speed]}
		if a.Speed != "memory" && !a.Encrypted {
			about = append(about, "not encrypted")
		}
		if a.ZFS {
			about = append(about, "on ZFS, where the machine can lock up")
		}
		stdout.note("", strings.Join(about, ", "))
	}
	if p := s.Paused; p != nil {
		text := fmt.Sprintf("Paused services (%d): %s moved to swap, %s in memory", p.Services, humanBytes(p.SwapBytes), humanBytes(p.MemoryBytes))
		if p.Why != "" {
			text += ". " + p.Why
		}
		stdout.note("", text)
	}
	var rows [][]string
	for _, x := range s.Services {
		most := "-"
		if x.LimitBytes != nil {
			switch n := *x.LimitBytes; {
			case n < 0:
				most = "any amount"
			case n == 0:
				most = "none"
			default:
				most = humanBytes(n)
			}
		}
		used := "-" // Docker does not say
		if x.UsedBytes != nil {
			used = humanBytes(*x.UsedBytes)
		}
		more := ""
		switch {
		case x.Over:
			more = "above that until it comes back"
		case x.Later != "":
			more = x.Later
		}
		if x.Paused {
			more = strings.TrimSuffix("Paused while it sleeps. "+more, ". ")
		}
		rows = append(rows, []string{x.Name, x.Priority, x.Setting, used, most, stdout.paint(rDim, more)})
	}
	if len(rows) > 0 {
		table(stdout, []string{"SERVICE", "PRIORITY", "SETTING", "IN SWAP", "MAY HAVE", ""}, rows)
	}
	for i, x := range m.Steps {
		if i == 5 {
			break
		}
		freed := ""
		if x.FreedBytes > 0 {
			freed = " (" + humanBytes(x.FreedBytes) + ")"
		}
		stdout.step(x.At.Local().Format("Jan 2 15:04"), gInfo, x.Text+freed)
	}
	if other := map[string]string{"kild": "system", "system": "kild"}[s.ManagedBy]; s.TotalBytes > 0 && other != "" {
		stdout.note("", "Change who manages it: kild nodes swap "+quoteArg(node)+" "+other)
	}
}

func showNodeMemory(cmd *cobra.Command, c *apiClient, node string) error {
	var raw json.RawMessage
	if err := c.do(cmd.Context(), http.MethodGet, "/v1/instance/memory", url.Values{"node": {node}}, nil, &raw); err != nil {
		return err
	}
	var m nodeMemory
	if printed, err := rawOut(raw, &m); printed || err != nil {
		return err
	}
	m.print(node)
	return nil
}

func nodeMemoryCommand() *cobra.Command {
	return &cobra.Command{
		Use: "memory [node]", Short: "A machine's memory and swap, and who uses it",
		Long: `Shows how much memory a machine has left, its swap with what each service has
there, where the memory of paused services is, and what Kild did last to make
room. Without a name: the server's own machine.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			return showNodeMemory(cmd, c, firstNonEmpty(append(args, "server")...))
		},
	}
}

func nodeSwapCommand() *cobra.Command {
	return &cobra.Command{
		Use: "swap <node> [kild|system|default | add [size] | remove]", Short: "Add swap to a machine, and choose who manages it",
		Long: `kild shares the swap out: low priority services may move the most memory there,
critical ones and databases none. Free swap counts as room, so fewer services
are put to sleep when memory runs low.

system leaves it alone. Kild then goes by the memory alone, so it may put
services to sleep while swap is still free.

default is what the setting memory.swap.manage says. A change works at once, and
nothing restarts. What a service set itself (Swap in Settings, Resources) stays.

add makes a swap file and keeps it on after a restart. Without a size Kild picks
one that fits the machine. remove takes that file away again, once everything in
it is back in memory. Swap that Kild did not make stays as it is.`,
		Example: `  kild nodes swap server            # how it is now
  kild nodes swap berlin-1 system
  kild nodes swap berlin-1 kild
  kild nodes swap berlin-1 add 4GiB
  kild nodes swap berlin-1 remove`,
		Args: cobra.RangeArgs(1, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			if len(args) > 1 {
				by := strings.ToLower(args[1])
				if by == "add" || by == "remove" && len(args) == 2 {
					if err := swapFileCommand(cmd.Context(), c, args[0], by == "add", strings.Join(args[2:], "")); err != nil || !flagJSON {
						return err
					}
					return showNodeMemory(cmd, c, args[0])
				}
				if len(args) == 3 {
					return &cliError{What: "Only add takes a size", Why: fmt.Sprintf("%q comes after %q.", args[2], args[1]), Fix: "For example:", Cmd: "kild nodes swap " + quoteArg(args[0]) + " add 4GiB", Code: "invalid"}
				}
				switch by {
				case "kild", "system", "default":
				default:
					return &cliError{What: fmt.Sprintf("Nobody called %q can manage swap", args[1]), Why: "It is kild, system, or default (what memory.swap.manage says). To change the swap itself: add or remove.", Fix: "Name one of them:", Cmd: "kild nodes swap " + quoteArg(args[0]) + " kild", Code: "invalid"}
				}
				if err := c.do(cmd.Context(), http.MethodPatch, nodePath(args[0], ""), nil, map[string]any{"swap": by}, nil); err != nil {
					return err
				}
			}
			return showNodeMemory(cmd, c, args[0])
		},
	}
}
