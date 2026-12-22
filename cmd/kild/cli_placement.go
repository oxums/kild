package main

// Services on several nodes (core/api/ops_placement.go, D356): kild nodes set,
// kild nodes where, kild volumes move.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func nodeSetCommand() *cobra.Command {
	var region string
	var public bool
	var addresses []string
	c := &cobra.Command{
		Use: "set <node>", Short: "Change a node's region, or whether it serves public traffic",
		Long: `--region names where the machine is; services can then ask for replicas per region.
--public starts a router there with the certificates of the names it serves, and
publishes the machine's address in the DNS records Kild manages. Whoever controls
that machine can read and change the traffic of those names: use it only for
machines you trust. --address says where visitors reach it, when that is not the
address its connection comes from.`,
		Example: `  kild nodes set berlin-1 --region eu-central
  kild nodes set berlin-1 --public --address 203.0.113.7
  kild nodes set berlin-1 --public=false
  kild nodes set server --region eu-west`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			body := map[string]any{}
			if cmd.Flags().Changed("region") {
				body["region"] = region
			}
			if cmd.Flags().Changed("public") {
				body["public"] = public
			}
			if cmd.Flags().Changed("address") {
				list := []string{}
				for _, a := range addresses {
					if a = strings.TrimSpace(a); a != "" {
						list = append(list, a)
					}
				}
				body["publicAddresses"] = list
			}
			if len(body) == 0 {
				return &cliError{What: "Nothing to change", Why: "No flag was given.", Fix: "Name what to set:", Cmd: "kild nodes set " + args[0] + " --region eu-west", Code: "usage"}
			}
			return nodeAction(cmd, http.MethodPatch, nodePath(args[0], ""), nil, body)
		},
	}
	c.Flags().StringVar(&region, "region", "", `where the machine is, such as eu-west ("" for none)`)
	c.Flags().BoolVar(&public, "public", false, "it serves public traffic (--public=false: no longer)")
	c.Flags().StringSliceVar(&addresses, "address", nil, `where visitors reach it, comma-separated or repeated ("": the address its connection comes from)`)
	return c
}

type placeReplica struct {
	Replica    int        `json:"replica"`
	NodeName   string     `json:"nodeName"`
	State      string     `json:"state"`
	Reason     string     `json:"reason"`
	ReplacedAt *time.Time `json:"replacedAt"`
	Looked     []struct {
		Name   string `json:"name"`
		OK     bool   `json:"ok"`
		Reason string `json:"reason"`
	} `json:"looked"`
}

type placeVolume struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	NodeName string    `json:"nodeName"`
	State    string    `json:"state"`
	Move     *moveView `json:"move"`
	Kept     []struct {
		NodeName string     `json:"nodeName"`
		At       time.Time  `json:"at"`
		Until    *time.Time `json:"until"`
	} `json:"kept"`
}

type moveView struct {
	To      string `json:"to"`
	ToName  string `json:"toName"`
	State   string `json:"state"`
	Message string `json:"message"`
	Error   string `json:"error"`
	Volumes []struct {
		Bytes int64 `json:"bytes"`
		Sent  int64 `json:"sent"`
	} `json:"volumes"`
}

func nodeWhereCommand() *cobra.Command {
	return &cobra.Command{
		Use: "where", Short: "Which node each replica and volume of the linked environment is on, and why", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			l, err := findLink(".")
			if err != nil {
				return err
			}
			if l == nil {
				return &cliError{What: "No environment is linked here", Why: "This shows the linked environment, and this directory is not linked.", Fix: "Attach it first:", Cmd: "kild attach", Code: "not_linked"}
			}
			var v struct {
				On       bool `json:"on"`
				Services []struct {
					ResourceID string         `json:"resourceId"`
					Replicas   []placeReplica `json:"replicas"`
				} `json:"services"`
				Volumes []placeVolume `json:"volumes"`
			}
			var raw json.RawMessage
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/environments/"+url.PathEscape(l.EnvironmentID)+"/placement", nil, nil, &raw); err != nil {
				return err
			}
			if printed, err := rawOut(raw, &v); printed || err != nil {
				return err
			}
			if !v.On {
				stdout.step("", gInfo, "Everything runs on the server's own machine: there are no other nodes. Add one with: kild nodes add")
				return nil
			}
			env, err := envView(cmd.Context(), c, l.EnvironmentID)
			if err != nil {
				return err
			}
			names := map[string]string{}
			for _, r := range env.Resources {
				names[r.ID] = resName(r)
			}
			rows := [][]string{}
			for _, s := range v.Services {
				for _, r := range s.Replicas {
					g, on, why := gOK, r.NodeName, r.Reason
					switch r.State {
					case "waiting":
						g, on = gActive, "waits"
						for _, k := range r.Looked {
							if !k.OK {
								why += "; " + k.Name + ": " + k.Reason
							}
						}
					case "unreachable":
						g, why = gFail, "Its node does not answer"
						if r.ReplacedAt != nil {
							why += "; it starts elsewhere at " + r.ReplacedAt.Local().Format("15:04")
						}
					}
					rows = append(rows, []string{stdout.glyph(g) + " " + firstNonEmpty(names[s.ResourceID], s.ResourceID), fmt.Sprint(r.Replica + 1), on, stdout.paint(rDim, why)})
				}
			}
			for _, x := range v.Volumes {
				g, why := gOK, "Volume"
				if x.State != "ready" {
					g, why = gActive, "Volume, "+x.State
				}
				if x.Move != nil {
					why = "Volume, on its way to " + x.Move.ToName
				}
				rows = append(rows, []string{stdout.glyph(g) + " " + firstNonEmpty(x.Name, x.ID), "-", x.NodeName, stdout.paint(rDim, why)})
				for _, k := range x.Kept {
					why := "Old copy from " + k.At.Local().Format("Jan 2 15:04") + ", kept until you delete it (kild volumes delete-copy)"
					if k.Until != nil {
						why = "Old copy from " + k.At.Local().Format("Jan 2 15:04") + ", deleted " + k.Until.Local().Format("Jan 2 15:04")
					}
					rows = append(rows, []string{"  " + firstNonEmpty(x.Name, x.ID), "-", k.NodeName, stdout.paint(rDim, why)})
				}
			}
			table(stdout, []string{"WHAT", "REPLICA", "NODE", "WHY"}, rows)
			return nil
		},
	}
}

