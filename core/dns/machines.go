package dns

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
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

// Carrier is a machine that public TCP and UDP ports of services can go through.
// People connect to it by a record of its own beside the automatic domains, with
// its addresses only, and never through a proxy: that carries websites only.
type Carrier struct {
	ID, Label string // Label: its name
	Addresses []string
	Now       bool // a port goes through it, or did a moment ago, and people are to use this name
}

// CarrierHost is a machine's own name among the automatic domains, "" while Kild keeps none of those.
func (s *Service) CarrierHost(label string) string {
	w := s.autoWant()
	if w == nil || !Flag.On(s.Config, config.Instance) {
		return ""
	}
	return Canon(label + "." + strings.TrimPrefix(w.Host, "*."))
}

func (s *Service) carriers() ([]Carrier, bool) {
	if s.Carriers == nil {
		return nil, true
	}
	return s.Carriers()
}

// carrierWants are the records of the machines that ports go through. The first service
// that runs with a port there brings the name. Settings alone do not, and neither does a
// machine that may carry none: its address is not a service's to publish. A name that something else
// had first stays with it (web: domains of services, ports: names of this server's
// ports): people then connect by the address. A name that is the
// machine's already stays with the machine, whoever claims it since, or its ports
// would be that one's. It does so while the settings of a port name the machine
// (vias), also while nothing runs there or the machine may not carry the port:
// people come back to the name they know. Kild's own name comes before both.
func (s *Service) carrierWants(ctx context.Context, web, ports, vias map[string]bool) (out []*Want, err error) {
	list, _ := s.carriers()
	if len(list) == 0 {
		return nil, nil
	}
	own, err := s.OwnNames(ctx)
	if err != nil {
		return nil, err
	}
	var served map[string]bool
	for _, c := range list {
		h := s.CarrierHost(c.Label)
		if h == "" || !c.Now && !vias[c.ID] || h == Canon(config.PublicHost(s.Config)) {
			continue
		}
		if !slices.Contains(own, h) {
			if !c.Now || len(c.Addresses) == 0 {
				continue
			}
			if served == nil && s.Served != nil {
				if served, err = s.Served(ctx); err != nil {
					return nil, err
				}
			}
			if web[h] || ports[h] || served[h] {
				continue
			}
		}
		out = append(out, &Want{Host: h, Auto: true, ResourceName: "Ports through " + c.Label, own: append([]string{}, c.Addresses...)})
	}
	return out, nil
}

// OwnNames are the names that machines with ports have in the records Kild keeps, in their
// zone yet or not. Staging and applying ask for them inside of their transaction.
func (s *Service) OwnNames(ctx context.Context) ([]string, error) {
	s.zmu.Lock()
	defer s.zmu.Unlock()
	if s.made == nil {
		list, err := s.listManaged(ctx, KindManaged)
		if err != nil {
			return nil, err
		}
		s.made = map[string]bool{}
		for _, m := range list {
			if m.ResourceID == "" && !strings.HasPrefix(m.Host, "*.") { // no service's, nor the automatic domains'
				s.made[m.Host] = m.State == StateCreated
			}
		}
	}
	return slices.Collect(maps.Keys(s.made)), nil
}

// Created reports whether the records of a machine's own name are in its zone, as the last pass left them.
func (s *Service) Created(ctx context.Context, host string) bool {
	if _, err := s.OwnNames(ctx); err != nil {
		return false
	}
	s.zmu.Lock()
	defer s.zmu.Unlock()
	return s.made[host]
}

// note keeps whose a name's records are now, w's (nil: they are gone), and asks for
// new routes when a machine's own came or went: the ports show it.
func (s *Service) note(w *Want, host string, made bool) {
	s.zmu.Lock()
	was := s.made[host]
	switch {
	case s.made == nil: // nobody asked yet
	case w != nil && w.own != nil:
		s.made[host] = made
	default:
		delete(s.made, host)
	}
	changed := s.made[host] != was
	s.zmu.Unlock()
	if changed && s.Resync != nil {
		s.Resync()
	}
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

var errMachines = errors.New("the server does not know yet which nodes there are and which answer, as just after a start, so no DNS record changes; Kild looks again within a minute (placement.dns.remove_after), and if this stays, kild nodes says why")

func (s *Service) machines() ([]Machine, bool) {
	if s.Machines == nil {
		return nil, true
	}
	return s.Machines()
}

// withMachines adds the machines' addresses to the server's.
func (s *Service) withMachines(v4, v6 []string, ms []Machine) (all4, all6 []string) {
	return families(Answering(s.Now(), placement.SetDNSRemoveAfter.Get(s.Config, config.Instance), slices.Concat(v4, v6), ms))
}

func families(addresses []string) (v4, v6 []string) {
	for _, a := range addresses {
		if ip := net.ParseIP(a); ip != nil && ip.To4() != nil {
			v4 = append(v4, a)
		} else {
			v6 = append(v6, a)
		}
	}
	return v4, v6
}

// nextSilent is how long until a machine has been silent for too long; 0: none is.
func (s *Service) nextSilent() time.Duration {
	ms, known := s.machines()
	_, all := s.carriers()
	after := placement.SetDNSRemoveAfter.Get(s.Config, config.Instance)
	if !known || !all {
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
