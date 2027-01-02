package api

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/hostmem"
	"github.com/lu2000luk/kild/core/initsys"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/swapfile"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// The swap file that Kild makes on a machine (D475). The machine's agent does it, and answers with a
// code: the words, what to do, and the command for that code are from here. How large it may be, and
// whether its contents can come back without a service being killed, is decided here too.

// SwapFileView is the swap file that Kild made on a machine, or could make there.
type SwapFileView struct {
	State          string `json:"state" enum:"none,adding,on,off,removing,keeping,blocked" doc:"none: there is none, and it can be added. off: it is there and not in use, so add it again to turn it on. keeping: it was being taken away and stays after all, once the program whose memory is being read back is done. blocked: Kild cannot make one there until somebody does what fix says."`
	Path           string `json:"path,omitempty" doc:"Where it is, or would be." example:"/var/lib/kild-agent/kild-swap/swapfile"`
	SizeBytes      uint64 `json:"sizeBytes,omitempty"`
	UsedBytes      uint64 `json:"usedBytes,omitempty" doc:"What is in it. While it is being taken away, what still has to come back into memory."`
	FreeBytes      uint64 `json:"freeBytes" doc:"On its disk now."`
	Device         string `json:"device,omitempty" enum:"nvme,ssd,hdd,card,network,virtual" doc:"The disk it is on. Missing: not known."`
	SuggestedBytes uint64 `json:"suggestedBytes,omitempty" doc:"A sensible size there: memory.swap.suggest_size at most, no more than the machine's memory or a quarter of what is free."`
	LeastBytes     uint64 `json:"leastBytes,omitempty"`
	MostBytes      uint64 `json:"mostBytes,omitempty" doc:"More would leave less than memory.swap.keep_free on that disk."`
	Detail         string `json:"detail,omitempty" doc:"What is in the way, or why the last try did not work."`
	Fix            string `json:"fix,omitempty" doc:"What to do about it."`
	Command        string `json:"command,omitempty" doc:"The command to run on that machine."`
}

// agentSwapFile is the agent connection's part for it (*agent.Client).
type agentSwapFile interface {
	SwapFile(ctx context.Context) (*agentv1.SwapFile, error)
	SetSwapFile(ctx context.Context, r *agentv1.SetSwapFileRequest) (*agentv1.SwapFile, error)
}

var mkswap = hostreq.Package("mkswap", "util-linux mount", "util-linux", "util-linux", "util-linux")

