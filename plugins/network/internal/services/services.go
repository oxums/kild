// Package services checks SetServices requests for every net/* component (D316).
package services

import (
	"fmt"
	"regexp"

	"connectrpc.com/connect"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

var aliasRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Check validates a SetServices request.
func Check(r *networkv1.SetServicesRequest) error {
	bad := func(format string, a ...any) error {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(format, a...))
	}
	if r.NetworkId == "" {
		return bad("/networkId: network id is required")
	}
	ports, names := map[uint32]bool{}, map[string]bool{}
	for i, s := range r.Services {
		if s.Port < 1 || s.Port > 65535 || s.TargetPort < 1 || s.TargetPort > 65535 {
			return bad("/services/%d: port %d to %d: both are TCP ports (1-65535)", i, s.Port, s.TargetPort)
		}
		if s.Port == 53 {
			return bad("/services/%d/port: 53 is the network's resolver: pick another port", i)
		}
		if ports[s.Port] {
			return bad("/services/%d/port: %d is listed twice: put every name of a port in one entry", i, s.Port)
		}
		ports[s.Port] = true
		if len(s.Aliases) == 0 {
			return bad("/services/%d/aliases: a service needs at least one name", i)
		}
		for _, a := range s.Aliases {
			if !aliasRe.MatchString(a) {
				return bad("/services/%d/aliases: %q is not a DNS label (a-z, 0-9 and -, up to 63)", i, a)
			}
			if names[a] {
				return bad("/services/%d/aliases: %q is listed twice", i, a)
			}
			names[a] = true
		}
	}
	return nil
}
