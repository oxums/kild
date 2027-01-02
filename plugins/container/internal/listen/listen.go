// Package listen answers ListPorts for the backends whose workloads are
// processes of this machine.
package listen

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"connectrpc.com/connect"

	"github.com/oxums/kild/core/netx"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
)

// Ports is what listens in the network namespace of a workload's process;
// nothing when the process ended.
func Ports(handle string, pid int) (*connect.Response[containerv1.ListPortsResponse], error) {
	out := &containerv1.ListPortsResponse{}
	if pid <= 0 {
		return connect.NewResponse(out), nil
	}
	ls, err := netx.Listeners(pid)
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ESRCH) {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("read what listens in %s: %w", handle, err))
	}
	for _, l := range ls {
		p := &containerv1.ListeningPort{Port: uint32(l.Port), Protocol: containerv1.Protocol_PROTOCOL_TCP, Loopback: l.Loopback} //nolint:gosec // a port
		if l.UDP {
			p.Protocol = containerv1.Protocol_PROTOCOL_UDP
		}
		out.Ports = append(out.Ports, p)
	}
	return connect.NewResponse(out), nil
}
