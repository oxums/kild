// Package connect is `kild connect` (D211, D263 to D266): a laptop joins an
// environment's network. Every connected device is a record (connect.peer):
// in ports and http mode it holds the short token the CLI signs in to the SSH
// gateway with (http mode carries that SSH in a WebSocket, D312), in tunnel mode the device's WireGuard public key (the private key is
// made on the laptop and never leaves it) and its address from the
// environment's block of connect.pool.base. One device per user, device name
// and mode: connecting again replaces it. A device works until it expires
// (connect.peer.ttl) or is revoked.
//
// Tunnels are level-triggered: Run brings every environment's WireGuard
// interface to its live peers every connect.sweep.interval and after every
// change, through the network component (SetConnect), so a revoked device is
// dropped within one sweep and a node that restarted gets its peers back from
// the records. Designed after Tailscale's machine list (one row per device,
// last seen, expiry, remove) and Fly's per-session WireGuard peers.
package connect

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/curve25519"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

// Record kinds.
const (
	KindPeer   = "connect.peer"   // id: the peer id, scope environment
	KindServer = "connect.server" // id: the environment id: its tunnel's key, block and port
)

// Peer is one connected device.
type Peer struct {
	ID            string     `json:"id"`
	ProjectID     string     `json:"projectId"`
	EnvironmentID string     `json:"environmentId"`
	UserID        string     `json:"userId"`
	UserName      string     `json:"userName,omitempty"`
	Device        string     `json:"device" doc:"The device's name (its host name unless --device gave one)."`
	System        string     `json:"system,omitempty" doc:"Operating system and architecture, e.g. darwin/arm64."`
	Mode          string     `json:"mode" enum:"ports,tunnel,http" doc:"ports: SSH gateway. http: the same carried over the dashboard's HTTPS address. tunnel: WireGuard."`
	PublicKey     string     `json:"publicKey,omitempty" doc:"Tunnel mode: the device's WireGuard public key."`
	Address       string     `json:"address,omitempty" doc:"Tunnel mode: the device's address in the environment's block."`
	TokenID       string     `json:"tokenId,omitempty" doc:"Ports and http mode: the short token it signs in to the SSH gateway with."`
	ThroughMain   bool       `json:"throughMain,omitempty" doc:"It was connected in a session that came through the main instance: cutting that one off ends it."`
	CreatedAt     time.Time  `json:"createdAt"`
	ExpiresAt     time.Time  `json:"expiresAt"`
	LastSeenAt    *time.Time `json:"lastSeenAt,omitempty" doc:"Its last heartbeat or WireGuard handshake."`
	RxBytes       uint64     `json:"rxBytes" doc:"Bytes from the device into the environment."`
	TxBytes       uint64     `json:"txBytes" doc:"Bytes from the environment to the device."`
	RevokedAt     *time.Time `json:"revokedAt,omitempty"`
	RevokedBy     string     `json:"revokedBy,omitempty" doc:"Who revoked it (a user name), or \"replaced\" when the same device connected again."`
}

// Live reports whether the device may still connect at now.
func (p *Peer) Live(now time.Time) bool { return p.RevokedAt == nil && now.Before(p.ExpiresAt) }

// Tunnel is an environment's WireGuard interface as recorded.
type Tunnel struct {
	EnvironmentID string `json:"environmentId"`
	ProjectID     string `json:"projectId"`
	Index         int    `json:"index" doc:"Its block's number in connect.pool.base, and its port's offset from connect.wireguard.port."`
	PrivateKey    string `json:"privateKey" doc:"Sealed with the project's key."`
	PublicKey     string `json:"publicKey"`
}

// Problem is an error with an HTTP status and a fix.
type Problem struct {
	Status              int
	Code, Title, Detail string
}

func (p *Problem) Error() string                          { return p.Title + ": " + p.Detail }
func (p *Problem) Problem() (int, string, string, string) { return p.Status, p.Code, p.Title, p.Detail }

func problem(status int, code, title, detail string) *Problem {
	return &Problem{Status: status, Code: code, Title: title, Detail: detail}
}

