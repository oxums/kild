package pgha

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/lu2000luk/kild/core/placement"
)

// Layout is which machine has which part. Pure: core/placement.Decide picks.
type Layout struct {
	Level   string
	Members []string // the first has the data already
	Voters  []string
	Proxies int
}

// usable are the machines that can take a part, those that have one included as long as they answer.
func usable(nodes []placement.Node, have []string) []placement.Node {
	return slices.DeleteFunc(slices.Clone(nodes), func(n placement.Node) bool {
		return n.Gone || (n.Out != "" || n.Lacks != "") && !slices.Contains(have, n.ID)
	})
}

// levelOf is what n machines can offer.
func levelOf(n int) string {
	switch {
	case n >= 3:
		return Automatic
	case n == 2:
		return Manual
	}
	return Process
}

// need is what the parts ask of a machine.
type need struct {
	Arch                   string
	Memory, Wants, Reserve int64
	Voter                  int64
}

// arrange gives every part a machine. have are the machines of the members that
// are there, the one that starts first in front. The labels depend on it: two
// copies on one machine are never called more than process level, and with
// several machines they are refused. As it is: nobody asked for another number
// of copies, so what is there stays even where it would not be made today.
func arrange(all []placement.Node, have []string, replicas int, asItIs bool, n need) (*Layout, error) {
	nodes := usable(all, have)
	l := &Layout{Level: levelOf(len(nodes)), Proxies: max(1, len(nodes))}
	home := have[0]
	if !slices.ContainsFunc(nodes, func(x placement.Node) bool { return x.ID == home }) {
		return nil, refuse("no_machine", "The machine with the data does not answer", "The first member starts on the volume that is there.", "Bring "+nodeLabel(all, home)+" back (kild nodes list), then try again.", nil)
	}
	if l.Level == Process && len(distinct(have)) > 1 { // the other one is only away
		l.Level = Manual
	}
	if !asItIs && l.Level != Process && replicas+1 > len(nodes) {
		return nil, refuse("not_enough_machines", fmt.Sprintf("%d copies need %d machines", replicas+1, replicas+1),
			fmt.Sprintf("%d can take one now. Two copies on one machine are lost together, so that is only done, and only called protection from a crashed process, where there is no other machine.", len(nodes)),
			fmt.Sprintf("Ask for %d, or add a machine: kild nodes add.", len(nodes)-1), nil)
	}
	place := func(count int, kept map[int]string, mem, wants int64, arch string) ([]string, error) {
		out := make([]string, count)
		for i, id := range kept {
			out[i] = id
		}
		if len(kept) == count {
			return out, nil
		}
		for _, c := range placement.Decide(placement.Request{Replicas: count, Strategy: placement.Spread, Arch: arch, Memory: mem, Wants: wants, Reserve: n.Reserve, Kept: kept}, nodes) {
			if _, there := kept[c.Replica]; there {
				continue
			}
			if c.Node == "" {
				return nil, refuse("no_room", "No machine has room for every part of the group", c.Why.Reason, "Free memory there, lower the database's memory limit, or add a machine: kild nodes add.", nil)
			}
			out[c.Replica] = c.Node
		}
		return out, nil
	}
	kept := map[int]string{}
	for i, id := range have[:min(len(have), replicas+1)] {
		kept[i] = id
	}
	var err error
	if l.Members, err = place(1+replicas, kept, n.Memory, n.Wants, n.Arch); err != nil {
		return nil, err
	}
	if l.Level != Process && len(distinct(l.Members)) != len(l.Members) {
		return nil, refuse("no_room", "Two copies would be on one machine", "The others have no room, and copies on one machine are lost together.", "Free memory on another machine, lower the database's memory limit, or add a machine: kild nodes add.", nil)
	}
	voters := 1
	kept = map[int]string{0: home} // one machine or two: more voters there would only be more that can fail
	if l.Level == Automatic {
		voters = 3
		for _, id := range l.Members[1:] {
			if len(kept) < 3 && slices.ContainsFunc(nodes, func(x placement.Node) bool { return x.ID == id }) {
				kept[len(kept)] = id
			}
		}
	}
	l.Voters, err = place(voters, kept, n.Voter, n.Voter, "")
	if err == nil && len(distinct(l.Voters)) != len(l.Voters) {
		err = refuse("no_room", "Two voters would be on one machine", "Losing it would stop the group from deciding anything.", "Free some memory on a third machine, or add one: kild nodes add.", nil)
	}
	return l, err
}

func distinct(list []string) []string {
	return slices.Compact(slices.Sorted(slices.Values(list)))
}

// sites are the members' regions, when each has one: Patroni wants all or none.
func sites(all []placement.Node, members []string) []string {
	out := make([]string, len(members))
	for i, id := range members {
		at := slices.IndexFunc(all, func(n placement.Node) bool { return n.ID == id })
		if at < 0 || all[at].Region == "" {
			return make([]string, len(members))
		}
		out[i] = all[at].Region
	}
	return out
}

func nodeLabel(all []placement.Node, id string) string {
	for _, n := range all {
		if n.ID == id {
			return cmp.Or(n.Name, n.ID)
		}
	}
	return cmp.Or(id, "this server")
}
