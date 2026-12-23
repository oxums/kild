package dns

import (
	"errors"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/placement"
)

// With routers on several machines a name has the addresses of all that
// answer (D356). The server's own address always stays: whoever removes
// addresses here is the server, so it is up.

// Machine is another machine that serves public traffic.
type Machine struct {
	Addresses []string
	Since     time.Time // when it stopped answering; zero: it answers
}

// Answering are own and the addresses of every machine that answers or has
// been silent for less than after. A name never ends up with none: when all
// have been silent for longer, those that answered last keep theirs.
func Answering(now time.Time, after time.Duration, own []string, machines []Machine) []string {
	out := slices.Clone(own)
	add := func(m Machine) {
		for _, a := range m.Addresses {
			if !slices.Contains(out, a) {
				out = append(out, a)
			}
		}
	}
	var last time.Time
	for _, m := range machines {
		if m.Since.IsZero() || now.Sub(m.Since) < after {
			add(m)
		}
		if m.Since.After(last) && len(m.Addresses) > 0 {
			last = m.Since
		}
	}
	if len(out) == 0 {
		for _, m := range machines {
			if m.Since.Equal(last) {
				add(m)
			}
		}
	}
	return out
}

// withoutMachines drops the machines' addresses from what the server's own
// name resolves to: a wildcard Kild keeps can answer for that name too, and a
// machine's address taken for the server's would never go. When nothing else
// is left the name is all there is to go by.
func withoutMachines(ips []string, ms []Machine) []string {
	own := slices.DeleteFunc(slices.Clone(ips), func(a string) bool {
		ip := net.ParseIP(a)
		return slices.ContainsFunc(ms, func(m Machine) bool {
			return slices.ContainsFunc(m.Addresses, func(b string) bool { return ip != nil && ip.Equal(net.ParseIP(b)) })
		})
	})
	if len(own) == 0 {
		return ips
	}
	return own
}

var errMachines = errors.New("the server just started and does not know yet which nodes answer, so no DNS record changes; Kild looks again within a minute (placement.dns.remove_after)")

func (s *Service) machines() ([]Machine, bool) {
	if s.Machines == nil {
		return nil, true
	}
	return s.Machines()
}

// withMachines adds the machines' addresses to the server's.
func (s *Service) withMachines(v4, v6 []string, ms []Machine) (all4, all6 []string) {
	for _, a := range Answering(s.Now(), placement.SetDNSRemoveAfter.Get(s.Config, config.Instance), slices.Concat(v4, v6), ms) {
		if ip := net.ParseIP(a); ip != nil && ip.To4() != nil {
			all4 = append(all4, a)
		} else {
			all6 = append(all6, a)
		}
	}
	return all4, all6
}

// nextSilent is how long until a machine has been silent for too long; 0: none is.
func (s *Service) nextSilent() time.Duration {
	ms, known := s.machines()
	after := placement.SetDNSRemoveAfter.Get(s.Config, config.Instance)
	if !known {
		return after
	}
	var next time.Duration
	for _, m := range ms {
		if left := after - s.Now().Sub(m.Since); !m.Since.IsZero() && left > 0 && (next == 0 || left < next) {
			next = left
		}
	}
	return next
}

// followed: target's own addresses follow the machines, as it is one of the
// automatic domains Kild keeps in a zone.
func (s *Service) followed(target string) bool {
	w := s.autoWant()
	if w == nil {
		return false
	}
	label, base, _ := strings.Cut(target, ".")
	return label != "" && "*."+base == w.Host
}
