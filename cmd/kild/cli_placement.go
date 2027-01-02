package main

// Services on several nodes (core/api/ops_placement.go, D356): kild nodes set,
// kild nodes where, kild volumes move.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/oxums/kild/core/nodematch"
)

// changeNode sends a node its new settings. It asks first when the server wants
// that: public ports of services open there. again is the command, for a script.
func changeNode(ctx context.Context, c *apiClient, ref string, body map[string]any, again string) error {
	var raw json.RawMessage
	send := func() error {
		sp := stderr.spin("node", "Asking "+ref+"…") // again after a question: a change of way takes some seconds
		defer sp.end(gNone, "")
		return c.do(ctx, http.MethodPatch, nodePath(ref, ""), nil, body, &raw)
	}
	err := withAddress(ctx, c, body, send)
	var ce *cliError
	if errors.As(err, &ce) && ce.Code == "confirmation_required" {
		why, _, _ := strings.Cut(ce.Why, " Repeat the request with")
		if ok, err := mustConfirm("ports", why+" Go on?", again); err != nil || !ok {
			return err
		}
		body["confirm"] = true
		err = withAddress(ctx, c, body, send)
	}
	if err != nil {
		return err
	}
	return printNode(raw)
}

func nodeSetCommand() *cobra.Command {
	var region, carries, portName string
	var public bool
	var addresses, labels, unlabel []string
	var how nodeVia
	c := &cobra.Command{
		Use: "set <node>", Short: "Change a node's region or labels, how it connects, or whether it serves public traffic",
		Long: `--region names where the machine is; services can then ask for replicas per region.
--label gives it a name for what it has or is for, such as ssd or office, and
--remove-label takes one away. Needs can ask for them: kild nodes match.
--public starts a router there with the certificates of the names it serves, and
publishes the machine's address in the DNS records Kild manages. Whoever controls
that machine can read and change the traffic of those names: use it only for
machines you trust. --address says where visitors reach it, when that is not the
address its connection comes from, or it is connected over HTTP or Tailscale.

--carries-ports lets public TCP and UDP ports of services on other machines open
on it (kild ports via), which gives it the traffic of those ports and nothing
else. --port-name is the name people connect to them by: make its DNS record lead
to the machine, without a proxy. Without one Kild uses the name it makes itself,
or the machine's address.

--via changes how the machine connects: tcp is faster, http works without an open
port, tailscale is tcp over the tailnet both machines are on. The machine proves
the new way first. When it does not work, it stays on the old one and kild says
why. One that is away because its way is blocked takes http the next time it
asks. With the id of a join command (kild nodes list) instead of a node, --via
http lets the machine go on that waits with it.`,
		Example: `  kild nodes set berlin-1 --region eu-central
  kild nodes set berlin-1 --label ssd,office
  kild nodes set berlin-1 --via http
  kild nodes set berlin-1 --via tcp --at 192.168.1.5
  kild nodes set berlin-1 --via tailscale
  kild nodes set berlin-1 --public --address 203.0.113.7
  kild nodes set berlin-1 --public=false
  kild nodes set berlin-1 --port-name tcp.example.com
  kild nodes set berlin-1 --carries-ports off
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
			for _, l := range append(slices.Clone(labels), unlabel...) { // before anything is asked of the server
				if _, err := nodematch.ParseLabels(l); err != nil {
					return &cliError{What: "That is no label", Why: upperFirst(err.Error()) + ".", Fix: "For example:", Cmd: "kild nodes set " + quoteArg(args[0]) + " --label ssd", Code: "usage"}
				}
			}
			if len(labels) > 0 {
				body["addLabels"] = labels
			}
			if len(unlabel) > 0 {
				body["removeLabels"] = unlabel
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
			if cmd.Flags().Changed("carries-ports") {
				if carries = strings.ToLower(carries); carries != "on" && carries != "off" {
					return &cliError{What: fmt.Sprintf("--carries-ports is on or off, not %q", carries), Why: "On: ports of services on other machines may open on it.", Fix: "For example:", Cmd: "kild nodes set " + quoteArg(args[0]) + " --carries-ports on", Code: "usage"}
				}
				body["carriesPorts"] = carries == "on"
			}
			if cmd.Flags().Changed("port-name") {
				body["portName"] = strings.TrimSpace(portName)
			}
			if err := how.into(body, "kild nodes set "+args[0]); err != nil {
				return err
			}
			if len(body) == 0 {
				return &cliError{What: "Nothing to change", Why: "No flag was given.", Fix: "Name what to set:", Cmd: "kild nodes set " + args[0] + " --region eu-west", Code: "usage"}
			}
			// A script that says --public meant it; a person is told what that does first.
			if cmd.Flags().Changed("public") && interactive() {
				title := "Let " + args[0] + " serve public traffic? A router starts there and gets the certificates and private keys of the names it serves. The DNS records Kild keeps get its address too, so ports 80 and 443 have to be open on it."
				if !public {
					title = "Stop serving public traffic from " + args[0] + "? Its address leaves the DNS records Kild keeps, and its router stops. What runs there keeps running."
				}
				if ok, err := mustConfirm("public", title, "kild nodes set "+quoteArg(args[0])); !ok {
					return err
				}
			}
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			if strings.HasPrefix(args[0], "kjt_") { // a machine that joins
				if how.via == "" || len(body) != 1 {
					return &cliError{What: "Only --via works with a join command", Why: args[0] + " is a command that a machine joins with. It has no other settings before it is a node.", Fix: "Let the machine go on over HTTP:", Cmd: "kild nodes set " + args[0] + " --via http", Code: "usage"}
				}
				var t struct {
					Blocked nodeBlocked `json:"blocked"`
				}
				if err := c.do(cmd.Context(), http.MethodPatch, "/v1/nodes/join-tokens/"+url.PathEscape(args[0]), nil, body, &t); err != nil {
					return err
				}
				stderr.step("way", gOK, t.Blocked.next())
				return nil
			}
			again := "kild nodes set " + quoteArg(args[0])
			cmd.LocalFlags().VisitAll(func(f *pflag.Flag) { // Visit finds none: the set is made anew for every call
				switch {
				case !f.Changed, f.Name == "token": // a secret
				case f.Name == "address":
					again += " --address " + quoteArg(strings.Join(addresses, ","))
				default:
					again += " --" + f.Name + "=" + quoteArg(f.Value.String())
				}
			})
			return changeNode(cmd.Context(), c, args[0], body, again)
		},
	}
	how.flags(c)
	c.Flags().StringVar(&region, "region", "", `where the machine is, such as eu-west ("" for none)`)
	c.Flags().StringSliceVar(&labels, "label", nil, "give it a label, such as ssd, comma-separated or repeated; those it has stay")
	c.Flags().StringSliceVar(&unlabel, "remove-label", nil, "take a label away")
	c.Flags().BoolVar(&public, "public", false, "it serves public traffic (--public=false: no longer)")
	c.Flags().StringVar(&carries, "carries-ports", "", "on or off: public ports of services on other machines may open on it")
	c.Flags().StringVar(&portName, "port-name", "", `the name people connect to those ports by, such as tcp.example.com ("": Kild's own, or its address)`)
	c.Flags().StringSliceVar(&addresses, "address", nil, `where visitors reach it, comma-separated or repeated ("": the address its connection comes from)`)
	return c
}

type placeReplica struct {
	Replica    int        `json:"replica"`
	NodeName   string     `json:"nodeName"`
	State      string     `json:"state"`
	Reason     string     `json:"reason"`
	ReplacedAt *time.Time `json:"replacedAt"`
}

type placeVolume struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	NodeName string    `json:"nodeName"`
	State    string    `json:"state"`
	Move     *moveView `json:"move"`
	Kept     []struct {
		Node     string     `json:"node"`
		NodeName string     `json:"nodeName"`
		At       time.Time  `json:"at"`
		Until    *time.Time `json:"until"`
	} `json:"kept"`
}

type moveView struct {
	From      string `json:"from"`
	FromName  string `json:"fromName"`
	To        string `json:"to"`
	ToName    string `json:"toName"`
	State     string `json:"state"`
	Message   string `json:"message"`
	Error     string `json:"error"`
	Cancelled bool   `json:"cancelled"`
	Volumes   []struct {
		Bytes int64 `json:"bytes"`
		Sent  int64 `json:"sent"`
	} `json:"volumes"`
}

func nodeWhereCommand() *cobra.Command {
	return &cobra.Command{
		Use: "where", Short: "Which node each replica and volume of the linked environment is on, and why", Args: cobra.NoArgs,
		Long: `Lists every replica and volume of the linked environment with its node, and why it
is there. Replicas count from 0, as in kild shell --replica. One that waits says
what is wrong with each node. Old copies of moved volumes are listed too.`,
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
						g, on = gActive, "waits" // the reason names every machine
					case "unreachable":
						g, why = gFail, "Its node does not answer; it waits for it"
						if r.ReplacedAt != nil {
							why = "Its node does not answer; it starts elsewhere at " + r.ReplacedAt.Local().Format("15:04")
						}
					}
					rows = append(rows, []string{stdout.glyph(g) + " " + firstNonEmpty(names[s.ResourceID], s.ResourceID), fmt.Sprint(r.Replica), on, stdout.paint(rDim, why)})
				}
			}
			for _, x := range v.Volumes {
				g, why := gOK, "Volume"
				switch {
				case x.Move != nil:
					g, why = gActive, "Volume, on its way to "+x.Move.ToName+": "+x.Move.Message
				case x.State == "unreachable":
					g, why = gFail, "Volume. Its node does not answer, and its service waits for it. What you can do: kild volumes move "+quoteArg(firstNonEmpty(x.Name, x.ID))+" --plan"
				case x.State != "ready":
					g, why = gActive, "Volume, "+x.State
				}
				rows = append(rows, []string{stdout.glyph(g) + " " + firstNonEmpty(x.Name, x.ID), "-", x.NodeName, stdout.paint(rDim, why)})
				for _, k := range x.Kept {
					why := "Old copy from " + copyDate(k.At) + ", kept until you delete it (kild volumes delete-copy " + quoteArg(firstNonEmpty(x.Name, x.ID)) + " " + quoteArg(k.NodeName) + ")"
					if k.Until != nil {
						why = "Old copy from " + copyDate(k.At) + ", deleted " + copyDate(*k.Until)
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
	Volumes  []struct {
		Name string `json:"name"`
	} `json:"volumes"`
	Targets     []moveTarget `json:"targets"`
	Bytes       int64        `json:"bytes"`
	CopySeconds int          `json:"copySeconds"`
	DownSeconds int          `json:"downSeconds"`
	KeepSeconds int64        `json:"keepSeconds"`
	CannotCopy  string       `json:"cannotCopy"`
	Shared      bool         `json:"shared"`
	Move        *moveView    `json:"move"`
	Backup      *struct {
		At time.Time `json:"at"`
	} `json:"backup"`
}

type moveTarget struct {
	Node string `json:"node"`
	Name string `json:"name"`
	Fits bool   `json:"fits"`
	Why  string `json:"why"`
	Kept *struct {
		At    time.Time `json:"at"`
		Until time.Time `json:"until"` // zero: only a person deletes it
	} `json:"kept"`
}

func copyDate(t time.Time) string { return t.Local().Format("Jan 2 15:04") }

// words is what a machine is to a move, for the plan and the picker.
func (t *moveTarget) words() string {
	w := t.Why
	if t.Fits {
		w = "can take it"
	}
	if t.Kept != nil {
		w += "; has a copy from " + copyDate(t.Kept.At)
	}
	return w
}

func (p *movePlanView) target(to string) *moveTarget {
	for i := range p.Targets {
		if t := &p.Targets[i]; t.Node == to || t.Name == to {
			return t
		}
	}
	return nil
}

// nobody says why no machine can take it.
func (p *movePlanView) nobody() string {
	var why []string
	for _, t := range p.Targets {
		if !t.Fits {
			why = append(why, t.Name+": "+t.Why)
		}
	}
	return strings.Join(why, ". ") + "."
}

// estimate is how long a copy and the downtime take, as sentences.
func (p *movePlanView) estimate(svc string) string {
	s := fmt.Sprintf("About %s to copy %s", roughly(p.CopySeconds), humanBytes(p.Bytes))
	if p.Shared {
		s = "Nothing is copied: every machine reaches this storage"
	}
	if p.Running {
		s += fmt.Sprintf(". %s is stopped for about %s", svc, roughly(p.DownSeconds))
	}
	return s + "."
}

// show prints the plan: where it is, where it can go and what that costs.
func (p *movePlanView) show(name, svc string) {
	g, on := gOK, p.FromName
	if p.Lost {
		g, on = gFail, p.FromName+", which does not answer"
	}
	stdout.step(name, g, "On "+on)
	rows := [][]string{}
	for i := range p.Targets {
		t := &p.Targets[i]
		if t.Node == p.From {
			continue
		}
		g := gFail
		if t.Fits {
			g = gOK
		}
		rows = append(rows, []string{stdout.glyph(g) + " " + t.Name, stdout.paint(rDim, t.words())})
	}
	if len(rows) > 0 {
		table(stdout, []string{"NODE", "CAN IT GO THERE"}, rows)
	}
	switch {
	case p.CannotCopy != "":
		stdout.note("", p.CannotCopy)
	case !p.Lost:
		stdout.note("", p.estimate(svc)+" The old copy is kept for "+roughly(int(p.KeepSeconds))+".")
	}
	if p.Backup != nil {
		stdout.note("", "Newest backup: "+copyDate(p.Backup.At))
	}
	if ce := p.refuse(name, "", "copy", false); ce != nil && p.Lost && p.Move == nil { // what to do now
		stdout.step("next", gInfo, ce.Fix)
		stdout.printf("    %s\n", stdout.paint(rAccent, ce.Cmd))
	}
}

// refuse is what the server would refuse after the question: said before it, with the way on.
func (p *movePlanView) refuse(name, to, data string, off bool) *cliError {
	move := "kild volumes move " + quoteArg(name)
	plan := move + " --plan"
	t := p.target(to)
	switch {
	case to != "" && t == nil:
		return &cliError{What: "There is no node " + to, Why: "The machines of this Kild are: " + p.names() + ".", Fix: "Look where it can go:", Cmd: plan, Code: "node_not_found"}
	case t != nil && !t.Fits && (t.Node != p.From || data != "there"):
		return &cliError{What: name + " cannot go to " + t.Name, Why: t.Why + ".", Fix: "Change that, or see where else it can go:", Cmd: plan, Code: "node_does_not_fit"}
	case data == "copy" && p.Lost && !p.Shared:
		e := &cliError{What: p.FromName + " does not answer, so the data of " + name + " cannot be copied from it", Code: "node_unreachable"}
		if p.Backup == nil {
			e.Why = "There is no backup to start from either."
			e.Fix = "Bring that machine back; " + name + " then goes on by itself. If it never comes back, start with nothing:"
			e.Cmd = move + " --empty"
			return e
		}
		e.Fix = "Bring that machine back, or start from the backup of " + copyDate(p.Backup.At) + ":"
		if e.Cmd = move + " --from-backup"; to != "" {
			e.Cmd += " --to " + quoteArg(to)
		}
		return e
	case t == nil && !slices.ContainsFunc(p.Targets, func(t moveTarget) bool { return t.Fits }):
		return &cliError{What: "No node can take " + name + " now", Why: p.nobody(), Fix: "Change what is in the way, or add a machine:", Cmd: "kild nodes add", Code: "no_node_fits"}
	case data == "copy" && !p.Lost && p.CannotCopy != "":
		return &cliError{What: name + " cannot be copied to another machine", Why: p.CannotCopy, Fix: "Back it up, then restore the backup there:", Cmd: move + " --from-backup", Code: "cannot_copy"}
	case data == "copy" && t != nil && t.Kept != nil && t.Kept.Until.IsZero() && !p.Shared:
		return &cliError{What: t.Name + " has a copy of " + name + " that may hold data nothing else has", Why: "It is from " + copyDate(t.Kept.At) + ", and nothing is copied over it.",
			Fix: "Go on with that copy, or delete it first:", Cmd: move + " --to " + quoteArg(t.Name) + " --use-copy\nkild volumes delete-copy " + quoteArg(name) + " " + quoteArg(t.Name), Code: "copy_in_the_way"}
	case data == "empty" && t != nil && t.Kept != nil:
		return &cliError{What: t.Name + " still has a copy of " + name, Why: "It is from " + copyDate(t.Kept.At) + ", so the volume would not start empty.",
			Fix: "Go on with that copy, or delete it first:", Cmd: move + " --to " + quoteArg(t.Name) + " --use-copy\nkild volumes delete-copy " + quoteArg(name) + " " + quoteArg(t.Name), Code: "copy_in_the_way"}
	case data == "backup" && p.Backup == nil:
		return &cliError{What: "There is no backup to start from", Why: "Neither " + name + " nor its service has a backup that succeeded.", Fix: "Bring " + p.FromName + " back, or start with nothing:", Cmd: move + " --empty", Code: "no_backup"}
	case (data == "there" || data == "copy") && p.Lost && (p.Shared || p.CannotCopy != "") && !off && (t == nil || t.Node != p.From):
		e := &cliError{What: p.FromName + " may still be writing to the storage of " + name, Why: "It does not answer Kild, but it may be running, and two machines writing at once would damage the data.",
			Fix: "Switch that machine off, at its provider or by hand. Then say so:", Cmd: move, Code: "source_may_write"}
		if to != "" {
			e.Cmd += " --to " + quoteArg(to)
		}
		e.Cmd += " --use-copy --source-is-off"
		return e
	}
	return nil
}

func (p *movePlanView) names() string {
	var l []string
	for _, t := range p.Targets {
		l = append(l, t.Name)
	}
	return strings.Join(l, ", ")
}

func volumeMoveCommand() *cobra.Command {
	var to string
	var useCopy, fromBackup, empty, cancel, off, noWait, plan bool
	var poll time.Duration
	c := &cobra.Command{
		Use: "move <volume>", Short: "Move a volume and its service to another node (asks first)",
		Long: `Copies the files while the service runs, stops it, copies what changed since, and
starts it on the other node. Until it runs there nothing is given up: a move that
fails or is cancelled leaves the service where it was, with its data. The old copy
stays closed for placement.move.keep_old (1 day).

kild follows the move until it is over. Ctrl+C stops following, not the move: run
the command again without flags to follow it again, or with --cancel to cancel it.
With --json it answers at once and follows nothing.

When the node the volume is on is lost, its data cannot be copied. Bring that node
back, or start from the newest backup on another one with --from-backup. Kild then
restores the backup beside the volume; look at it, then swap it in with
kild backup restores swap.`,
		Example: `  kild volumes move pgdata --plan          # where it can go, and what it costs
  kild volumes move pgdata --to berlin-1
  kild volumes move pgdata                 # follow the move that is on its way
  kild volumes move pgdata --cancel
  kild volumes move pgdata --to berlin-1 --from-backup   # its node is lost`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			r, err := resolveEnvResource(cmd, "volume", firstArg(args))
			if err != nil {
				return err
			}
			at := r.path("volumes", "/move")
			again := "kild volumes move " + quoteArg(r.name)
			if cancel {
				var raw json.RawMessage
				if err := r.c.do(ctx, http.MethodDelete, at, nil, nil, &raw); err != nil {
					return err
				}
				if printed, err := rawOut(raw, &moveView{}); printed || err != nil {
					return err
				}
				stderr.step("move", gOK, "Cancelled: "+r.name+" stays where it was. If its service was stopped already, it starts there again")
				return nil
			}
			var p movePlanView
			var raw json.RawMessage
			if err := r.c.do(ctx, http.MethodGet, at, nil, nil, &raw); err != nil {
				return err
			}
			if err := json.Unmarshal(raw, &p); err != nil {
				return err
			}
			svc := firstNonEmpty(p.Service, r.name)
			data := "copy"
			switch {
			case useCopy:
				data, again = "there", again+" --use-copy"
			case fromBackup:
				data, again = "backup", again+" --from-backup"
			case empty:
				data, again = "empty", again+" --empty"
			}
			if m := p.Move; m != nil && !plan && data == "copy" && (to == "" || to == m.To || to == m.ToName) { // asked again: follow it
				if flagJSON {
					_, err := rawOut(raw, nil)
					return err
				}
				if noWait {
					stderr.step("move", gActive, "On its way to "+m.ToName+": "+m.Message)
					return nil
				}
				return followMove(ctx, r, svc, m, poll)
			}
			if plan {
				if printed, err := rawOut(raw, &p); printed || err != nil {
					return err
				}
				p.show(r.name, svc)
				if p.Move != nil {
					stdout.step("move", gActive, "On its way to "+p.Move.ToName+": "+p.Move.Message)
				}
				return nil
			}
			if p.Move != nil {
				return &cliError{What: r.name + " is on its way to " + p.Move.ToName + " already", Why: p.Move.Message + ".", Fix: "Wait for it, or cancel it first:", Cmd: "kild volumes move " + quoteArg(r.name) + " --cancel", Code: "move_running"}
			}
			if ce := p.refuse(r.name, to, data, off); ce != nil {
				return ce
			}
			if to == "" && interactive() {
				var list []choice
				for i := range p.Targets {
					switch t := &p.Targets[i]; {
					case t.Fits && p.refuse(r.name, t.Name, data, off) == nil:
						ch := choice{key: t.Name, label: t.Name}
						if t.Kept != nil {
							ch.hint = "has a copy from " + copyDate(t.Kept.At)
						}
						list = append(list, ch)
					case t.Node != p.From:
						stderr.step("", gNone, t.Name+stderr.paint(rDim, stderr.dot()+t.words()))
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
				again += " --to " + quoteArg(to)
			}
			if off {
				again += " --source-is-off"
			}
			title := fmt.Sprintf("Move %s from %s to %s?", r.name, p.FromName, firstNonEmpty(to, "the best node"))
			if len(p.Volumes) > 1 {
				var all []string
				for _, v := range p.Volumes {
					all = append(all, v.Name)
				}
				title += " All volumes of " + svc + " move together: " + strings.Join(all, ", ") + "."
			}
			switch data {
			case "backup":
				title += fmt.Sprintf(" The backup of %s is restored there. %s changes only when you swap it in; what was written after that backup stays on %s.", copyDate(p.Backup.At), svc, p.FromName)
			case "there":
				from := "the copy that is there already, as old as it is"
				if t := p.target(to); t != nil && t.Kept != nil {
					from = "its copy from " + copyDate(t.Kept.At)
				}
				if p.Shared {
					from = "the same data, which is on shared storage"
				}
				title += " " + svc + " starts with " + from + "."
				if p.Running {
					title += fmt.Sprintf(" It is stopped for about %s.", roughly(p.DownSeconds))
				}
				if !p.Shared && !p.Lost {
					title += " What was written since then stays on " + p.FromName + " until you delete it."
				}
			case "copy":
				if !p.Lost {
					title += " " + p.estimate(svc)
				}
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
			raw = nil
			if err := r.c.do(ctx, http.MethodPost, at, q, map[string]any{"to": to, "data": data, "sourceIsOff": off}, &raw); err != nil {
				return err
			}
			if printed, err := rawOut(raw, &out); printed || err != nil {
				return err
			}
			if out.Restore != nil {
				stderr.step("restore", gActive, "The backup is being restored there. "+svc+" does not use it yet")
				stderr.step("next", gInfo, "Follow it:  kild backup restores show "+out.Restore.ID)
				stderr.step("", gNone, "Use it:     kild backup restores swap "+out.Restore.ID)
				return nil
			}
			if out.Move == nil {
				return nil
			}
			if out.Move.State == "done" { // only the note where it is changed
				stderr.step("move", gOK, out.Move.Message)
				return nil
			}
			if noWait {
				stderr.step("move", gActive, "On its way to "+out.Move.ToName+". Follow it: kild volumes move "+quoteArg(r.name))
				return nil
			}
			return followMove(ctx, r, svc, out.Move, poll)
		},
	}
	f := c.Flags()
	f.StringVar(&to, "to", "", "the node, by name or id; server is the server's own machine (default: ask, or the best one)")
	f.BoolVar(&plan, "plan", false, "only show where it can go, how long it takes and why other nodes cannot take it")
	f.BoolVar(&useCopy, "use-copy", false, "start with the copy an earlier move left there")
	f.BoolVar(&fromBackup, "from-backup", false, "start from the newest backup: for a volume whose node is lost")
	f.BoolVar(&empty, "empty", false, "start with nothing")
	f.BoolVar(&cancel, "cancel", false, "cancel the move that is on its way")
	f.BoolVar(&off, "source-is-off", false, "I made sure the lost node is switched off (asked for when the volume is on shared storage)")
	f.BoolVar(&noWait, "no-wait", false, "do not follow the move")
	f.DurationVar(&poll, "poll", time.Second, "how often the move is checked while following it; env KILD_POLL")
	c.MarkFlagsMutuallyExclusive("use-copy", "from-backup", "empty", "cancel", "plan")
	return c
}

func volumeDeleteCopyCommand() *cobra.Command {
	return &cobra.Command{
		Use: "delete-copy <volume> <node>", Short: "Delete the copy of a volume that a move left on a node (asks first)",
		Long: `A move leaves the old copy on the node it moved away from, closed, for
placement.move.keep_old (1 day). A copy on a node that was lost when the volume
moved may be newer than the volume, so it is kept until you delete it here. The
volume itself is not touched. kild nodes where lists the copies.`,
		Example: `  kild volumes delete-copy pgdata berlin-1`,
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "volume", args[0])
			if err != nil {
				return err
			}
			what := "deleting the copy of volume " + r.name + " on " + args[1]
			var v struct {
				Volumes []placeVolume `json:"volumes"`
			}
			// Only for the question: what there is to delete is the server's to say.
			if err := r.c.do(cmd.Context(), http.MethodGet, r.envPrefix+"/placement", nil, nil, &v); err != nil {
				return err
			}
			for _, x := range v.Volumes {
				for _, k := range x.Kept {
					if x.ID != r.id || k.Node != args[1] && k.NodeName != args[1] {
						continue
					}
					if what += ", from " + copyDate(k.At); k.Until == nil {
						what += " (it may have data that the volume does not have)"
					}
				}
			}
			if err := confirmDanger(what, r.name, "kild volumes delete-copy "+quoteArg(args[0])+" "+quoteArg(args[1])); err != nil {
				return err
			}
			if err := r.c.do(cmd.Context(), http.MethodDelete, r.path("volumes", "/copies/"+url.PathEscape(args[1])), url.Values{"confirm": {"true"}}, nil, nil); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]string{"volume": r.id, "node": args[1]})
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
	case d < 48*time.Hour:
		return fmt.Sprintf("%.1f h", d.Hours())
	}
	return fmt.Sprintf("%d days", int(d.Hours()/24))
}

// followMove shows a move until it is over; leaving does not stop it.
func followMove(ctx context.Context, r *envResource, svc string, m *moveView, poll time.Duration) error {
	target, said := m.To, ""
	again := "kild volumes move " + quoteArg(r.name)
	sp := stderr.spin("move", "Moving (Ctrl+C stops following; the move goes on)…")
	left := func() error {
		sp.end(gNone, "")
		stderr.note("", "Stopped following; the move goes on. Follow it again: "+again+". Cancel it: "+again+" --cancel")
		return nil
	}
	answered := time.Now()
	for {
		select {
		case <-ctx.Done():
			return left()
		case <-time.After(max(poll, time.Millisecond)):
		}
		var p movePlanView
		if err := r.c.do(ctx, http.MethodGet, r.path("volumes", "/move"), nil, nil, &p); err != nil {
			if ctx.Err() != nil {
				return left()
			}
			var ce *cliError
			away := errors.As(err, &ce) && (ce.Code == "refused" || ce.Code == "timeout" || ce.Code == "unreachable" || ce.Code == "unavailable")
			if away && time.Since(answered) < r.c.timeout { // a restart or a short gap: the server takes the move up again
				sp.set("The server does not answer just now; trying again…")
				continue
			}
			sp.end(gFail, "")
			stderr.note("", "The move goes on without this command. Follow it again: "+again)
			return err
		}
		answered = time.Now()
		if p.Move == nil {
			if p.From == target {
				text := svc + " is on " + p.FromName + " now"
				if t := p.target(m.From); t != nil && t.Kept != nil && !t.Kept.Until.IsZero() {
					text += ". The old copy on " + t.Name + " is deleted " + copyDate(t.Kept.Until)
				}
				sp.end(gOK, text)
				return nil
			}
			sp.end(gFail, "")
			if m.Cancelled {
				return &cliError{What: "The move was cancelled", Why: svc + " is on " + p.FromName + " as before, with its data.", Code: "move_cancelled"}
			}
			why := "The environment's Activity in the dashboard says why."
			if m.Error != "" {
				why = strings.TrimSuffix(m.Error, ".") + "."
			}
			return &cliError{What: "The move was undone", Why: why + " " + svc + " is on " + p.FromName + " as before, with its data.", Fix: "Try again once that is solved:", Cmd: again + " --to " + quoteArg(m.ToName), Code: "move_failed"}
		}
		m = p.Move
		text := m.Message
		if !stderr.tty && text != said { // a log gets each step once, a terminal the spinner
			stderr.step("move", gActive, text)
		}
		said = text
		var sent, all int64
		for _, v := range m.Volumes {
			sent, all = sent+v.Sent, all+v.Bytes
		}
		if m.State == "copying" && all > 0 {
			text += fmt.Sprintf(": %s of about %s", humanBytes(sent), humanBytes(all))
		}
		sp.set(text)
	}
}