// swapFile asks a machine for its swap file; node: "" for the server's own.
func (s *Server) swapFile(ctx context.Context, node string) (*agentv1.SwapFile, error) {
	c, ok := s.agentOf(node).(agentSwapFile)
	if !ok {
		return nil, errNoAgent
	}
	ctx, cancel := context.WithTimeout(ctx, link.SetCallTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	return c.SwapFile(ctx)
}

var errNoAgent = problem(http.StatusConflict, "no_agent", "There is no agent", "This Kild runs without the kild agent, which would make the file")

// swapFileView is a machine's answer in the words of this server, nil when it did not answer.
func (s *Server) swapFileView(ctx context.Context, node string, x *agentv1.SwapFile, err error, a hostmem.Answer) *SwapFileView {
	on := config.Instance
	size := uint64(deploy.SetSwapSize.Get(s.cfg, on)) //nolint:gosec // bounded by the range
	byHand := ""                                      // for a machine where Kild cannot, and root can
	if a.Swap != nil {
		byHand = a.Swap.Suggest(size, a.TotalBytes).Command
	}
	switch {
	case err == errNoAgent: //nolint:errorlint // this very one
		return &SwapFileView{State: "blocked", Detail: errNoAgent.Detail + ".", Fix: "Run this on the machine instead.", Command: byHand}
	case connect.CodeOf(err) == connect.CodeUnimplemented:
		v := &SwapFileView{State: "blocked", Detail: "The kild agent there is older and cannot make a swap file yet.", Fix: "Restart it, so that it runs this server's version.", Command: initsys.Host().Restart("kild-agent")}
		if node != "" {
			v.Fix, v.Command = "Update it, then add the file.", "kild nodes update "+s.nodes.Name(node)
		}
		return v
	case err != nil:
		return nil
	}
	const most = 1 << 60 // a node can say anything, and not every reader of this takes a larger number
	v := &SwapFileView{State: "none", Path: nodes.Clean(x.GetPath(), 400), SizeBytes: min(x.GetSizeBytes(), most), UsedBytes: min(x.GetUsedBytes(), x.GetSizeBytes(), most), FreeBytes: min(x.GetFreeBytes(), most)}
	if d := x.GetDevice(); slices.Contains([]string{"nvme", "ssd", "hdd", "card", "network", "virtual"}, d) {
		v.Device = d
	}
	code, said := x.GetProblem(), nodes.Clean(x.GetDetail(), 600)
	switch {
	case slices.Contains([]string{swapfile.Adding, swapfile.Removing, swapfile.Keeping}, x.GetDoing()):
		v.State = x.GetDoing()
		return v
	case x.GetOn():
		v.State = "on"
	case v.SizeBytes > 0:
		v.State = "off"
	case code == "" || code == swapfile.Room || code == swapfile.Refused: // it can be tried
		keep := uint64(deploy.SetSwapKeepFree.Get(s.cfg, on)) //nolint:gosec // not negative
		v.LeastBytes, v.MostBytes = hostmem.LeastSwapFile, (v.FreeBytes-min(keep, v.FreeBytes))>>20<<20
		if v.MostBytes < v.LeastBytes {
			v.State, code = "blocked", swapfile.Room
			said = hostmem.Size(v.FreeBytes) + " are free on its disk, and " + hostmem.Size(keep) + " of that have to stay free (memory.swap.keep_free)."
			v.LeastBytes, v.MostBytes = 0, 0
			break
		}
		there := hostmem.Swap{RootFS: nodes.Clean(x.GetFilesystem(), 32), RootFree: v.FreeBytes}
		v.SuggestedBytes = max(v.LeastBytes, min(v.MostBytes, there.Suggest(size, a.TotalBytes).SizeBytes))
	default:
		v.State = "blocked"
	}
	if code != "" {
		s.swapFileWords(ctx, cmp.Or(node, nodes.ServerID), v, code, said, x.GetFilesystem(), byHand)
	}
	return v
}

// swapFileWords says what a code means and what to do about it. An unknown one gets the machine's own words.
func (s *Server) swapFileWords(ctx context.Context, node string, v *SwapFileView, code, said, filesystem, byHand string) {
	if v.Detail = said; said != "" && !strings.HasSuffix(said, ".") {
		v.Detail += "."
	}
	elsewhere := "To put the file on another disk, one with ext4, XFS or Btrfs, set agent.swap.dir to a folder there in the machine's agent.yaml and restart its agent."
	switch code {
	case swapfile.Container:
		v.Detail = "This machine is a container (LXC, Docker or similar), so its swap belongs to the machine around it."
		v.Fix, v.Command = "Give it swap there. On a Proxmox host, with this container's number in place of 100:", "pct set 100 --swap 4096"
	case swapfile.WSL:
		v.Detail = "WSL makes its swap itself."
		v.Fix, v.Command = "Set swap=4GB under [wsl2] in .wslconfig on Windows, then run this there:", "wsl --shutdown"
	case swapfile.NotRoot:
		v.Detail = "The kild agent does not run as root there, and only root may turn swap on."
		v.Fix, v.Command = "Run this on the machine instead.", byHand
	case swapfile.NotLinux:
		v.Detail, v.Fix = "Kild makes swap files on Linux only.", "Let the system there manage its swap."
	case swapfile.Filesystem:
		v.Fix = elsewhere
		if filesystem == "zfs" {
			v.Detail = "Its disk is ZFS, where swap can lock the machine up."
		}
	case swapfile.Folder:
		v.Fix = "Or choose a folder of root's: set agent.swap.dir in the machine's agent.yaml and restart its agent."
	case swapfile.Program:
		v.Fix = "Install it, then try again."
		if facts, ok := s.factsOf(ctx, node)(); ok {
			if st := require.Explain(mkswap, facts, require.Found{}); st.Recipe != "" && len(st.Recipes) > 0 {
				v.Command = st.Recipes[0].Command
			}
		}
	case swapfile.Exists:
		v.Fix, v.Command = "Look at what it is. Once nobody needs it, turn it off and delete it there, then try again.", "swapon --show; sudo ls -l '"+strings.ReplaceAll(v.Path, "'", `'\''`)+"'"
	case swapfile.Room:
		v.Fix, v.Command = "Free some space there, for example images that no service uses. "+elsewhere, "sudo kild agent images prune"
	case swapfile.Memory:
		v.Fix = "Put services to sleep, or restart those with the most in swap, then take the file away again."
	default:
		v.Fix, v.Command = "See what the kernel says about it there, then try again.", "sudo dmesg | tail -n 20"
		if filesystem == "btrfs" {
			v.Fix = "Btrfs takes a swap file only on a single disk, without RAID. " + elsewhere
		}
	}
}

// swapFileAdd and swapFileRemove are what the two operations take.
type swapFileAdd struct {
	ID   string `path:"id" doc:"A node's id or name, or server."`
	Body *struct {
		SizeBytes uint64 `json:"sizeBytes,omitempty" doc:"Between leastBytes and mostBytes. Missing: suggestedBytes."`
	} `required:"false"`
}

type swapFileRemove struct {
	ID string `path:"id" doc:"A node's id or name, or server."`
}

type swapFileOut struct{ Body SwapFileView }

func (s *Server) registerSwapFile() {
	tags := []string{"Nodes"}
	// find is a machine that answers now, as an admin who may change it sees it.
	find := func(ctx context.Context, ref string) (_ context.Context, node, name string, v *HostMemoryView, err error) {
		if ctx, err = s.nodesAdmin(ctx, authz.Manage); err != nil {
			return ctx, "", "", nil, err
		}
		if name = nodes.ServerID; ref != name {
			n, err := s.nodes.Get(ctx, ref)
			if err != nil {
				return ctx, "", "", nil, err
			}
			node, name = n.ID, n.Name
		}
		if v, err = s.memoryView(ctx, node); err == nil && v.SwapFile == nil {
			err = problem(http.StatusServiceUnavailable, "node_unreachable", "The machine does not answer",
				strings.TrimSuffix(cmp.Or(v.Error, name+" did not say anything about its swap"), ".")+". Its swap can be changed once it is back (Settings, Nodes).")
		}
		return ctx, node, name, v, err
	}
	// set asks the agent, after it was noted who did.
	set := func(ctx context.Context, node, name, action string, was *HostMemoryView, r *agentv1.SetSwapFileRequest) (*swapFileOut, error) {
		size := cmp.Or(r.SizeBytes, was.SwapFile.SizeBytes)
		if err := s.recordFirst(ctx, audit.Entry{Action: action, TargetKind: "node", TargetID: cmp.Or(node, nodes.ServerID), TargetName: name, Meta: map[string]any{"size": hostmem.Size(size), "path": was.SwapFile.Path}}); err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), link.SetCallTimeout.Get(s.cfg, config.Instance)) // a closed page does not stop it
		defer cancel()
		defer s.machineChanged(cmp.Or(node, nodes.ServerID))
		x, err := s.agentOf(node).(agentSwapFile).SetSwapFile(ctx, r)
		if err != nil {
			return nil, problem(http.StatusBadGateway, "swap_file_failed", "The machine did not answer", nodes.Clean(connectMsg(err), 600)+". It may have begun all the same: look at Manage swap there before you try again.")
		}
		v := s.swapFileView(ctx, node, x, nil, hostmem.Answer{HostMemory: was.Host})
		if v.Detail != "" && x.GetDoing() == "" {
			return nil, problem(http.StatusConflict, "swap_file_"+map[bool]string{true: "not_added", false: "not_removed"}[r.On], "Nothing was changed", strings.TrimSpace(v.Detail+" "+v.Fix+" "+v.Command))
		}
		return &swapFileOut{*v}, nil
	}

	huma.Register(s.api, huma.Operation{OperationID: "add-swap-file", Method: http.MethodPost, Path: "/v1/nodes/{id}/swap-file", Tags: tags, DefaultStatus: http.StatusAccepted,
		Summary: "Add a swap file on a machine",
		Description: "The machine's agent makes a swap file of its own and turns it on, and does that again whenever the machine starts. Swap that is there already is not touched, and neither is /etc/fstab. " +
			"Answers at once with the state adding: read swapFile of get-host-memory to see how far it is. While the file is being taken away, this keeps it. What services hold in memory can be written to that disk, and it is not encrypted unless the disk is. In the audit log: node.swap_file.add."},
		func(ctx context.Context, in *swapFileAdd) (*swapFileOut, error) {
			ctx, node, name, v, err := find(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			f, size := v.SwapFile, uint64(0)
			if in.Body != nil {
				size = in.Body.SizeBytes
			}
			switch f.State {
			case "blocked":
				return nil, s.fail(problem(http.StatusConflict, "swap_file_blocked", "Kild cannot make a swap file there", strings.TrimSpace(f.Detail+" "+f.Fix+" "+f.Command)))
			case "none":
				if size = cmp.Or(size, f.SuggestedBytes); size < f.LeastBytes || size > f.MostBytes {
					return nil, s.fail(problem(http.StatusUnprocessableEntity, "swap_file_size", "That size does not fit there",
						"A swap file on "+name+" can have "+hostmem.Size(f.LeastBytes)+" to "+hostmem.Size(f.MostBytes)+": "+hostmem.Size(f.FreeBytes)+" are free on its disk, and memory.swap.keep_free of that stays free. "+hostmem.Size(f.SuggestedBytes)+" is a sensible size."))
				}
			default:
				if size != 0 && size != f.SizeBytes {
					return nil, s.fail(problem(http.StatusConflict, "swap_file_exists", "There is one already", name+" has a swap file of "+hostmem.Size(f.SizeBytes)+" from Kild. Take it away first, then add one of another size."))
				}
				if f.State == "on" || f.State == "adding" || f.State == "keeping" {
					return &swapFileOut{*f}, nil
				}
				size = f.SizeBytes // one that was being taken away can be gone by now, and is made again
			}
			out, err := set(ctx, node, name, "node.swap_file.add", v, &agentv1.SetSwapFileRequest{On: true, SizeBytes: size, KeepFreeBytes: uint64(deploy.SetSwapKeepFree.Get(s.cfg, config.Instance))}) //nolint:gosec // not negative
			if err != nil {
				return nil, s.fail(err)
			}
			return out, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "remove-swap-file", Method: http.MethodPost, Path: "/v1/nodes/{id}/swap-file/remove", Tags: tags, DefaultStatus: http.StatusAccepted,
		Summary: "Take Kild's swap file away from a machine",
		Description: "Everything in it goes back into memory first, which can take minutes, and then the file is deleted. Nothing restarts. It is refused while there is too little memory for that (memory.swap.remove_spare_percent), or while a service holds more than its memory limit together with what it has in swap, since the kernel would kill it. " +
			"Answers at once with the state removing: read swapFile of get-host-memory to see how far it is, and add-swap-file keeps the file after all. Swap that Kild did not make stays. In the audit log: node.swap_file.remove."},
		func(ctx context.Context, in *swapFileRemove) (*swapFileOut, error) {
			ctx, node, name, v, err := find(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			switch v.SwapFile.State {
			case "none", "blocked":
				return nil, s.fail(problem(http.StatusConflict, "swap_file_missing", "Kild made no swap file there", name+" has none from Kild. Swap that somebody else set up is turned off there, the way it was set up."))
			case "removing":
				return &swapFileOut{*v.SwapFile}, nil
			}
			if v.SwapFile.UsedBytes > 0 { // what was seen a while ago, or never, is not "nobody needs it"
				if err := s.deploy.MeasureNow(ctx, node); err != nil {
					return nil, s.fail(problem(http.StatusServiceUnavailable, "swap_file_unsure", "It is not known whether a service needs it",
						"A container component on "+name+" does not say how much its services have in swap ("+strings.TrimSuffix(nodes.Clean(connectMsg(err), 400), ".")+"). Without swap the kernel would kill one that holds more than its memory limit. See Settings, Components, then try again."))
				}
				if v.Swap, err = s.deploy.SwapState(ctx, node, hostmem.Answer{HostMemory: v.Host, Swap: &v.Swap.Swap}); err != nil {
					return nil, s.fail(err)
				}
			}
			if held := needSwap(v); len(held) > 0 {
				return nil, s.fail(problem(http.StatusConflict, "swap_file_needed", plural(len(held), "A service needs it", "Services need it"),
					"Without swap the kernel would kill "+strings.Join(held, ", ")+" on "+name+": with what "+plural(len(held), "it has", "they have")+" in swap, "+plural(len(held), "it holds", "each holds")+" more than its memory limit. Restart "+plural(len(held), "it", "them")+" or raise the limit (Settings, Resources), then try again."))
			}
			spare := v.Host.TotalBytes / 100 * uint64(deploy.SetSwapSpare.Get(s.cfg, config.Instance)) //nolint:gosec // 1..90
			out, err := set(ctx, node, name, "node.swap_file.remove", v, &agentv1.SetSwapFileRequest{SpareBytes: spare})
			if err != nil {
				return nil, s.fail(err)
			}
			return out, nil
		})
}

// needSwap are the services that would be killed without Kild's swap file, none when other swap has room for what is in it.
func needSwap(v *HostMemoryView) (names []string) {
	var room uint64
	for _, a := range v.Swap.Areas {
		if a.Name != v.SwapFile.Path && a.Speed != "memory" {
			room += a.SizeBytes - min(a.UsedBytes, a.SizeBytes)
		}
	}
	for _, x := range v.Swap.Services {
		if x.NeedsSwap && room < v.SwapFile.UsedBytes {
			names = append(names, x.Name)
		}
	}
	return names
}
