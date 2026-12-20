package connect

import (
	"context"
	"errors"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
)

// Status is what a node reports about one tunnel peer.
type Status struct {
	PublicKey     string
	LastHandshake time.Time // zero: never
	Rx, Tx        uint64    // rx: from the device
}

// ErrEnvironmentGone: Apply found no environment; its tunnel and devices are dropped.
var ErrEnvironmentGone = errors.New("environment gone")

// Hooks connect the sweep to the rest of Kild (core/api).
type Hooks struct {
	// Apply brings an environment's tunnel to exactly peers (none: remove
	// the interface) through its network component.
	Apply func(ctx context.Context, t *Tunnel, peers []*Peer) ([]Status, error)
	// Allowed reports whether an environment still allows a mode
	// (flag, connect.environment.enabled and modes).
	Allowed func(ctx context.Context, envID, mode string) bool
	// Ended is told about devices the sweep revoked (their tokens go).
	Ended func(ctx context.Context, peers []*Peer)
}

// Sweep is one pass: it deletes expired devices, revokes devices of
// environments that no longer allow them, and brings every tunnel to its
// live peers. One paged read of the devices and one of the tunnels; a write
// only for what changed.
func (s *Service) Sweep(ctx context.Context, h Hooks) error {
	now := s.Now()
	var all []*Peer
	if err := eachPeer(ctx, s.st, nil, func(p *Peer) { all = append(all, p) }); err != nil {
		return err
	}
	live := map[string][]*Peer{}
	allowed := map[[2]string]bool{}
	var ended []*Peer
	for _, p := range all {
		switch {
		case !now.Before(p.ExpiresAt):
			if err := s.st.DeleteRecord(ctx, KindPeer, p.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				s.log.Warn("connect: remove expired device", "peer", p.ID, "err", err)
			}
			continue
		case p.RevokedAt != nil:
			continue
		}
		k := [2]string{p.EnvironmentID, p.Mode}
		ok, seen := allowed[k]
		if !seen && h.Allowed != nil {
			ok = h.Allowed(ctx, p.EnvironmentID, p.Mode)
			allowed[k] = ok
		} else if !seen {
			ok = true
		}
		if !ok {
			if r, err := s.Revoke(ctx, p.ID, "Kild (connect turned off for the environment)"); err == nil {
				ended = append(ended, r)
			}
			continue
		}
		if p.Mode == ModeTunnel {
			live[p.EnvironmentID] = append(live[p.EnvironmentID], p)
		}
	}
	if len(ended) > 0 && h.Ended != nil {
		h.Ended(ctx, ended)
	}
	ts, err := tunnels(ctx, s.st)
	if err != nil {
		return err
	}
	var errs []error
	for _, t := range ts {
		peers := live[t.EnvironmentID]
		st, err := h.Apply(ctx, t, peers)
		if errors.Is(err, ErrEnvironmentGone) {
			for _, p := range peers {
				_ = s.st.DeleteRecord(ctx, KindPeer, p.ID)
			}
			_ = s.st.DeleteRecord(ctx, KindServer, t.EnvironmentID)
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		s.record(ctx, peers, st)
	}
	return errors.Join(errs...)
}

// record stores handshakes and counters that changed.
func (s *Service) record(ctx context.Context, peers []*Peer, st []Status) {
	by := map[string]Status{}
	for _, x := range st {
		by[x.PublicKey] = x
	}
	for _, p := range peers {
		x, ok := by[p.PublicKey]
		if !ok {
			continue
		}
		seen := p.LastSeenAt
		if !x.LastHandshake.IsZero() && (seen == nil || x.LastHandshake.After(*seen)) {
			t := x.LastHandshake.UTC()
			seen = &t
		}
		if seen == p.LastSeenAt && x.Rx == p.RxBytes && x.Tx == p.TxBytes {
			continue
		}
		// Re-read in a transaction: a revoke since the sweep's read must not be undone.
		err := s.st.Tx(ctx, func(tx store.Tx) error {
			r, err := tx.GetRecord(ctx, KindPeer, p.ID)
			if err != nil {
				return err
			}
			cur, err := decodePeer(r)
			if err != nil {
				return err
			}
			cur.LastSeenAt, cur.RxBytes, cur.TxBytes = seen, x.Rx, x.Tx
			return putPeer(ctx, tx, cur)
		})
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			s.log.Warn("connect: record traffic", "peer", p.ID, "err", err)
		}
	}
}

// Run sweeps every connect.sweep.interval and after every Kick, until ctx ends.
func (s *Service) Run(ctx context.Context, h Hooks) {
	for {
		if err := s.Sweep(ctx, h); err != nil && ctx.Err() == nil {
			s.log.Warn("connect: sweep", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-s.kick:
		case <-time.After(SetSweep.Get(s.cfg, config.Instance)):
		}
	}
}
