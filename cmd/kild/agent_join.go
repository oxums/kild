//go:build !usercli

package main

// kild agent join | leave: this machine becomes a node of another Kild, or
// stops being one (core/agent/remote.go, D350). The installer's --node runs join.

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/agent"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/initsys"
	nodelink "github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/sandbox"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

const joinTokenEnv = "KILD_JOIN_TOKEN"

func init() {
	var o agent.JoinOptions
	var wait time.Duration
	var check bool
	join := &cobra.Command{
		Use:   "join [token] --server <address>",
		Short: "Make this machine a node of another Kild (root)",
		Long: `Trades a join token for this machine's own certificate and connects its agent
to that Kild. Get the whole command there: Settings, Nodes, Add a node, or
kild nodes add. A token works once.

The token carries the hash of the server's certificate: this machine checks it
before it sends the secret, so nobody in between can take part. The agent dials
out; no port has to be open here.

--via says how it connects, now and later. tcp is faster, which counts most for
built images, and takes an address that leads straight to the server. http is
slower and takes the https:// address the dashboard opens with. No port has to be
open on the server for it, and it works through Cloudflare Tunnel, a reverse
proxy, and a proxy this machine has to use. tailscale is tcp to the server's
Tailscale address: this machine's own Tailscale has to be signed in to the same
tailnet. Where tcp or tailscale does not get through, this command says why, on
the server too, and waits: it goes on once the way is open, or once somebody
picks Use HTTP instead there. The way can be changed later with
kild nodes set <node> --via.

A token on the command line is visible to other users of this machine while the
command runs. To avoid that, pass it in ` + joinTokenEnv + `, or as - on standard input.`,
		Example: `  echo kjn1_... | sudo kild agent join - --server https://kild.example.com
  echo kjn1_... | sudo kild agent join - --server 203.0.113.7
  echo kjn1_... | sudo kild agent join - --via tcp --server 10.0.0.1 --server https://kild.example.com
  echo kjn1_... | sudo kild agent join - --via tailscale --server 100.64.0.2
  echo kjn1_... | sudo kild agent join - --server 203.0.113.7 --replace
  echo kjn1_... | sudo kild agent join - --server https://kild.example.com --check`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := noServerHere(gatherModeFacts()); err != nil {
				return err
			}
			token, err := joinToken(first(args), cmd.InOrStdin())
			if err != nil {
				return err
			}
			if len(o.Servers) == 0 {
				return &cliError{What: "The server's address is missing", Why: "This machine has to know where to connect.", Fix: "Copy the whole command from Settings, Nodes, Add a node, or add:", Cmd: "--server <address>", Code: "usage"}
			}
			cfgPath, _ := cmd.Flags().GetString("config")
			cfg, err := agentConfig(cfgPath)
			if err != nil {
				return err
			}
			agent.Version = versionString()
			o.Token = token
			if o.Via, err = reachServer(cmd.Context(), cfg, o); err != nil {
				return err
			}
			if check {
				stdout.printf("%s\n", o.Via) // the installer joins that way
				return nil
			}
			sp := stderr.spin("join", "Checking the server's certificate, then joining…")
			id, err := agent.Join(cmd.Context(), cfg, o)
			if err != nil {
				sp.end(gFail, "")
				return joinProblem(err)
			}
			sp.end(gOK, "This machine is node "+id.Name+stderr.paint(rDim, stderr.dot()+id.NodeID))
			return waitLinked(cmd.Context(), cfgPath, id, wait)
		},
	}
	join.Flags().StringVar(&o.Via, "via", "", "how this machine connects: tcp (faster, best for moving built images), http (slower, works without an open port) or tailscale (tcp over the tailnet both machines are on); empty: where the first --server leads")
	join.Flags().StringSliceVar(&o.Servers, "server", nil, "for tcp the server's own host or IP, with a port when it is not "+nodelink.DefaultPort+"; for http the dashboard's address, with https:// in front; for tailscale the server's address on the tailnet. Several are tried in order. With tcp and tailscale an https:// address is only where this machine says that they are blocked")
	join.Flags().BoolVar(&o.Replace, "replace", false, "join again in the place of the node this machine was, or the one the command was made for")
	join.Flags().BoolVar(&o.Separate, "separate", false, "join as a node of its own although this machine looks like one that joined (copied from the same image)")
	join.Flags().BoolVar(&check, "check", false, "only look whether the server can be reached from here and is the right one, and print the way to join by; the token stays unused and nothing changes")
	join.Flags().DurationVar(&wait, "wait", 30*time.Second, "how long to wait for the agent to connect; 0: do not wait")
	join.MarkFlagsMutuallyExclusive("replace", "separate")

	var keep bool
	leave := &cobra.Command{
		Use:   "leave",
		Short: "Stop being a node: remove what the other Kild ran here, and its certificate (root)",
		Long: `Lists the services, databases and sandboxes the other Kild left on this machine,
stops and deletes them after you confirm, and deletes this machine's certificate,
so it never connects again. If this machine served public traffic, its router
stops and the websites' certificates and keys are deleted here, with --keep too.
The data in volumes, files of dev boxes and saved snapshots stay in the agent's
directory.

While the server still knows this node, remove it there instead (kild nodes
remove <name>): that deletes everything here in an orderly way.`,
		Example: `  sudo kild agent leave
  sudo kild agent leave --keep   # only disconnect; what runs here goes on`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfgPath, _ := cmd.Flags().GetString("config")
			return leaveKild(cmd.Context(), cfgPath, keep)
		},
	}
	leave.Flags().BoolVar(&keep, "keep", false, "leave what runs here running")

	for _, c := range root.Commands() {
		if c.Name() == "agent" {
			c.AddCommand(cli(join), cli(leave))
		}
	}
}

