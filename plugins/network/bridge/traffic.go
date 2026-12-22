package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"sort"
	"sync"
	"time"

	"connectrpc.com/connect"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// counters are the kernel's byte totals, keyed by address.
type counters struct {
	flows  map[[2]netip.Addr]uint64 // (src, dst) → bytes
	tx, rx map[netip.Addr]uint64
	// What left the environment networks and came back (D89); nil maps read as zero.
	egTx, egRx map[netip.Addr]uint64
}

// countersCache reads the kernel at most once per minIntervalMillis, however
// many watchers and list calls there are.
type countersCache struct {
	mu   sync.Mutex
	at   time.Time
	last counters
}

func (c *countersCache) invalidate() {
	c.mu.Lock()
	c.at = time.Time{}
	c.mu.Unlock()
}

func (n *network) readCounters(ctx context.Context) (counters, time.Time, error) {
	c := &n.counters
	c.mu.Lock()
	defer c.mu.Unlock()
	every := time.Duration(n.cfg.Get().MinIntervalMs) * time.Millisecond
	if !c.at.IsZero() && time.Since(c.at) < every {
		return c.last, c.at, nil
	}
	got, err := n.dp.readCounters(ctx, n.table())
	if err != nil {
		return counters{}, time.Time{}, err
	}
	c.last, c.at = got, time.Now()
	return got, c.at, nil
}

func addrsOf(a *networkv1.Attachment) []netip.Addr {
	var out []netip.Addr
	for _, s := range []string{a.Ipv4, a.Ipv6} {
		if x, err := netip.ParseAddr(s); err == nil {
			out = append(out, x)
		}
	}
	return out
}

// fillCounters sets an attachment's rx/tx bytes. Best effort: a failed read
// leaves them at zero and is logged, since the attachment itself is fine.
func (n *network) fillCounters(ctx context.Context, a *networkv1.Attachment) {
	got, _, err := n.readCounters(ctx)
	if err != nil {
		n.env.Logger.Debug("read traffic counters", "err", err)
		return
	}
	for _, ip := range addrsOf(a) {
		a.RxBytes += got.rx[ip]
		a.TxBytes += got.tx[ip]
		a.EgressRxBytes += got.egRx[ip]
		a.EgressTxBytes += got.egTx[ip]
	}
}

type pairBytes struct{ ab, ba uint64 }

// sample turns kernel counters into per-wire totals for a network.
func (n *network) sample(networkID string, wires []*networkv1.WireRef, got counters) (map[[2]string]pairBytes, error) {
	n.mu.Lock()
	if _, ok := n.nets[networkID]; !ok {
		n.mu.Unlock()
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no network %q", networkID))
	}
	byWorkload := map[string][]netip.Addr{}
	var ids []string
	for _, as := range n.sortedAtts(networkID) {
		if _, dup := byWorkload[as.a.WorkloadId]; !dup {
			ids = append(ids, as.a.WorkloadId)
		}
		byWorkload[as.a.WorkloadId] = append(byWorkload[as.a.WorkloadId], addrsOf(as.a)...)
	}
	n.mu.Unlock()
	if len(wires) == 0 {
		for i := range ids {
			for j := i + 1; j < len(ids); j++ {
				wires = append(wires, &networkv1.WireRef{A: ids[i], B: ids[j]})
			}
		}
	}
	sum := func(from, to string) uint64 {
		var t uint64
		for _, x := range byWorkload[from] {
			for _, y := range byWorkload[to] {
				t += got.flows[[2]netip.Addr{x, y}]
			}
		}
		return t
	}
	out := map[[2]string]pairBytes{}
	for _, w := range wires {
		a, b := min(w.A, w.B), max(w.A, w.B)
		if a == b {
			continue
		}
		out[[2]string{a, b}] = pairBytes{sum(a, b), sum(b, a)}
	}
	return out, nil
}

