package nodes

import (
	"context"
	"fmt"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/hostmem"
	"github.com/lu2000luk/kild/core/nodes/link"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
	"github.com/lu2000luk/kild/gen/kild/node/v1/nodev1connect"
)

// ReadMemory asks a node how it is off for memory now.
func (s *Service) ReadMemory(ctx context.Context, node string, a hostmem.Ask) (hostmem.Answer, error) {
	c := nodev1connect.NewNodeAgentServiceClient(s.Client(node), base0, connect.WithReadMaxBytes(1<<20))
	res, err := c.ReadMemory(ctx, connect.NewRequest(&nodev1.ReadMemoryRequest{Swap: a.Swap, Stuck: a.Stuck, Programs: uint32(max(0, a.Programs))})) //nolint:gosec // a few
	switch connect.CodeOf(err) {
	case connect.CodeUnimplemented:
		name := s.Name(node)
		return hostmem.Answer{}, fmt.Errorf("%s runs an older version of Kild that does not say how much memory it has left, so nothing there is protected when memory runs out. Update it: kild nodes update %s", name, name)
	case connect.CodeFailedPrecondition:
		return hostmem.Answer{}, fmt.Errorf("%s: %s", s.Name(node), Clean(connectMessage(err), 300))
	}
	if err != nil {
		return hostmem.Answer{}, err
	}
	return link.ReadAnswer(res.Msg), nil
}

// SwapBy is who manages a node's swap (D408), "" when nobody picked that.
func (s *Service) SwapBy(node string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.members[node]; m != nil {
		return m.rec.Swap
	}
	return ""
}