// noServerHere refuses to join from a machine that runs a Kild server: its agent
// is that server's, and joining would hand the machine to the other Kild's admins.
func noServerHere(f modeFacts) error {
	where := f.Unit
	for _, m := range f.Markers {
		if !m.Node {
			where = m.Path
		}
	}
	if where == "" {
		return nil
	}
	return &cliError{What: "This machine runs a Kild server", Why: "As a node its agent would work for the other Kild, whose admins could then reach what this server runs (found " + where + ").",
		Fix: "Join from another machine. If this server is no longer needed, take it off first:", Cmd: "sudo sh install.sh --uninstall", Code: "server_here"}
}

// joinToken takes the token from the argument, standard input (-) or the environment.
func joinToken(arg string, in io.Reader) (string, error) {
	if arg == "-" {
		line, err := bufio.NewReader(io.LimitReader(in, 4096)).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", fmt.Errorf("read the token from standard input: %w", err)
		}
		arg = line
	}
	if arg = strings.TrimSpace(arg); arg == "" {
		arg = strings.TrimSpace(os.Getenv(joinTokenEnv))
	}
	if arg == "" {
		return "", &cliError{What: "The join token is missing", Why: "It proves to the server that this machine may join.", Fix: "On the server open Settings, Nodes, Add a node, or run:", Cmd: "kild nodes add", Code: "usage"}
	}
	return arg, nil
}

// reachServer finds out by which way this machine joins. Somebody at a terminal
// can still open the port, or pick HTTP on the server, so there it waits.
func reachServer(ctx context.Context, cfg *config.Resolver, o agent.JoinOptions) (string, error) {
	sp := stderr.spin("server", "Looking for the server…")
	var blocked func(error)
	if stderr.tty && !flagJSON {
		blocked = func(err error) {
			sp.end(gWarn, nodelink.Word(cmp.Or(o.Via, nodelink.ViaTCP))+" does not get through")
			stderr.note("", upperFirst(err.Error())+". Or pick Use HTTP instead in the dashboard, under Add a node. This goes on by itself then.")
			sp = stderr.spin("server", "Waiting (Ctrl+C stops)…")
		}
	}
	via, err := agent.Reach(ctx, cfg, o, blocked)
	if err != nil {
		sp.end(gFail, "")
		if _, refused := nodelink.RefusalOf(err); refused || ctx.Err() != nil {
			return "", joinProblem(err)
		}
		return "", &cliError{What: "This machine does not reach the server", Why: upperFirst(err.Error()) + ".", Code: "server_unreachable", err: err}
	}
	sp.end(gOK, "The server answers over "+nodelink.Word(via))
	return via, nil
}

