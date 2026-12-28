package connect

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/curve25519"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

type fixture struct {
	ctx context.Context
	svc *Service
	now time.Time
	pid string
}

func newFixture(t *testing.T, file map[string]any) *fixture {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	master, _, _, err := secrets.LoadMasterKey(dir, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	keys, err := secrets.New(master)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.NewResolver(config.NewMemStore(), file)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db"), Config: cfg, Secrets: keys})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ws := &domain.Workspace{Name: "Team"}
	if err := st.CreateWorkspace(ctx, ws, ""); err != nil {
		t.Fatal(err)
	}
	pr := &domain.Project{WorkspaceID: ws.ID, Name: "shop"}
	if err := st.CreateProject(ctx, pr); err != nil {
		t.Fatal(err)
	}
	f := &fixture{ctx: ctx, svc: New(st, cfg, slog.New(slog.DiscardHandler)), now: time.Unix(1_800_000_000, 0).UTC(), pid: pr.ID}
	f.svc.Now = func() time.Time { return f.now }
	return f
}

func pubKey(t *testing.T) string {
	t.Helper()
	_, pub, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

func (f *fixture) tunnel(t *testing.T, env, user, device string) (*Peer, *Tunnel, error) {
	t.Helper()
	p, tun, _, err := f.svc.Upsert(f.ctx, Input{ProjectID: f.pid, EnvironmentID: env, UserID: user, UserName: user, Device: device, Mode: ModeTunnel,
		PublicKey: pubKey(t), Chain: config.Instance})
	return p, tun, err
}

// fakeNode is a network component: the peer set it was last given per environment.
type fakeNode struct {
	peers map[string][]string
	calls int
}

func (n *fakeNode) hooks() Hooks {
	return Hooks{Apply: func(_ context.Context, t *Tunnel, peers []*Peer) ([]Status, error) {
		n.calls++
		var keys []string
		var st []Status
		for _, p := range peers {
			keys = append(keys, p.Address)
			st = append(st, Status{PublicKey: p.PublicKey, LastHandshake: time.Unix(1_800_000_100, 0), Rx: 10, Tx: 20})
		}
		n.peers[t.EnvironmentID] = keys
		return st, nil
	}}
}

func code(err error) string {
	var p *Problem
	if errors.As(err, &p) {
		return p.Code
	}
	return ""
}

// Edge case 11: a full block refuses with the count and the setting.
func TestPoolExhausted(t *testing.T) {
	f := newFixture(t, map[string]any{"connect.pool.prefix": 30}) // 4 addresses: 1 device
	if _, _, err := f.tunnel(t, "env_a", "u1", "laptop"); err != nil {
		t.Fatal(err)
	}
	_, _, err := f.tunnel(t, "env_a", "u2", "desk")
	if code(err) != "pool_exhausted" || !strings.Contains(err.Error(), "All 1 addresses") || !strings.Contains(err.Error(), "connect.pool.prefix") {
		t.Fatalf("second device: %v", err)
	}
	if _, _, err := f.tunnel(t, "env_b", "u2", "desk"); err != nil { // another environment has its own block
		t.Fatal(err)
	}
	if _, err := PoolOf("10.249.0.0/16", 24, 256); code(err) != "pools_exhausted" {
		t.Fatalf("no blocks left: %v", err)
	}
}

// Edge case 18: two devices of one user are two peers, each revocable;
// the same device connecting again replaces its earlier session.
func TestPeerPerDevice(t *testing.T) {
	f := newFixture(t, nil)
	a, _, err := f.tunnel(t, "env_a", "u1", "laptop")
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := f.tunnel(t, "env_a", "u1", "desk")
	if err != nil {
		t.Fatal(err)
	}
	if a.Address == b.Address {
		t.Fatal("two devices share an address")
	}
	list, _ := f.svc.List(f.ctx, "env_a")
	if len(list) != 2 {
		t.Fatalf("live devices: %d", len(list))
	}
	if _, err := f.svc.Revoke(f.ctx, a.ID, "Ada"); err != nil {
		t.Fatal(err)
	}
	if list, _ = f.svc.List(f.ctx, "env_a"); len(list) != 1 || list[0].ID != b.ID {
		t.Fatalf("after revoking one: %+v", list)
	}
	again, _, err := f.tunnel(t, "env_a", "u1", "desk")
	if err != nil {
		t.Fatal(err)
	}
	old, _ := f.svc.Get(f.ctx, b.ID)
	if g := f.svc.Gone(old); g == nil || g.Code != "peer_replaced" {
		t.Fatalf("the replaced session: %v", g)
	}
	if again.Address != a.Address { // revoked and replaced addresses are free again: the lowest is drawn
		t.Fatalf("address %s, want %s", again.Address, a.Address)
	}
	// Ports sessions: the replaced one's token is handed back to be revoked.
	p1, _, _, _ := f.svc.Upsert(f.ctx, Input{ProjectID: f.pid, EnvironmentID: "env_a", UserID: "u1", Device: "laptop", Mode: ModePorts, TokenID: "tok_1", Chain: config.Instance})
	_, _, replaced, _ := f.svc.Upsert(f.ctx, Input{ProjectID: f.pid, EnvironmentID: "env_a", UserID: "u1", Device: "laptop", Mode: ModePorts, TokenID: "tok_2", Chain: config.Instance})
	if len(replaced) != 1 || replaced[0] != "tok_1" || p1 == nil {
		t.Fatalf("replaced tokens %v", replaced)
	}
	// Another account cannot take a live key.
	key := pubKey(t)
	if _, _, _, err := f.svc.Upsert(f.ctx, Input{ProjectID: f.pid, EnvironmentID: "env_a", UserID: "u1", Device: "x", Mode: ModeTunnel, PublicKey: key, Chain: config.Instance}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := f.svc.Upsert(f.ctx, Input{ProjectID: f.pid, EnvironmentID: "env_a", UserID: "u2", Device: "y", Mode: ModeTunnel, PublicKey: key, Chain: config.Instance}); code(err) != "key_in_use" {
		t.Fatalf("someone else's key: %v", err)
	}
	if _, _, _, err := f.svc.Upsert(f.ctx, Input{ProjectID: f.pid, EnvironmentID: "env_a", UserID: "u1", Device: "z", Mode: ModeTunnel, PublicKey: "nope", Chain: config.Instance}); code(err) != "invalid_key" {
		t.Fatalf("a bad key: %v", err)
	}
}

// Edge case 8: a revoked peer leaves the node's set on the next sweep, and
// its CLI learns who revoked it from the heartbeat.
func TestRevokeLive(t *testing.T) {
	f := newFixture(t, nil)
	a, _, _ := f.tunnel(t, "env_a", "u1", "laptop")
	b, _, _ := f.tunnel(t, "env_a", "u2", "desk")
	node := &fakeNode{peers: map[string][]string{}}
	if err := f.svc.Sweep(f.ctx, node.hooks()); err != nil {
		t.Fatal(err)
	}
	if len(node.peers["env_a"]) != 2 {
		t.Fatalf("node peers %v", node.peers)
	}
	if _, err := f.svc.Revoke(f.ctx, a.ID, "Grace"); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Sweep(f.ctx, node.hooks()); err != nil {
		t.Fatal(err)
	}
	if got := node.peers["env_a"]; len(got) != 1 || got[0] != b.Address {
		t.Fatalf("after revoke: %v", got)
	}
	_, err := f.svc.Heartbeat(f.ctx, a.ID, 0, 0)
	if code(err) != "peer_revoked" || !strings.Contains(err.Error(), "Grace") {
		t.Fatalf("heartbeat of a revoked device: %v", err)
	}
	// The sweep recorded the node's handshake and counters on the live one.
	cur, _ := f.svc.Get(f.ctx, b.ID)
	if cur.LastSeenAt == nil || cur.RxBytes != 10 || cur.TxBytes != 20 {
		t.Fatalf("recorded %+v", cur)
	}
	// A revoke between the sweep's read and its write is not undone.
	if r, _ := f.svc.Get(f.ctx, a.ID); r.RevokedAt == nil {
		t.Fatal("revocation lost")
	}
}

// Edge case 16: every sweep hands the node the whole set, so a node that
// restarted and lost its peers gets them back from the records.
func TestAgentRestartRestoresPeers(t *testing.T) {
	f := newFixture(t, nil)
	for _, d := range [][2]string{{"u1", "laptop"}, {"u2", "desk"}} {
		if _, _, err := f.tunnel(t, "env_a", d[0], d[1]); err != nil {
			t.Fatal(err)
		}
	}
	node := &fakeNode{peers: map[string][]string{}}
	_ = f.svc.Sweep(f.ctx, node.hooks())
	node.peers = map[string][]string{} // the agent restarted
	_ = f.svc.Sweep(f.ctx, node.hooks())
	if len(node.peers["env_a"]) != 2 {
		t.Fatalf("restored %v", node.peers)
	}
}

// Edge case 15: a killed client's device expires and the sweep removes it
// (the CLI's --cleanup is TestConnectCleanupFiles in cmd/kild); an
// environment that no longer allows connect has its devices revoked.
func TestCleanup(t *testing.T) {
	f := newFixture(t, nil)
	a, _, _ := f.tunnel(t, "env_a", "u1", "laptop")
	node := &fakeNode{peers: map[string][]string{}}
	f.now = f.now.Add(13 * time.Hour) // past connect.peer.ttl
	if err := f.svc.Sweep(f.ctx, node.hooks()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Get(f.ctx, a.ID); code(err) != "not_found" {
		t.Fatalf("expired device kept: %v", err)
	}
	if len(node.peers["env_a"]) != 0 {
		t.Fatalf("expired peer on the node: %v", node.peers)
	}
	b, _, _ := f.tunnel(t, "env_a", "u1", "laptop")
	var ended []*Peer
	h := node.hooks()
	h.Allowed = func(context.Context, string, string) bool { return false }
	h.Ended = func(_ context.Context, p []*Peer) { ended = p }
	_ = f.svc.Sweep(f.ctx, h)
	if len(ended) != 1 || ended[0].ID != b.ID || len(node.peers["env_a"]) != 0 {
		t.Fatalf("turned off: ended %v, node %v", ended, node.peers)
	}
	// An environment that is gone takes its tunnel record with it.
	h.Apply = func(context.Context, *Tunnel, []*Peer) ([]Status, error) { return nil, ErrEnvironmentGone }
	_ = f.svc.Sweep(f.ctx, h)
	if t2, _ := f.svc.TunnelOf(f.ctx, "env_a"); t2 != nil {
		t.Fatal("tunnel of a deleted environment kept")
	}
}

// The tunnel's key is sealed, opens again, and its public half matches.
func TestTunnelKeySealed(t *testing.T) {
	f := newFixture(t, nil)
	_, tun, _ := f.tunnel(t, "env_a", "u1", "laptop")
	if strings.Contains(tun.PrivateKey, "=") && len(tun.PrivateKey) == 44 {
		t.Fatal("private key stored in the clear")
	}
	priv, err := f.svc.PrivateKey(f.ctx, tun)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := base64.StdEncoding.DecodeString(priv)
	pub, _ := curve25519.X25519(k, curve25519.Basepoint)
	if base64.StdEncoding.EncodeToString(pub) != tun.PublicKey {
		t.Fatal("public key does not match")
	}
	_, t2, _ := f.tunnel(t, "env_b", "u1", "laptop")
	if t2.Index == tun.Index || f.svc.Port(t2.Index) == f.svc.Port(tun.Index) {
		t.Fatal("two environments share a block or port")
	}
	if _, err := ParseKey(base64.StdEncoding.EncodeToString(make([]byte, 31))); err == nil {
		t.Fatal("short key accepted")
	}
	var junk [32]byte
	_, _ = rand.Read(junk[:])
	if _, err := ParseKey(base64.StdEncoding.EncodeToString(junk[:])); err != nil {
		t.Fatal(err)
	}
}

// TestCutOffMain: devices that were connected in a session of the main instance go, the others stay.
func TestCutOffMain(t *testing.T) {
	f := newFixture(t, nil)
	through := func(device, mode string) *Peer {
		t.Helper()
		in := Input{ProjectID: f.pid, EnvironmentID: "env_a", UserID: "u1", UserName: "Eve", Device: device, Mode: mode, ThroughMain: true, Chain: config.Instance}
		if mode == ModeTunnel {
			in.PublicKey = pubKey(t)
		} else {
			in.TokenID = "tok_1"
		}
		p, _, _, err := f.svc.Upsert(f.ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	tunnel, ports := through("laptop", ModeTunnel), through("phone", ModePorts)
	mine, _, err := f.tunnel(t, "env_a", "u1", "desk")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := WouldEnd(f.ctx, f.svc.st, f.now); n != 1 || err != nil { // the one with a token is counted as that
		t.Fatalf("%d %v", n, err)
	}
	for _, want := range []int{1, 0} {
		if err := f.svc.st.Tx(f.ctx, func(tx store.Tx) error {
			n, err := CutOffMain(f.ctx, tx, f.now)
			if n != want {
				t.Errorf("%d, want %d", n, want)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	list, err := f.svc.List(f.ctx, "env_a")
	if err != nil || len(list) != 1 || list[0].ID != mine.ID {
		t.Errorf("left: %+v %v (not %s and %s)", list, err, tunnel.ID, ports.ID)
	}
	node := &fakeNode{peers: map[string][]string{}}
	if err := f.svc.Sweep(f.ctx, node.hooks()); err != nil {
		t.Fatal(err)
	}
	if got := node.peers["env_a"]; len(got) != 1 || got[0] != mine.Address {
		t.Errorf("the network still lets in %v", got)
	}
}
