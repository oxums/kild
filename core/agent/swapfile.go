package agent

import (
	"cmp"
	"context"
	"errors"
	"path/filepath"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/swapfile"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
)

// The swap file (D475): made, kept on and taken away here, because that takes
// root. The server says how large it is and how much must stay free.

var (
	setSwapDir = config.NewString("agent.swap.dir", "",
		config.Desc("Folder for the swap file", "Where the agent puts the swap file that an admin adds on the machine's page, in a folder kild-swap of its own: on a faster disk, for example. The folder must exist, be on ext4, XFS or Btrfs, and belong to root. A file that is there already stays where it is. Empty: the agent state directory."))
	setSwapCheck = config.NewDuration("agent.swap.check_interval", 500*time.Millisecond, config.UnitOf("ms"), config.Range(50, 60_000), config.IsAdvanced(),
		config.Desc("Watch the memory while swap goes", "While the swap file is being taken away, its contents go back into memory. The agent looks this often how much is left, and stops in time."))
	setSwapRetry = config.NewDuration("agent.swap.retry", 15*time.Minute, config.UnitOf("ms"), config.Range(1000, 86_400_000), config.IsAdvanced(),
		config.Desc("Try the swap file again", "How long the agent waits before it tries again by itself to turn on a swap file that it could not turn on, for example because its disk was not there yet."))
)

func newSwapFile(ctx context.Context, a *Agent) *swapfile.Manager {
	return swapfile.New(ctx, swapfile.Options{
		Note: filepath.Join(StateDir(a.cfg), "swap.json"),
		Dir: func() string {
			return filepath.Join(cmp.Or(setSwapDir.Get(a.cfg, config.Instance), StateDir(a.cfg)), "kild-swap")
		},
		Check:   func() time.Duration { return setSwapCheck.Get(a.cfg, config.Instance) },
		Retry:   func() time.Duration { return setSwapRetry.Get(a.cfg, config.Instance) },
		Log:     a.log,
		Machine: swapfile.Here(),
	})
}

// swapFile is how it is now. failed: what was wrong with the request itself.
func (a *Agent) swapFile(failed error) *agentv1.SwapFile {
	s := a.swap.State()
	out := &agentv1.SwapFile{Path: s.Path, SizeBytes: s.Size, UsedBytes: s.Used, On: s.On, Doing: s.Doing, Filesystem: s.Filesystem, Device: s.Device, FreeBytes: s.Free}
	err := failed
	if err == nil {
		err = s.Err
	}
	if err != nil {
		out.Problem, out.Detail = swapfile.Refused, err.Error()
		var p *swapfile.Problem
		if errors.As(err, &p) {
			out.Problem = p.Code
		}
	}
	return out
}

func (s *service) GetSwapFile(context.Context, *connect.Request[agentv1.GetSwapFileRequest]) (*connect.Response[agentv1.GetSwapFileResponse], error) {
	return connect.NewResponse(&agentv1.GetSwapFileResponse{File: s.a.swapFile(nil)}), nil
}

func (s *service) SetSwapFile(_ context.Context, req *connect.Request[agentv1.SetSwapFileRequest]) (*connect.Response[agentv1.SetSwapFileResponse], error) {
	r := req.Msg
	var err error
	if r.On {
		err = s.a.swap.Add(r.SizeBytes, r.KeepFreeBytes)
	} else {
		err = s.a.swap.Remove(r.SpareBytes)
	}
	s.a.log.Info("swap file asked for", "on", r.On, "bytes", r.SizeBytes, "err", err)
	return connect.NewResponse(&agentv1.SetSwapFileResponse{File: s.a.swapFile(err)}), nil
}

// SwapFile is the swap file that Kild made on the client's machine.
func (c *Client) SwapFile(ctx context.Context) (*agentv1.SwapFile, error) {
	res, err := c.Agent.GetSwapFile(ctx, connect.NewRequest(&agentv1.GetSwapFileRequest{}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetFile(), nil
}

// SetSwapFile has it made or taken away. What was wrong with that there is in the answer.
func (c *Client) SetSwapFile(ctx context.Context, r *agentv1.SetSwapFileRequest) (*agentv1.SwapFile, error) {
	res, err := c.Agent.SetSwapFile(ctx, connect.NewRequest(r))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetFile(), nil
}