func joinProblem(err error) error {
	e := &cliError{What: "This machine did not join", Why: err.Error(), Code: "join_failed", err: err}
	if r, ok := nodelink.RefusalOf(err); ok {
		e.Why, e.Fix, e.Code = upperFirst(r.Message)+".", r.Fix, r.Code
	}
	return e
}

// waitLinked shows the agent connecting: a running agent notices the join by itself.
func waitLinked(ctx context.Context, cfgPath string, id *nodelink.Identity, wait time.Duration) error {
	if wait <= 0 {
		return nil
	}
	sp := stderr.spin("agent", "Connecting…")
	last := ""
	for end := time.Now().Add(wait); time.Now().Before(end); {
		cl, err := dialAgent(cfgPath)
		if err == nil {
			var info *connect.Response[agentv1.GetInfoResponse]
			if info, err = cl.Agent.GetInfo(ctx, connect.NewRequest(&agentv1.GetInfoRequest{})); err == nil {
				if n := info.Msg.GetNode(); n.GetNodeId() == id.NodeID {
					if n.GetState() == "connected" {
						sp.end(gOK, "Connected to "+n.GetServer())
						stderr.note("", "See it on the server: Settings, Nodes, or kild nodes show "+id.Name)
						return nil
					}
					last = n.GetDetail()
				}
			}
		}
		if err != nil {
			last = err.Error()
		}
		select {
		case <-ctx.Done():
			sp.end(gNone, "")
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	sp.end(gWarn, "It joined, and its agent is not connected yet")
	if last != "" {
		stderr.note("", upperFirst(last))
	}
	k := initsys.Host()
	stderr.note("", "The agent keeps trying by itself. Start it: "+k.Hint("start", agent.UnitName())+"; its log: "+k.Logs(agent.UnitName(), 50))
	return nil
}

// left is a workload of the other Kild on this machine.
type left struct {
	name, kind, handle, state string
	backend                   containerv1connect.ContainerServiceClient
}

func leaveKild(ctx context.Context, cfgPath string, keep bool) error {
	cfg, err := agentConfig(cfgPath)
	if err != nil {
		return err
	}
	id, err := agent.Identity(cfg)
	if err != nil && !flagYes {
		return err // damaged or not readable: --yes deletes it all the same
	}
	if id == nil && err == nil {
		stderr.step("leave", gInfo, "This machine is not a node of another Kild: nothing to do")
		return nil
	}
	name := "this node"
	if id != nil {
		name = id.Name
	}
	var work []left
	if !keep {
		cl, derr := dialAgent(cfgPath)
		if derr == nil {
			work, derr = leftHere(ctx, cl)
		}
		if derr != nil {
			return &cliError{What: "Cannot see what still runs here", Why: "The kild agent did not answer: " + derr.Error(),
				Fix: "Start it and try again, or only disconnect with --keep:", Cmd: initsys.Host().Hint("start", agent.UnitName()) + "\nsudo kild agent leave", Code: "agent_unreachable", err: derr}
		}
		if info, err := cl.Agent.GetInfo(ctx, connect.NewRequest(&agentv1.GetInfoRequest{})); err == nil && info.Msg.GetNode().GetState() == "connected" {
			stderr.step("leave", gWarn, "The server still counts "+name+" as a node. Removing it there (kild nodes remove "+name+") deletes what runs here in an orderly way")
		}
	}
	for _, w := range work {
		stderr.step("", gNone, w.name+stderr.paint(rDim, stderr.dot()+w.kind+stderr.dot()+w.state))
	}
	what := "disconnecting " + name + " and deleting its certificate"
	if len(work) > 0 {
		what += ", and stopping and deleting the " + plural(len(work), "container") + " listed above (data in volumes stays)"
	}
	stderr.step("leave", gInfo, "If this machine serves public traffic, that ends: its router and the websites' certificates are deleted here too")
	if err := confirmDanger(what, name, "sudo kild agent leave"); err != nil {
		return err
	}
	// The certificate goes first: a server that still knows this node must not start something in between.
	if err := agent.Forget(cfg); err != nil {
		return fmt.Errorf("delete this machine's certificate: %w (run as root)", err)
	}
	stderr.step("leave", gOK, "Deleted the certificate: this machine never connects as "+name+" again")
	if !keep { // the server could still start something until the agent hung up
		if cl, err := dialAgent(cfgPath); err == nil {
			waitUnlinked(ctx, cl, 5*nodelink.SetIdentityPoll.Get(cfg, config.Instance))
			if now, err := leftHere(ctx, cl); err == nil {
				work = now
			}
		}
	}
	failed := 0
	for _, w := range work {
		if _, err := w.backend.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: w.handle})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
			failed++
			stderr.step("leave", gFail, "Could not delete "+w.name+": "+err.Error())
			continue
		}
		stderr.step("leave", gOK, "Deleted "+w.name)
	}
	stderr.note("", "On the server, if it still lists this machine: kild nodes remove "+name)
	if id != nil && agent.OnServersTailnet(id) {
		stderr.note("", "Tailscale stays as it is, so this machine is still on the tailnet. To take it off that too: sudo tailscale logout")
	}
	stderr.note("", "The data in volumes, files of dev boxes and snapshots are kept in "+agent.StateDir(cfg)+". To take Kild off this machine: install.sh --node --uninstall (add --purge to delete those files)")
	if failed > 0 {
		return fmt.Errorf("%s could not be deleted; the certificate is gone. Look at the agent's log (%s) and see what is left with: sudo ctr namespaces ls, then sudo ctr -n <namespace> containers ls", plural(failed, "container"), initsys.Host().Logs(agent.UnitName(), 50))
	}
	return nil
}