type movePlanView struct {
	Service  string `json:"service"`
	Running  bool   `json:"running"`
	From     string `json:"from"`
	FromName string `json:"fromName"`
	Lost     bool   `json:"lost"`
	Targets  []struct {
		Node string    `json:"node"`
		Name string    `json:"name"`
		Fits bool      `json:"fits"`
		Why  string    `json:"why"`
		Kept *struct{} `json:"kept"`
	} `json:"targets"`
	Bytes       int64     `json:"bytes"`
	CopySeconds int       `json:"copySeconds"`
	DownSeconds int       `json:"downSeconds"`
	KeepSeconds int64     `json:"keepSeconds"`
	CannotCopy  string    `json:"cannotCopy"`
	Shared      bool      `json:"shared"`
	Move        *moveView `json:"move"`
	Backup      *struct {
		At time.Time `json:"at"`
	} `json:"backup"`
}

func volumeMoveCommand() *cobra.Command {
	var to string
	var useCopy, fromBackup, empty, cancel, off, noWait bool
	c := &cobra.Command{
		Use: "move <volume>", Short: "Move a volume and its service to another node (asks first)",
		Long: `Copies the files while the service runs, stops it, copies what changed since, and
starts it on the other node. Until it runs there nothing is given up: a move that
fails or is cancelled leaves the service where it was, with its data. The old copy
stays closed for placement.move.keep_old (7 days).

When the node the volume is on is lost, its data cannot be copied. Bring that node
back, or start from the newest backup on another one with --from-backup.`,
		Example: `  kild volumes move pgdata --to berlin-1
  kild volumes move pgdata --cancel
  kild volumes move pgdata --to berlin-1 --from-backup   # its node is lost`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "volume", firstArg(args))
			if err != nil {
				return err
			}
			at := r.path("volumes", "/move")
			if cancel {
				var raw json.RawMessage
				if err := r.c.do(cmd.Context(), http.MethodDelete, at, nil, nil, &raw); err != nil {
					return err
				}
				if printed, err := rawOut(raw, &moveView{}); printed || err != nil {
					return err
				}
				stderr.step("move", gOK, "Cancelled: "+r.name+" stays where it was")
				return nil
			}
			var p movePlanView
			if err := r.c.do(cmd.Context(), http.MethodGet, at, nil, nil, &p); err != nil {
				return err
			}
			data, again := "copy", "kild volumes move "+r.name
			switch {
			case useCopy:
				data, again = "there", again+" --use-copy"
			case fromBackup:
				data, again = "backup", again+" --from-backup"
			case empty:
				data, again = "empty", again+" --empty"
			}
			if to == "" && p.Move == nil && interactive() {
				var list []choice
				for _, t := range p.Targets {
					if t.Fits {
						list = append(list, choice{key: t.Name, label: t.Name})
					} else {
						stderr.step("", gNone, t.Name+stderr.paint(rDim, stderr.dot()+t.Why))
					}
				}
				if len(list) > 0 {
					picked, err := pick("to", "Move "+r.name+" from "+p.FromName+" to", list)
					if err != nil {
						return err
					}
					to = picked.key
				}
			}
			if to != "" {
				again += " --to " + to
			}
			if off {
				again += " --source-is-off"
			}
			svc := firstNonEmpty(p.Service, r.name)
			title := fmt.Sprintf("Move %s from %s to %s?", r.name, p.FromName, firstNonEmpty(to, "the best node"))
			switch {
			case p.Move != nil: // the server says so, with what to do
			case data == "backup" && p.Backup != nil:
				title += fmt.Sprintf(" %s starts from the backup of %s; what was written after that stays on %s only.", svc, p.Backup.At.Local().Format("Jan 2 15:04"), p.FromName)
			case data == "there":
				title += " " + svc + " starts with the copy that is there already, as old as it is."
			case data == "copy" && !p.Lost && p.CannotCopy == "":
				title += fmt.Sprintf(" About %s to copy while it runs", roughly(p.CopySeconds))
				if p.Running {
					title += fmt.Sprintf(", then %s is stopped for about %s", svc, roughly(p.DownSeconds))
				}
				title += "."
			}
			q := url.Values{"confirm": {"true"}}
			if data == "empty" {
				if err := confirmDanger("starting "+svc+" with an empty volume (its data stays on "+p.FromName+", unused)", r.name, again); err != nil {
					return err
				}
				q.Set("confirm", r.name)
			} else if ok, err := mustConfirm("move", title, again); !ok {
				return err
			}
			var out struct {
				Move    *moveView `json:"move"`
				Restore *struct {
					ID string `json:"id"`
				} `json:"restore"`
			}
			var raw json.RawMessage
			if err := r.c.do(cmd.Context(), http.MethodPost, at, q, map[string]any{"to": to, "data": data, "sourceIsOff": off}, &raw); err != nil {
				return err
			}
			if printed, err := rawOut(raw, &out); printed || err != nil {
				return err
			}
			if out.Restore != nil {
				stderr.step("restore", gActive, "The backup is being unpacked there. Look at it, then swap it in: kild restores")
				return nil
			}
			if noWait || out.Move == nil {
				stderr.step("move", gActive, "On its way. Follow it with: kild nodes where")
				return nil
			}
			return followMove(cmd.Context(), r, svc, out.Move)
		},
	}
	f := c.Flags()
	f.StringVar(&to, "to", "", "the node, by name or id; server is the server's own machine (default: ask, or the best one)")
	f.BoolVar(&useCopy, "use-copy", false, "start with the copy an earlier move left there")
	f.BoolVar(&fromBackup, "from-backup", false, "start from the newest backup: for a volume whose node is lost")
	f.BoolVar(&empty, "empty", false, "start with nothing")
	f.BoolVar(&cancel, "cancel", false, "cancel the move that is on its way")
	f.BoolVar(&off, "source-is-off", false, "I made sure the lost node is switched off (asked for when the volume is on shared storage)")
	f.BoolVar(&noWait, "no-wait", false, "do not follow the move")
	c.MarkFlagsMutuallyExclusive("use-copy", "from-backup", "empty", "cancel")
	return c
}