// Service keeps devices and tunnels.
type Service struct {
	st   store.Store
	cfg  *config.Resolver
	log  *slog.Logger
	Now  func() time.Time
	kick chan struct{}
}

// New builds the service.
func New(st store.Store, cfg *config.Resolver, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{st: st, cfg: cfg, log: log.With("area", "connect"), Now: time.Now, kick: make(chan struct{}, 1)}
}

// Kick runs the sweep now (a device was added or revoked).
func (s *Service) Kick() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func keyAD(envID string) string { return KindServer + ":" + envID + ":private" }

// ParseKey checks a base64 WireGuard key (32 bytes).
func ParseKey(k string) ([]byte, error) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(k))
	if err != nil || len(b) != 32 {
		return nil, errors.New("not a WireGuard key: expected 32 bytes in base64, as `wg genkey | wg pubkey` prints")
	}
	return b, nil
}

// NewKey makes a WireGuard key pair (base64), clamped as wg genkey does.
func NewKey() (private, public string, err error) {
	var k [32]byte
	if _, err := rand.Read(k[:]); err != nil {
		return "", "", err
	}
	k[0] &= 248
	k[31] = (k[31] & 127) | 64
	pub, err := curve25519.X25519(k[:], curve25519.Basepoint)
	if err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(k[:]), base64.StdEncoding.EncodeToString(pub), nil
}

// ---- records ----

func decodePeer(r *store.Record) (*Peer, error) {
	var p Peer
	if err := json.Unmarshal(r.Data, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

func putPeer(ctx context.Context, ops store.Ops, p *Peer) error {
	data, _ := json.Marshal(p)
	return ops.PutRecord(ctx, &store.Record{Kind: KindPeer, ID: p.ID, Scope: "environment", ScopeID: p.EnvironmentID, Data: data, CreatedAt: p.CreatedAt})
}

func eachPeer(ctx context.Context, ops store.Ops, envIDs []string, fn func(*Peer)) error {
	f := store.RecordFilter{Kind: KindPeer}
	if len(envIDs) > 0 {
		f.Scope, f.ScopeIDs = "environment", envIDs
	}
	for page := (store.Page{Limit: 500}); ; {
		list, err := ops.ListRecords(ctx, f, page)
		if err != nil {
			return err
		}
		for _, r := range list.Items {
			if p, err := decodePeer(r); err == nil {
				fn(p)
			}
		}
		if list.Next == "" {
			return nil
		}
		page.After = list.Next
	}
}

func tunnels(ctx context.Context, ops store.Ops) ([]*Tunnel, error) {
	var out []*Tunnel
	for page := (store.Page{Limit: 500}); ; {
		list, err := ops.ListRecords(ctx, store.RecordFilter{Kind: KindServer}, page)
		if err != nil {
			return nil, err
		}
		for _, r := range list.Items {
			var t Tunnel
			if json.Unmarshal(r.Data, &t) == nil {
				out = append(out, &t)
			}
		}
		if list.Next == "" {
			return out, nil
		}
		page.After = list.Next
	}
}

// ---- addresses ----

// Pool is an environment's block: Prefix holds every device; Gateway is
// the interface's own address (the first host).
type Pool struct {
	Prefix  netip.Prefix
	Gateway netip.Addr
}

// PoolOf is the block number index of base, of prefix length bits.
func PoolOf(base string, bits, index int) (Pool, error) {
	b, err := netip.ParsePrefix(base)
	if err != nil || !b.Addr().Is4() || bits < b.Bits() || bits > 30 {
		return Pool{}, problem(500, "invalid_pool", "The tunnel address pool is not valid",
			fmt.Sprintf("connect.pool.base is %q and connect.pool.prefix %d: give an IPv4 range like 10.249.0.0/16 and a prefix between its own length and 30.", base, bits))
	}
	if index < 0 || index >= 1<<(bits-b.Bits()) {
		return Pool{}, problem(409, "pools_exhausted", "No tunnel block left",
			fmt.Sprintf("All %d blocks of /%d in connect.pool.base (%s) belong to environments. Use a larger range in connect.pool.base, or a longer connect.pool.prefix.", 1<<(bits-b.Bits()), bits, base))
	}
	a := b.Masked().Addr().As4()
	n := uint32(a[0])<<24 | uint32(a[1])<<16 | uint32(a[2])<<8 | uint32(a[3])
	n += uint32(index) << (32 - bits)
	start := netip.AddrFrom4([4]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)})
	return Pool{Prefix: netip.PrefixFrom(start, bits), Gateway: start.Next()}, nil
}

