package geoip

import (
	"bytes"
	"fmt"
	"math/big"
	"net/netip"
	"os"
	"sort"
	"time"
)

// WriteTestDB writes a small IPv6 MaxMind DB that passes Verify, mapping each
// IPv4 prefix to a record {"country": {"iso_code": code}} and, when asn is
// not 0, {"autonomous_system_number": asn}. For tests of this package, the
// gate and the routers; there is no fixture file to ship.
func WriteTestDB(path, dbType string, countries map[netip.Prefix]string, asn uint32, built time.Time) error {
	type leaf struct {
		bits   []bool
		offset int
	}
	var data bytes.Buffer
	var leaves []leaf
	keys := make([]netip.Prefix, 0, len(countries))
	for p := range countries {
		keys = append(keys, p)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
	for _, p := range keys {
		rec := map[string]any{"country": map[string]any{"iso_code": countries[p]}}
		if asn != 0 {
			rec["autonomous_system_number"] = asn
		}
		off := data.Len()
		encode(&data, rec)
		// IPv4 lives at ::/96 in an IPv6 tree: 96 zero bits, then the prefix.
		bits := make([]bool, 96, 96+p.Bits())
		a := p.Addr().As4()
		for i := range p.Bits() {
			bits = append(bits, a[i/8]>>(7-i%8)&1 == 1)
		}
		leaves = append(leaves, leaf{bits, off})
	}
	// Build the trie: node i has two records; -1 means "no data" for now.
	type node struct{ rec [2]int }
	nodes := []node{{[2]int{-1, -1}}}
	isData := map[[2]int]bool{}
	for _, l := range leaves {
		n := 0
		for i, b := range l.bits {
			side := 0
			if b {
				side = 1
			}
			if i == len(l.bits)-1 {
				nodes[n].rec[side] = l.offset
				isData[[2]int{n, side}] = true
				break
			}
			if nodes[n].rec[side] < 0 || isData[[2]int{n, side}] {
				nodes = append(nodes, node{[2]int{-1, -1}})
				nodes[n].rec[side] = len(nodes) - 1
			}
			n = nodes[n].rec[side]
		}
	}
	count := len(nodes)
	var out bytes.Buffer
	put24 := func(v int) { out.Write([]byte{byte(v >> 16), byte(v >> 8), byte(v)}) }
	for i, n := range nodes {
		for side := range 2 {
			switch v := n.rec[side]; {
			case isData[[2]int{i, side}]:
				put24(count + 16 + v)
			case v < 0:
				put24(count)
			default:
				put24(v)
			}
		}
	}
	out.Write(make([]byte, 16))
	out.Write(data.Bytes())
	out.WriteString("\xAB\xCD\xEFMaxMind.com")
	encode(&out, map[string]any{
		"binary_format_major_version": uint16(2), "binary_format_minor_version": uint16(0),
		"build_epoch": uint64(built.Unix()), "database_type": dbType, "description": map[string]any{"en": "Kild test database"},
		"ip_version": uint16(6), "languages": []any{"en"}, "node_count": uint32(count), "record_size": uint16(24),
	})
	return os.WriteFile(path, out.Bytes(), 0o644)
}

// encode writes v in the MaxMind DB data format (maps, arrays, strings and
// unsigned integers are all a test needs).
func encode(b *bytes.Buffer, v any) {
	ctrl := func(typ, size int) {
		var ext []byte
		switch {
		case size < 29:
		case size < 29+256:
			ext, size = []byte{byte(size - 29)}, 29
		default:
			ext = []byte{byte((size - 285) >> 8), byte(size - 285)}
			size = 30
		}
		if typ <= 7 {
			b.WriteByte(byte(typ<<5 | size))
		} else {
			b.WriteByte(byte(size))
			b.WriteByte(byte(typ - 7))
		}
		b.Write(ext)
	}
	putUint := func(typ int, x uint64) {
		raw := new(big.Int).SetUint64(x).Bytes()
		ctrl(typ, len(raw))
		b.Write(raw)
	}
	switch x := v.(type) {
	case string:
		ctrl(2, len(x))
		b.WriteString(x)
	case uint16:
		putUint(5, uint64(x))
	case uint32:
		putUint(6, uint64(x))
	case uint64:
		putUint(9, x)
	case []any:
		ctrl(11, len(x))
		for _, e := range x {
			encode(b, e)
		}
	case map[string]any:
		ks := make([]string, 0, len(x))
		for k := range x {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		ctrl(7, len(x))
		for _, k := range ks {
			encode(b, k)
			encode(b, x[k])
		}
	default:
		panic(fmt.Sprintf("geoip test db: cannot encode %T", v))
	}
}
