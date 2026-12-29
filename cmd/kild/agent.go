//go:build !usercli

package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/agent"
	"github.com/lu2000luk/kild/core/buildhost"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/initsys"
	"github.com/lu2000luk/kild/core/slowhost"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/plugins/container/container"
	sdk "github.com/lu2000luk/kild/sdk/go"

	// Host-side components the agent runs (agent.HostSide).
	_ "github.com/lu2000luk/kild/plugins/volume/btrfs"
	_ "github.com/lu2000luk/kild/plugins/volume/dir"
	_ "github.com/lu2000luk/kild/plugins/volume/image"
	_ "github.com/lu2000luk/kild/plugins/volume/zfs"
)

// agentConfig is /etc/kild/agent.yaml (optional) plus KILD_* env.
func agentConfig(path string) (*config.Resolver, error) {
	file, err := loadFile(path)
	if err != nil {
		return nil, err
	}
	return config.NewResolver(config.NewMemStore(), file), nil // in memory: only slowhost.MeasureOnce sets something
}

func init() {
	var cfgPath, logLevel string
	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Run the privileged node agent (root): images, containers, volumes",
		Long: `Runs the agent: the only root process. It serves kild.agent.v1 on a unix
socket (agent.socket.path, default /run/kild/agent.sock) for the server, owns the
image store, and supervises the host-side components (c/container, v/dir).

Workloads are never its children: stopping, restarting or upgrading the agent
leaves them running, and they are re-adopted on the next start.

Settings come from /etc/kild/agent.yaml and KILD_* variables
(e.g. KILD_AGENT_SOCKET_PATH, KILD_AGENT_STATE_DIR).`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := agentConfig(cfgPath)
			if err != nil {
				return err
			}
			exe, err := os.Executable()
			if err == nil {
				exe, err = filepath.EvalSymlinks(exe)
			}
			if err != nil {
				return fmt.Errorf("find the kild binary to start components: %w", err)
			}
			agent.Version = versionString()
			log := newLogger(logLevel)
			slowhost.MeasureOnce(cfg, runtime.GOARCH, log) // the server's setting does not reach the components this process starts
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return agent.Run(ctx, agent.Options{Config: cfg, Logger: log, Exe: exe, Args: []string{"agent", "component"}})
		},
	}
	cmd.PersistentFlags().StringVar(&cfgPath, "config", "/etc/kild/agent.yaml", "agent settings file (missing is fine)")
	cmd.Flags().StringVar(&logLevel, "log-level", "info", "debug, info, warn or error")

	cmd.AddCommand(&cobra.Command{
		Use:    "component <id>",
		Short:  "Run a host-side component in process mode (started by the agent)",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		Run: func(_ *cobra.Command, args []string) {
			f, ok := sdk.Builtin(args[0])
			if !ok {
				fmt.Fprintf(os.Stderr, "unknown component %q (built-ins: %s)\n", args[0], strings.Join(sdk.Builtins(), ", "))
				os.Exit(1)
			}
			sdk.Main(f)
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:    agent.BuildInitArg + " <folder> [builder...]",
		Short:  "First process of a build for another machine (started by the agent)",
		Hidden: true, DisableFlagParsing: true,
		RunE: func(_ *cobra.Command, args []string) error { return buildhost.Init(args) },
	})
	cmd.AddCommand(agentStatusCmd(&cfgPath), agentImagesCmd(&cfgPath))
	root.AddCommand(cmd)

	// A containerd shim runs `kild log-driver <dir>` as a workload's logging driver.
	root.AddCommand(&cobra.Command{
		Use: container.LogDriverArg + " <dir>", Hidden: true, Args: cobra.ExactArgs(1),
		Short: "Logging driver for workloads (started by containerd shims)",
		Run:   func(_ *cobra.Command, args []string) { container.RunLogDriver(args[0]) },
	})
}

func dialAgent(cfgPath string) (*agent.Client, error) {
	cfg, err := agentConfig(cfgPath)
	if err != nil {
		return nil, err
	}
	return agent.Dial(agent.SetSocket.Get(cfg, config.Instance), agent.TokenPath(cfg))
}

func agentStatusCmd(cfgPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show the agent's checks and host components",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, err := dialAgent(*cfgPath)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			info, err := cl.Agent.GetInfo(ctx, connect.NewRequest(&agentv1.GetInfoRequest{}))
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			i := info.Msg
			_, _ = fmt.Fprintf(out, "agent %s on %s (%s, kernel %s, %s)\n\n", i.Version, i.Hostname, i.Os, i.Kernel, strings.ToLower(strings.TrimPrefix(i.Architecture.String(), "ARCHITECTURE_")))
			for _, c := range i.Checks {
				mark, text := "✓", c.Detail
				if !c.Ok {
					mark, text = "✗", c.Fix
				}
				_, _ = fmt.Fprintf(out, "  %s %-16s %s\n", mark, c.Name, text)
			}
			if n := i.GetNode(); n != nil {
				mark := "✓"
				if n.State != "connected" {
					mark = "✗"
				}
				_, _ = fmt.Fprintf(out, "\nnode of another Kild:\n  %s %s (%s) %s to %s\n", mark, n.Name, n.NodeId, n.State, n.Server)
				if n.Detail != "" {
					_, _ = fmt.Fprintf(out, "    %s\n", n.Detail)
				}
				if n.State != "connected" {
					_, _ = fmt.Fprintf(out, "    its log: %s\n", initsys.Host().Logs("kild-agent", 50))
				}
			}
			comps, err := cl.Agent.ListComponents(ctx, connect.NewRequest(&agentv1.ListComponentsRequest{}))
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintln(out, "\ncomponents:")
			for _, c := range comps.Msg.Components {
				_, _ = fmt.Fprintf(out, "  %-12s %-14s %s %s\n", c.Name, c.Component, c.State, c.Reason)
			}
			return nil
		},
	}
}