// Size is how many devices a block holds (no network, gateway or broadcast address).
func (p Pool) Size() int { return 1<<(32-p.Prefix.Bits()) - 3 }

// nextAddress is the lowest free device address of pool, or false.
func nextAddress(pool Pool, used map[netip.Addr]bool) (netip.Addr, bool) {
	a := pool.Gateway.Next()
	for range pool.Size() {
		if !used[a] {
			return a, true
		}
		a = a.Next()
	}
	return netip.Addr{}, false
}

// Pool reads the current pool settings for an index.
func (s *Service) Pool(index int) (Pool, error) {
	return PoolOf(SetPoolBase.Get(s.cfg, config.Instance), SetPoolPrefix.Get(s.cfg, config.Instance), index)
}

// Port is the UDP port of the tunnel with index.
func (s *Service) Port(index int) int { return SetWGPort.Get(s.cfg, config.Instance) + index }

// ---- devices ----

// Input connects a device.
type Input struct {
	ProjectID, EnvironmentID string
	UserID, UserName         string
	Device, System           string
	Mode                     string
	PublicKey                string // tunnel
	TokenID                  string // ports
	ThroughMain              bool   // whoever connects came through the main instance
	Chain                    config.Chain
}

// Upsert records a device, replacing the same user's earlier record for
// the same device and mode (its old session ends: it is marked replaced).
// Tunnel mode also makes the environment's tunnel record when it has none
// and draws the device an address. Returns the device and, in tunnel mode,
// the tunnel.
func (s *Service) Upsert(ctx context.Context, in Input) (*Peer, *Tunnel, []string, error) {
	in.Device = strings.TrimSpace(in.Device)
	if in.Device == "" || len(in.Device) > 64 {
		return nil, nil, nil, problem(422, "invalid_device", "Device name", "Name the device in 1 to 64 characters (the CLI sends its host name; --device sets another).")
	}
	if len(in.System) > 64 {
		in.System = in.System[:64]
	}
	if in.Mode == ModeTunnel {
		if _, err := ParseKey(in.PublicKey); err != nil {
			return nil, nil, nil, problem(422, "invalid_key", "Public key", err.Error())
		}
	}
	now := s.Now().UTC().Truncate(time.Second)
	p := &Peer{ID: "cpr_" + randomID(), ProjectID: in.ProjectID, EnvironmentID: in.EnvironmentID, UserID: in.UserID, UserName: in.UserName,
		Device: in.Device, System: in.System, Mode: in.Mode, TokenID: in.TokenID, ThroughMain: in.ThroughMain, CreatedAt: now, ExpiresAt: now.Add(SetPeerTTL.Get(s.cfg, in.Chain)), LastSeenAt: &now}
	var tun *Tunnel
	var replacedTokens []string
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		used := map[netip.Addr]bool{}
		var mine []*Peer
		keyTaken := false
		err := eachPeer(ctx, tx, []string{in.EnvironmentID}, func(o *Peer) {
			switch {
			case o.UserID == in.UserID && strings.EqualFold(o.Device, in.Device) && o.Mode == in.Mode && o.RevokedAt == nil:
				mine = append(mine, o)
			case o.Mode == ModeTunnel && o.Live(now):
				if a, err := netip.ParsePrefix(o.Address); err == nil {
					used[a.Addr()] = true
				}
			}
			keyTaken = keyTaken || in.Mode == ModeTunnel && o.Mode == ModeTunnel && o.PublicKey == in.PublicKey && o.Live(now) && o.UserID != in.UserID
		})
		if err != nil {
			return err
		}
		if keyTaken {
			return problem(409, "key_in_use", "Key in use", "Another account's device has this public key. Let the CLI make a new key (it does on every tunnel start).")
		}
		for _, o := range mine { // one device, one record: the old session ends
			o.RevokedAt, o.RevokedBy = &now, "replaced"
			if err := putPeer(ctx, tx, o); err != nil {
				return err
			}
			if o.TokenID != "" {
				replacedTokens = append(replacedTokens, o.TokenID)
			}
		}
		if in.Mode == ModeTunnel {
			t, err := s.tunnel(ctx, tx, in.ProjectID, in.EnvironmentID)
			if err != nil {
				return err
			}
			pool, err := s.Pool(t.Index)
			if err != nil {
				return err
			}
			a, ok := nextAddress(pool, used)
			if !ok {
				return problem(409, "pool_exhausted", "No tunnel address left",
					fmt.Sprintf("All %d addresses of this environment's block %s are taken by connected devices. Revoke devices you no longer use, or give each environment a larger block with a shorter connect.pool.prefix.", pool.Size(), pool.Prefix))
			}
			tun, p.PublicKey, p.Address = t, in.PublicKey, netip.PrefixFrom(a, 32).String()
		}
		return putPeer(ctx, tx, p)
	})
	if err != nil {
		return nil, nil, nil, err
	}
	s.Kick()
	return p, tun, replacedTokens, nil
}

