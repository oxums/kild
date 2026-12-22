package mesh

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

// Ranges: every environment gets a /24 on each machine it runs on, and no range
// is given twice in the whole installation. The other way, one range per
// environment stretched over all machines (Docker Swarm's overlay), needs a
// table of every container on every machine; with a range per machine a route is
// all there is, and it only changes when an environment comes to a machine.

func at4(p netip.Prefix, i int) netip.Prefix {
	b := p.Addr().As4()
	binary.BigEndian.PutUint32(b[:], binary.BigEndian.Uint32(b[:])+uint32(i)<<8) //nolint:gosec // below the pool's size
	return netip.PrefixFrom(netip.AddrFrom4(b), 24)
}

func size4(p netip.Prefix) int { return 1 << (24 - p.Bits()) }

func poolSize(pools []netip.Prefix) (n int) {
	for _, p := range pools {
		n += size4(p)
	}
	return n
}

func index(pools []netip.Prefix, i int) netip.Prefix {
	for _, p := range pools {
		if i < size4(p) {
			return at4(p, i)
		}
		i -= size4(p)
	}
	return netip.Prefix{}
}

func overlaps(list []netip.Prefix, p netip.Prefix) bool { return slices.ContainsFunc(list, p.Overlaps) }

// inWay is how many machines are in a network that overlaps p. others has one list per machine.
func inWay(others [][]netip.Prefix, p netip.Prefix) (n int) {
	for _, nets := range others {
		if overlaps(nets, p) {
			n++
		}
	}
	return n
}

// pick finds a free /24 in this order, outside avoid: the networks of the
// machines that have to use it. Of the rest the one in the way of the fewest
// machines wins, as environments may come to those too. It is a count and no
// rule, so a machine that claims to be in every network keeps nobody from getting one.
func pick(pools []netip.Prefix, order func(k int) int, taken map[netip.Prefix]bool, avoid []netip.Prefix, others [][]netip.Prefix) (int, bool) {
	best, fewest := -1, 0
	for k := range poolSize(pools) {
		i := order(k)
		p := index(pools, i)
		if taken[p] || overlaps(avoid, p) {
			continue
		}
		if n := inWay(others, p); best < 0 || n < fewest {
			best, fewest = i, n
		}
		if fewest == 0 {
			break
		}
	}
	return best, best >= 0
}

// free4 starts after the range given last, so that one that was just given back
// is the last to be used again: somewhere a name or a connection may still remember it.
func free4(pools []netip.Prefix, after int, taken map[netip.Prefix]bool, avoid []netip.Prefix, others [][]netip.Prefix) (netip.Prefix, int, bool) {
	n := poolSize(pools)
	i, ok := pick(pools, func(k int) int { return (after + 1 + k) % n }, taken, avoid, others)
	if !ok {
		return netip.Prefix{}, after, false
	}
	return index(pools, i), i, true
}

// last4 is the highest free /24, for the machines' own addresses: out of the way
// of the environments, which start at the bottom.
func last4(pools []netip.Prefix, taken map[netip.Prefix]bool, avoid []netip.Prefix, others [][]netip.Prefix) (netip.Prefix, bool) {
	n := poolSize(pools)
	i, ok := pick(pools, func(k int) int { return n - 1 - k }, taken, avoid, others)
	if !ok {
		return netip.Prefix{}, false
	}
	return index(pools, i), true
}

// free6 finds a free /64 of the installation's /48, from the one that has the
// same digits as the IPv4 range (10.89.7.0/24 and :5907::/64), so people recognise it.
func free6(own, like netip.Prefix, taken map[netip.Prefix]bool) netip.Prefix {
	b, v4 := own.Addr().As16(), like.Addr().As4()
	start := uint16(v4[1])<<8 | uint16(v4[2])
	for i := range 1 << 16 {
		binary.BigEndian.PutUint16(b[6:], start+uint16(i)) //nolint:gosec // wraps around on purpose
		if p := netip.PrefixFrom(netip.AddrFrom16(b), 64); !taken[p] {
			return p
		}
	}
	return netip.Prefix{} // 65536 ranges are more than IPv4 has room for
}

// newOwn6 makes the installation's own /48: fd and 40 random bits (RFC 4193), so
// two installations that are joined one day do not have the same addresses.
func newOwn6() (netip.Prefix, error) {
	var b [16]byte
	b[0] = 0xfd
	if _, err := rand.Read(b[1:6]); err != nil {
		return netip.Prefix{}, err
	}
	return netip.PrefixFrom(netip.AddrFrom16(b), 48), nil
}

func list(ps []netip.Prefix) string {
	var out []string
	for _, p := range ps {
		out = append(out, p.String())
	}
	return strings.Join(out, ", ")
}

// suggest is a private range none of nets and pools is in.
func suggest(nets, pools []netip.Prefix) string {
	for _, r := range []struct {
		format   string
		from, to int
	}{{"10.%d.0.0/16", 90, 255}, {"10.%d.0.0/16", 1, 89}, {"172.%d.0.0/16", 18, 31}, {"192.168.%d.0/20", 0, 240}} {
		for i := r.from; i <= r.to; i++ {
			if p, err := netip.ParsePrefix(fmt.Sprintf(r.format, i)); err == nil && p == p.Masked() && !overlaps(nets, p) && !overlaps(pools, p) {
				return p.String()
			}
		}
	}
	return "10.200.0.0/16"
}
