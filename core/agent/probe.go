package agent

import (
	"context"
	"errors"
	"net/netip"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/portprobe"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
)

// Two halves of finding out whether people outside get to a port of a machine
// (D437, core/portprobe): this machine waits for a question, or asks it at
// another one. The server says which, and it alone judges the answer.

// probeMost is how long a port waits at most, whatever the server says: nobody
// is there to close it when the connection to the server is stuck.
const probeMost = time.Minute

func (n *nodeService) OpenProbe(ctx context.Context, req *connect.Request[nodev1.OpenProbeRequest], out *connect.ServerStream[nodev1.OpenProbeResponse]) error {
	q := req.Msg
	ctx, cancel := context.WithTimeout(ctx, min(time.Duration(q.OpenMs)*time.Millisecond, probeMost))
	defer cancel()
	o, err := portprobe.Open(portprobe.Ask{Proto: q.Protocol, Port: int(q.Port), Low: int(q.Low), High: int(q.High), Question: q.Question, Answer: q.Answer,
		Peek: time.Duration(q.PeekMs) * time.Millisecond, Wait: time.Duration(q.OpenMs) * time.Millisecond})
	switch {
	case errors.Is(err, portprobe.ErrTaken):
		r := &nodev1.OpenProbeResponse{Taken: true}
		if q.Port > 0 && q.Protocol == "tcp" {
			r.Owner = portOwner(int(q.Port))
		}
		return out.Send(r)
	case err != nil:
		return out.Send(&nodev1.OpenProbeResponse{Problem: err.Error()})
	}
	defer o.Close()
	if err := out.Send(&nodev1.OpenProbeResponse{Port: uint32(o.Port)}); err != nil { //nolint:gosec // a port
		return err
	}
	<-ctx.Done()
	return nil
}

func (n *nodeService) DialProbe(ctx context.Context, req *connect.Request[nodev1.DialProbeRequest]) (*connect.Response[nodev1.DialProbeResponse], error) {
	to, err := netip.ParseAddrPort(req.Msg.Address)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	ctx, cancel := context.WithTimeout(ctx, min(time.Duration(req.Msg.TimeoutMs)*time.Millisecond, probeMost))
	defer cancel()
	met, answer, err := portprobe.Dial(ctx, req.Msg.Protocol, to, req.Msg.Question)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return connect.NewResponse(&nodev1.DialProbeResponse{Met: met, Answer: answer}), nil
}