func (n *network) WatchTraffic(ctx context.Context, req *connect.Request[networkv1.WatchTrafficRequest], stream *connect.ServerStream[networkv1.WatchTrafficResponse]) error {
	prev := map[[2]string]pairBytes{}
	var prevAt time.Time
	send := func() error {
		got, at, err := n.readCounters(ctx)
		if err != nil {
			return connect.NewError(connect.CodeUnavailable, err)
		}
		cur, err := n.sample(req.Msg.NetworkId, req.Msg.Wires, got)
		if err != nil {
			return err
		}
		resp := &networkv1.WatchTrafficResponse{TimeMs: at.UnixMilli()}
		dt := at.Sub(prevAt).Seconds()
		for _, k := range sortedPairs(cur) {
			c := cur[k]
			w := &networkv1.WireSample{A: k[0], B: k[1], AToBBytes: c.ab, BToABytes: c.ba}
			if p, ok := prev[k]; ok && dt > 0 && c.ab >= p.ab && c.ba >= p.ba {
				w.AToBBps, w.BToABps = uint64(float64(c.ab-p.ab)/dt), uint64(float64(c.ba-p.ba)/dt)
			}
			resp.Wires = append(resp.Wires, w)
		}
		prev, prevAt = cur, at
		return stream.Send(resp)
	}
	if err := send(); err != nil || req.Msg.IntervalMs == 0 {
		return err
	}
	interval := time.Duration(max(int(req.Msg.IntervalMs), n.cfg.Get().MinIntervalMs)) * time.Millisecond
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-n.stop:
			return nil
		case <-t.C:
			if err := send(); err != nil {
				return err
			}
		}
	}
}

func sortedPairs(m map[[2]string]pairBytes) [][2]string {
	out := make([][2]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] || out[i][0] == out[j][0] && out[i][1] < out[j][1] })
	return out
}

// parseCounters reads `nft -j list table` output: the flows, tx and rx sets
// with their per-element counters.
func parseCounters(data []byte) (counters, error) {
	var doc struct {
		Nftables []struct {
			Set *struct {
				Name string            `json:"name"`
				Elem []json.RawMessage `json:"elem"` // in other sets of the table also plain values
			} `json:"set"`
		} `json:"nftables"`
	}
	out := counters{flows: map[[2]netip.Addr]uint64{}, tx: map[netip.Addr]uint64{}, rx: map[netip.Addr]uint64{},
		egTx: map[netip.Addr]uint64{}, egRx: map[netip.Addr]uint64{}}
	if err := json.Unmarshal(data, &doc); err != nil {
		return out, fmt.Errorf("read nft counters: %w", err)
	}
	for _, x := range doc.Nftables {
		if x.Set == nil {
			continue
		}
		name := x.Set.Name
		for _, raw := range x.Set.Elem {
			var e struct {
				Elem struct {
					Val     json.RawMessage `json:"val"`
					Counter struct {
						Bytes uint64 `json:"bytes"`
					} `json:"counter"`
				} `json:"elem"`
			}
			if json.Unmarshal(raw, &e) != nil {
				continue // without a counter
			}
			b := e.Elem.Counter.Bytes
			switch name {
			case "flows4", "flows6":
				var v struct {
					Concat []string `json:"concat"`
				}
				if json.Unmarshal(e.Elem.Val, &v) != nil || len(v.Concat) != 2 {
					continue
				}
				s, err1 := netip.ParseAddr(v.Concat[0])
				d, err2 := netip.ParseAddr(v.Concat[1])
				if err1 == nil && err2 == nil {
					out.flows[[2]netip.Addr{s, d}] += b
				}
			case "tx4", "tx6", "rx4", "rx6", "egtx4", "egtx6", "egrx4", "egrx6":
				var s string
				if json.Unmarshal(e.Elem.Val, &s) != nil {
					continue
				}
				a, err := netip.ParseAddr(s)
				if err != nil {
					continue
				}
				m := map[string]map[netip.Addr]uint64{"tx": out.tx, "rx": out.rx, "egtx": out.egTx, "egrx": out.egRx}[name[:len(name)-1]]
				m[a] += b
			}
		}
	}
	return out, nil
}