// tunnel returns the environment's tunnel record, making it (a key pair
// sealed with the project's key and the lowest free block) when it has none.
func (s *Service) tunnel(ctx context.Context, tx store.Tx, projectID, envID string) (*Tunnel, error) {
	all, err := tunnels(ctx, tx)
	if err != nil {
		return nil, err
	}
	taken := map[int]bool{}
	for _, t := range all {
		if t.EnvironmentID == envID {
			return t, nil
		}
		taken[t.Index] = true
	}
	i := 0
	for taken[i] {
		i++
	}
	if _, err := s.Pool(i); err != nil {
		return nil, err
	}
	priv, pub, err := NewKey()
	if err != nil {
		return nil, err
	}
	sealed, err := s.st.Sealer().Seal(ctx, tx, secrets.Project(projectID), keyAD(envID), []byte(priv))
	if err != nil {
		return nil, err
	}
	t := &Tunnel{EnvironmentID: envID, ProjectID: projectID, Index: i, PrivateKey: sealed, PublicKey: pub}
	data, _ := json.Marshal(t)
	if err := tx.PutRecord(ctx, &store.Record{Kind: KindServer, ID: envID, Scope: "environment", ScopeID: envID, Data: data}); err != nil {
		return nil, err
	}
	return t, nil
}