func volumeDeleteCopyCommand() *cobra.Command {
	return &cobra.Command{
		Use: "delete-copy <volume> <node>", Short: "Delete the copy of a volume that a move left on a node (asks first)",
		Long: `A move leaves the old copy on the node it moved away from, closed, for
placement.move.keep_old (7 days). A copy on a node that was lost when the volume
moved may be newer than the volume, so it is kept until you delete it here. The
volume itself is not touched. kild nodes where lists the copies.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "volume", args[0])
			if err != nil {
				return err
			}
			if err := confirmDanger("deleting the copy of volume "+r.name+" on "+args[1], r.name, "kild volumes delete-copy "+args[0]+" "+args[1]); err != nil {
				return err
			}
			if err := r.c.do(cmd.Context(), http.MethodDelete, r.path("volumes", "/copies/"+url.PathEscape(args[1])), url.Values{"confirm": {"true"}}, nil, nil); err != nil {
				return err
			}
			stderr.step("delete", gOK, "The copy on "+args[1]+" is deleted within seconds, or once that node answers")
			return nil
		},
	}
}

// roughly is a duration as a person says it.
func roughly(seconds int) string {
	d := time.Duration(max(1, seconds)) * time.Second
	switch {
	case d < 2*time.Minute:
		return fmt.Sprintf("%d s", int(d.Seconds()))
	case d < 2*time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	}
	return fmt.Sprintf("%.1f h", d.Hours())
}

// followMove shows a move until it is over; leaving does not stop it.
func followMove(ctx context.Context, r *envResource, svc string, m *moveView) error {
	const poll = time.Second
	target := m.To
	sp := stderr.spin("move", "Moving (Ctrl+C stops watching; the move goes on)…")
	for {
		select {
		case <-ctx.Done():
			sp.end(gNone, "")
			return nil
		case <-time.After(poll):
		}
		var p movePlanView
		if err := r.c.do(ctx, http.MethodGet, r.path("volumes", "/move"), nil, nil, &p); err != nil {
			sp.end(gFail, "")
			return err
		}
		if p.Move == nil {
			if p.From == target {
				sp.end(gOK, svc+" runs on "+p.FromName)
				return nil
			}
			sp.end(gFail, "")
			return &cliError{What: "The move was undone", Why: svc + " is on " + p.FromName + " as before, with its data. The reason is in the environment's activity.", Fix: "Try again once that is solved:", Cmd: "kild volumes move " + r.name + " --to " + m.ToName, Code: "move_failed"}
		}
		text := p.Move.Message
		var sent, all int64
		for _, v := range p.Move.Volumes {
			sent, all = sent+v.Sent, all+v.Bytes
		}
		if p.Move.State == "copying" && all > 0 {
			text += fmt.Sprintf(" %s of about %s", humanBytes(sent), humanBytes(all))
		}
		sp.set(text)
	}
}