// waitUnlinked waits until the agent has noticed that this machine is no node any more.
func waitUnlinked(ctx context.Context, cl *agent.Client, most time.Duration) {
	for end := time.Now().Add(most); time.Now().Before(end) && ctx.Err() == nil; time.Sleep(200 * time.Millisecond) {
		if info, err := cl.Agent.GetInfo(ctx, connect.NewRequest(&agentv1.GetInfoRequest{})); err != nil || info.Msg.GetNode() == nil {
			return
		}
	}
}

// leftHere lists what a Kild runs on this machine, over every container backend
// the agent runs. Everything a server starts carries a label of Kild's.
func leftHere(ctx context.Context, cl *agent.Client) ([]left, error) {
	comps, err := cl.Components(ctx)
	if err != nil {
		return nil, err
	}
	var out []left
	for _, c := range comps {
		if !strings.HasPrefix(c.Component, "c/") {
			continue
		}
		conn := cl.Conn(c.Name)
		b := containerv1connect.NewContainerServiceClient(conn.HTTPClient, conn.BaseURL)
		res, err := b.List(ctx, connect.NewRequest(&containerv1.ListRequest{}))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.Name, err)
		}
		for _, w := range res.Msg.Workloads {
			labels := w.GetSpec().GetLabels()
			if labels[deploy.LabelVM] != "" { // its disk is somebody's data, and goes with it
				stderr.note("", "The virtual machine "+sanitize(w.Handle)+" and its disk are left as they are. If nobody needs it: sudo incus list --all-projects shows its project, then sudo incus delete --force --project <project> "+sanitize(w.Handle))
				continue
			}
			name, kind := labels[sandbox.LabelSandbox], "sandbox"
			if name == "" {
				if !slices.ContainsFunc(slices.Collect(maps.Keys(labels)), func(k string) bool { return strings.HasPrefix(k, "kild.") }) {
					continue // not Kild's, so not this command's to delete
				}
				name, kind = firstNonEmpty(w.GetSpec().GetEnv()["KILD_SERVICE_NAME"], labels[deploy.LabelResource], w.WorkloadId, w.Handle), "service"
			}
			state := strings.ToLower(strings.TrimPrefix(w.State.String(), "WORKLOAD_STATE_"))
			if w.State == containerv1.WorkloadState_WORKLOAD_STATE_UNSPECIFIED {
				state = "state unknown"
			}
			out = append(out, left{name: sanitize(name), kind: kind, handle: w.Handle, state: state, backend: b})
		}
	}
	return out, nil
}