// TunnelOf returns an environment's tunnel record, or nil.
func (s *Service) TunnelOf(ctx context.Context, envID string) (*Tunnel, error) {
	r, err := s.st.GetRecord(ctx, KindServer, envID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var t Tunnel
	return &t, json.Unmarshal(r.Data, &t)
}

// PrivateKey opens a tunnel's private key.
func (s *Service) PrivateKey(ctx context.Context, t *Tunnel) (string, error) {
	b, err := s.st.Sealer().Open(ctx, s.st, keyAD(t.EnvironmentID), t.PrivateKey)
	return string(b), err
}

// List returns the live devices of environments, newest first.
func (s *Service) List(ctx context.Context, envIDs ...string) ([]*Peer, error) {
	now := s.Now()
	out := []*Peer{}
	err := eachPeer(ctx, s.st, envIDs, func(p *Peer) {
		if p.Live(now) {
			out = append(out, p)
		}
	})
	slices.SortFunc(out, func(a, b *Peer) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return out, err
}

// Get returns a device, revoked or not.
func (s *Service) Get(ctx context.Context, id string) (*Peer, error) {
	r, err := s.st.GetRecord(ctx, KindPeer, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, problem(404, "not_found", "No such device", "It expired and was cleaned up, or never existed. Connect again: kild connect.")
	}
	if err != nil {
		return nil, err
	}
	return decodePeer(r)
}

// Gone explains a device that may no longer connect, or nil when it may.
func (s *Service) Gone(p *Peer) *Problem {
	switch {
	case p.RevokedAt != nil && p.RevokedBy == "replaced":
		return problem(410, "peer_replaced", "Connected again elsewhere",
			fmt.Sprintf("%s connected again with the same device name (%s), which ends this session. Give each session its own name with --device.", p.UserName, p.Device))
	case p.RevokedAt != nil:
		return problem(410, "peer_revoked", "Device revoked",
			fmt.Sprintf("%s revoked %s at %s. Connect again if you still may: kild connect.", p.RevokedBy, p.Device, p.RevokedAt.Local().Format("15:04")))
	case !s.Now().Before(p.ExpiresAt):
		return problem(410, "peer_expired", "Session expired", fmt.Sprintf("%s's session ran out (connect.peer.ttl). Connect again: kild connect.", p.Device))
	}
	return nil
}

// Revoke ends a device's session at once; the next sweep drops its tunnel
// peer. Answers the device as it was.
func (s *Service) Revoke(ctx context.Context, id, by string) (*Peer, error) {
	var out *Peer
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		r, err := tx.GetRecord(ctx, KindPeer, id)
		if errors.Is(err, store.ErrNotFound) {
			return problem(404, "not_found", "No such device", "It was revoked or expired already.")
		}
		if err != nil {
			return err
		}
		p, err := decodePeer(r)
		if err != nil {
			return err
		}
		out = p
		if p.RevokedAt != nil {
			return nil // revoking twice is the same as once
		}
		now := s.Now().UTC()
		p.RevokedAt, p.RevokedBy = &now, by
		return putPeer(ctx, tx, p)
	})
	if err != nil {
		return nil, err
	}
	s.Kick()
	return out, nil
}

// CutOffMain revokes, in tx, every device that was connected in a session that came through the main
// instance (D388), and says how many tunnels that ended. The others also have a token, which ends in the
// same transaction. The next sweep drops the tunnels, so it works from the server's host too.
func CutOffMain(ctx context.Context, tx store.Tx, now time.Time) (int, error) {
	list, err := throughMain(ctx, tx, now)
	n := 0
	for _, p := range list {
		at := now.UTC()
		p.RevokedAt, p.RevokedBy = &at, "Kild (the main instance was cut off)"
		if err := putPeer(ctx, tx, p); err != nil {
			return n, err
		}
		if p.Mode == ModeTunnel {
			n++
		}
	}
	return n, err
}

// WouldEnd counts the tunnels that CutOffMain would end.
func WouldEnd(ctx context.Context, ops store.Ops, now time.Time) (n int, err error) {
	list, err := throughMain(ctx, ops, now)
	for _, p := range list {
		if p.Mode == ModeTunnel {
			n++
		}
	}
	return n, err
}

func throughMain(ctx context.Context, ops store.Ops, now time.Time) (out []*Peer, err error) {
	err = eachPeer(ctx, ops, nil, func(p *Peer) {
		if p.ThroughMain && p.Live(now) {
			out = append(out, p)
		}
	})
	return out, err
}

// Heartbeat records that a device is alive with its traffic counters
// (totals since it connected) and answers it, or Gone's problem.
func (s *Service) Heartbeat(ctx context.Context, id string, rx, tx uint64) (*Peer, error) {
	var out *Peer
	err := s.st.Tx(ctx, func(t store.Tx) error {
		r, err := t.GetRecord(ctx, KindPeer, id)
		if errors.Is(err, store.ErrNotFound) {
			return problem(410, "peer_expired", "Session ended", "This device's session expired and was cleaned up. Connect again: kild connect.")
		}
		if err != nil {
			return err
		}
		p, err := decodePeer(r)
		if err != nil {
			return err
		}
		if g := s.Gone(p); g != nil {
			return g
		}
		now := s.Now().UTC().Truncate(time.Second)
		p.LastSeenAt = &now
		if p.Mode != ModeTunnel { // a tunnel's counters come from the node
			p.RxBytes, p.TxBytes = max(p.RxBytes, rx), max(p.TxBytes, tx)
		}
		out = p
		return putPeer(ctx, t, p)
	})
	return out, err
}

func randomID() string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
