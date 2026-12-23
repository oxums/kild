package dns

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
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

// ownOf is what of the server's own name's addresses is the server's. A
// wildcard Kild keeps can answer for that name too, so the addresses of the
// machines (serving) and of those that ever served (met) are not, or one that
// left would never go. The server may share an address with a machine, or run
// where one ran before: then the narrower reading that leaves something counts.
// shortcut: an address a machine once had, given to the server beside another
// of its own, stays out; dns.address.ipv4 and ipv6 name such a set.
func ownOf(ips, met, serving []string) []string {
	for _, drop := range [][]string{slices.Concat(met, serving), met, serving} {
		if own := without(ips, drop); len(own) > 0 {
			return own
		}
	}
	return ips
}

func without(ips, drop []string) []string {
	return slices.DeleteFunc(slices.Clone(ips), func(a string) bool {
		return slices.ContainsFunc(drop, func(b string) bool { return a == b || net.ParseIP(a) != nil && net.ParseIP(a).Equal(net.ParseIP(b)) })
	})
}

func addressesOf(ms []Machine) (out []string) {
	for _, m := range ms {
		out = append(out, m.Addresses...)
	}
	return out
}

// metMachines are the addresses of all machines that ever served public
// traffic (record dns.self, "machines"), so also of those that left.
func (s *Service) metMachines(ctx context.Context) (met []string, err error) {
	rec, err := s.Store.GetRecord(ctx, KindSelf, "machines")
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return met, json.Unmarshal(rec.Data, &met)
}

// meet adds the machines' addresses to those met, before any record names them.
func (s *Service) meet(ctx context.Context, met, own []string, ms []Machine) error {
	next := without(met, own)
	next = append(next, without(addressesOf(ms), slices.Concat(next, own))...)
	if slices.Equal(next, met) {
		return nil
	}
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	return s.Store.PutRecord(ctx, &store.Record{Kind: KindSelf, ID: "machines", Scope: "instance", Data: data})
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