func agentImagesCmd(cfgPath *string) *cobra.Command {
	cmd := &cobra.Command{Use: "images", Short: "List, pull, remove and prune the node's images"}
	var asJSON bool
	ls := &cobra.Command{
		Use: "ls", Short: "List images",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, err := dialAgent(*cfgPath)
			if err != nil {
				return err
			}
			res, err := cl.Agent.ListImages(cmd.Context(), connect.NewRequest(&agentv1.ListImagesRequest{}))
			if err != nil {
				return err
			}
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(res.Msg.Images)
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 2, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "IMAGE\tSIZE\tCREATED\tIN USE\tNAMESPACE")
			for _, im := range res.Msg.Images {
				_, _ = fmt.Fprintf(w, "%s\t%.1f MB\t%s\t%v\t%s\n", im.Ref, float64(im.SizeBytes)/1e6, time.UnixMilli(im.CreatedAtMs).Format(time.DateTime), im.InUse, cmp.Or(im.Namespace, "-"))
			}
			return w.Flush()
		},
	}
	ls.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	var arch string
	pull := &cobra.Command{
		Use: "pull <ref>", Short: "Pull an image for this node (or --arch)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := dialAgent(*cfgPath)
			if err != nil {
				return err
			}
			a := containerv1.Architecture(containerv1.Architecture_value["ARCHITECTURE_"+strings.ToUpper(arch)])
			stream, err := cl.Agent.PullImage(cmd.Context(), connect.NewRequest(&agentv1.PullImageRequest{Ref: args[0], Architecture: a}))
			if err != nil {
				return err
			}
			return printPull(cmd.OutOrStdout(), stream)
		},
	}
	pull.Flags().StringVar(&arch, "arch", "", "amd64, arm64 or riscv64 (default: this node's)")
	var ns string
	rm := &cobra.Command{
		Use: "rm <ref>", Short: "Remove an image no workload uses", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := dialAgent(*cfgPath)
			if err != nil {
				return err
			}
			_, err = cl.Agent.RemoveImage(cmd.Context(), connect.NewRequest(&agentv1.RemoveImageRequest{Ref: args[0], Namespace: ns}))
			return err
		},
	}
	rm.Flags().StringVar(&ns, "namespace", "", "the containerd namespace `ls` shows (a sandbox image's); default: the agent's own")
	var dry bool
	var keep []string
	var minAge time.Duration
	prune := &cobra.Command{
		Use: "prune", Short: "Remove images no workload uses (older than image.gc.min_age)",
		Long: "Removes the images no service or sandbox uses, older than image.gc.min_age, in the agent's containerd namespace and in those of its " +
			"c/container, c/gvisor and c/microvm instances (where sandboxes' and microVMs' images live). Images a workload uses are kept and listed with who uses them. " +
			"So are those of sleeping, paused and starting services, unless the disk is below image.pull.min_free_gib and image.gc.needed_when_full is on: then they go last.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, err := dialAgent(*cfgPath)
			if err != nil {
				return err
			}
			res, err := cl.Agent.PruneImages(cmd.Context(), connect.NewRequest(&agentv1.PruneImagesRequest{Keep: keep, DryRun: dry, MinAgeMs: minAge.Milliseconds()}))
			if err != nil {
				return err
			}
			verb := "removed"
			if dry {
				verb = "would remove"
			}
			for _, r := range res.Msg.Removed {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s %s\n", verb, r)
			}
			for _, im := range res.Msg.InUse {
				where := ""
				if im.Namespace != "" {
					where = " (namespace " + im.Namespace + ")"
				}
				who := "a workload"
				if len(im.Workloads) > 0 {
					who = strings.Join(im.Workloads, ", ") // a sandbox's workload id is its sandbox id
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "kept %s%s: used by %s; delete or redeploy it first to free this image\n", im.Ref, where, who)
			}
			for _, ref := range res.Msg.Needed {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "kept %s: a sleeping, paused or starting service needs it; `kild agent images rm` removes it all the same, and the service then pulls it again\n", ref)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s %d images, about %.1f MB; kept %d in use\n", verb, len(res.Msg.Removed), float64(res.Msg.ReclaimedBytes)/1e6, len(res.Msg.InUse))
			return nil
		},
	}
	prune.Flags().BoolVar(&dry, "dry-run", false, "only list what would be removed")
	prune.Flags().StringSliceVar(&keep, "keep", nil, "images to keep regardless")
	prune.Flags().DurationVar(&minAge, "min-age", 0, "override image.gc.min_age (e.g. 1h)")
	cmd.AddCommand(ls, pull, rm, prune)
	return cmd
}

func printPull(out io.Writer, stream *connect.ServerStreamForClient[agentv1.PullImageResponse]) error {
	last := ""
	for stream.Receive() {
		m := stream.Msg()
		line := m.Status
		if m.TotalBytes > 0 {
			line = fmt.Sprintf("%s %.1f/%.1f MB", m.Status, float64(m.DoneBytes)/1e6, float64(m.TotalBytes)/1e6)
		}
		if line != last {
			_, _ = fmt.Fprintln(out, line)
			last = line
		}
		if m.Image != nil {
			_, _ = fmt.Fprintf(out, "%s %s\n", m.Image.Ref, m.Image.Digest)
		}
	}
	return stream.Err()
}
