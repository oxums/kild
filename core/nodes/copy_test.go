package nodes

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/router/gate"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
)

// What the second security review of D350 asked for: a copied disk, connections
// that outlive the machine they belong to, and callers that only cost time.

// 6: a copy of a node's disk makes the real machine renew, and then the copied
// certificate is worth nothing, also after a restart of the server.
func TestCopyLosesItsCertificate(t *testing.T) {
	r := newRig(t)
	m, _ := r.joined("berlin-1")
	if m.asked.Load() {
		t.Fatal("asked to renew without a reason")
	}
	clone := r.machine("clone")
	clone.id, clone.root = m.id, m.root
	_, err := clone.connect(0)
	refused(t, err, "duplicate")
	refused(t, clone.renew(), "duplicate") // or it would hold the newer certificate
	quiet := r.machine("quiet clone")      // one that never tried to connect
	quiet.id, quiet.root = m.id, m.root
	refused(t, quiet.renew(), "duplicate")

	eventually(t, "the real machine is asked to renew", m.asked.Load)
	must(t, m.renew())
	r.close() // a restart in the worst moment, and the copy, which runs anew too, is first at the door
	r.open()
	clone.boot = "clone, restarted"
	_, err = clone.connect(0)
	must(t, err)
	_, err = m.connect(0) // with the certificate that was made for the connected machine
	must(t, err)
	eventually(t, "it is asked once", func() bool { return !m.asked.Load() })
	_, err = clone.connect(0)
	refused(t, err, "certificate_replaced")
	refused(t, clone.renew(), "certificate_replaced")

	r.close()
	r.open()
	_, err = clone.connect(0) // first at the door
	refused(t, err, "certificate_replaced")
	_, err = m.connect(0)
	must(t, err)
	eventually(t, "all is well", func() bool { n := r.node("berlin-1"); return n.State == StateReady && len(n.Warnings) == 0 })
}

// A connection that was renewed stays open for its last call. That call must not
// outlive the machine's right to be this node.
func TestOldConnectionEndsWithTheMachine(t *testing.T) {
	for how, end := range map[string]func(*testing.T, *rig){
		"removed": func(t *testing.T, r *rig) {
			_, err := r.s.Remove(r.ctx, "berlin-1", RemoveLeave)
			must(t, err)
		},
		"replaced": func(t *testing.T, r *rig) {
			_, err := r.machine("fresh").join(r.token("", "berlin-1").Token)
			must(t, err)
		},
	} {
		t.Run(how, func(t *testing.T) {
			r := newRig(t, func(o *Options) {
				o.Inspect = func(context.Context, string, bool) ([]Check, error) {
					return []Check{{Step: "containerd", Name: "containerd", OK: true}}, nil
				}
			})
			m, _ := r.joined("berlin-1")
			eventually(t, "its check is done", func() bool { return len(r.node("berlin-1").Checks) > 0 })
			mem := r.member("berlin-1")
			st := r.containers(m.id.NodeID).Exec(r.ctx)
			must(t, st.Send(&containerv1.ExecRequest{}))
			_, err := st.Receive()
			must(t, err)
			old := r.s.pick(m.id.NodeID, true, nil)
			must(t, m.renew())
			_, err = m.connect(0)
			must(t, err)
			_, err = st.Receive()
			must(t, err) // the running call goes on

			end(t, r)
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				for {
					if _, err := st.Receive(); err != nil {
						return
					}
				}
			}()
			select {
			case <-ended:
			case <-time.After(10 * time.Second):
				t.Fatal("a call on the old connection is still open")
			}
			r.s.alive(mem, old, &nodev1.HeartbeatResponse{CpuCores: 999}) // its last answer arrives late
			if mem.usage != nil && mem.usage.CPUCores == 999 {
				t.Fatal("the old machine's answer counts as the node's")
			}
			if how == "replaced" {
				if n := r.node("berlin-1"); len(n.Checks) != 0 || n.Usage != nil {
					t.Fatalf("the new machine shows what was found on the old one: %+v %+v", n.Checks, n.Usage)
				}
			}
		})
	}
}

// 24: a server whose clock went back still gives a replacement the newest certificate.
func TestReplacementIsNewestWhateverTheClock(t *testing.T) {
	r := newRig(t)
	m, _ := r.joined("berlin-1")
	r.advance(2 * time.Hour)
	must(t, m.renew()) // and it has not used the new one yet
	r.advance(-2 * time.Hour)
	fresh := r.machine("fresh")
	_, err := fresh.join(r.token("", "berlin-1").Token)
	must(t, err)
	_, err = m.connect(0)
	refused(t, err, "certificate_replaced")
	_, err = fresh.connect(0)
	must(t, err)
}

// 3: a machine whose first join was cut short is one node, however often that happens.
func TestHalfJoinedAgainAndAgain(t *testing.T) {
	r := newRig(t)
	var was string
	for _, boot := range []string{"a", "b", "c"} { // each time the disk lost the key
		m := r.machine(boot)
		m.facts.Machine = strings.Repeat("e", 64)
		res, err := m.join(r.token("", "").Token)
		must(t, err)
		if was != "" && res.NodeId != was {
			t.Fatalf("%s became another node", boot)
		}
		was = res.NodeId
		r.advance(time.Hour)
	}
}

// Signing requests that are slow to check or not ours are refused at once, also
// while another change is under way, and the command still works afterwards.
func TestOddSigningRequests(t *testing.T) {
	r := newRig(t)
	csr := func(key any) []byte {
		b, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
		must(t, err)
		return b
	}
	big, err := rsa.GenerateKey(rand.Reader, 2048)
	must(t, err)
	curve, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	must(t, err)
	_, good, err := link.NewRequest()
	must(t, err)
	forged := bytes.Clone(good)
	forged[len(forged)-1] ^= 1
	node, _ := r.joined("berlin-1")
	tok := r.token("", "")
	r.s.wmu.Lock()
	for name, b := range map[string][]byte{"RSA": csr(big), "another curve": csr(curve), "signed by another key": forged, "too large": append(good, make([]byte, maxRequest)...), "nothing": nil} {
		m := r.machine("x")
		m.csr = b
		_, err := m.join(tok.Token)
		refused(t, err, "invalid")
		cl, _, done, err := node.service()
		must(t, err)
		_, err = cl.Renew(r.ctx, connect.NewRequest(&nodev1.RenewRequest{Csr: b, BootId: node.boot}))
		done()
		if ref := refused(t, err, "invalid"); name == "RSA" && !strings.Contains(ref.Message, "P-256") {
			t.Error(ref.Message)
		}
	}
	r.s.wmu.Unlock()
	_, err = r.machine("m").join(tok.Token)
	must(t, err)
}

// Hanging up before the answer does not make a guess free, and does not waste a good command.
func TestHangingUpIsCounted(t *testing.T) {
	r := newRig(t)
	r.set("cluster.join.max_attempts", 3)
	tok, err := link.ParseToken(r.token("berlin-1", "").Token)
	must(t, err)
	try := func(from, secret string) error {
		ctx, cancel := context.WithCancel(context.WithValue(r.ctx, callerKey{}, caller{addr: netip.MustParseAddr(from)}))
		cancel()
		_, err := rpc{r.s}.Join(ctx, connect.NewRequest(&nodev1.JoinRequest{TokenId: tok.ID, Secret: secret, Csr: r.machine("x").csr, Facts: &nodev1.NodeFacts{}}))
		return err
	}
	for range 3 {
		refused(t, try("203.0.113.9", strings.Repeat("0", 64)), "token_unknown")
	}
	refused(t, try("203.0.113.9", tok.Secret), "too_many_attempts")
	if n := len(r.audits("node.join.refused")); n != 3 {
		t.Fatalf("%d of 3 refusals are in the audit log", n)
	}
	must(t, try("203.0.113.10", tok.Secret))
	r.member("berlin-1")
}

// Only calls that change nothing are sent twice.
func TestOnlyReadsRepeat(t *testing.T) {
	for name, want := range map[string]bool{"List": true, "GetStatus": true, "CheckRequirements": true, "Checkpoint": false, "Create": false, "Stop": false, "Exec": false, "Restore": false} {
		if readOnly("/kild.container.v1.ContainerService/"+name) != want {
			t.Errorf("%s: want %v", name, want)
		}
	}
}

type fakeConn struct {
	net.Conn
	from   string
	closed atomic.Bool
}

func (c *fakeConn) RemoteAddr() net.Addr {
	return net.TCPAddrFromAddrPort(netip.AddrPortFrom(netip.MustParseAddr(c.from), 1))
}
func (c *fakeConn) Close() error { c.closed.Store(true); return nil }

type fakeListener struct {
	net.Listener
	next net.Conn
}

func (l *fakeListener) Accept() (net.Conn, error) { return l.next, nil }

// When the door is full, whoever holds the most of it makes room, not whoever came first.
func TestCrowdMakesRoom(t *testing.T) {
	ln := &fakeListener{}
	l := &slots{Listener: ln, max: func() int { return 12 }, life: func() time.Duration { return time.Minute }, each: map[gate.BucketKey]int{}}
	arrive := func(from string) *fakeConn {
		c := &fakeConn{from: from}
		ln.next = c
		_, err := l.Accept()
		must(t, err)
		return c
	}
	node := arrive("198.51.100.1")
	var crowd []*fakeConn
	for range 11 {
		crowd = append(crowd, arrive("203.0.113.9"))
	}
	late := arrive("198.51.100.2")
	if node.closed.Load() || late.closed.Load() || !crowd[0].closed.Load() || crowd[1].closed.Load() {
		t.Fatalf("closed: node %v, late %v, the crowd's oldest %v and next %v", node.closed.Load(), late.closed.Load(), crowd[0].closed.Load(), crowd[1].closed.Load())
	}
	if len(l.open) != 12 {
		t.Fatalf("%d connections are open", len(l.open))
	}
}

// 7, on the server's side: its clock was hours ahead and was set right. The
// certificates it made meanwhile start in the future, and still let their nodes in.
func TestServerClockGoesBack(t *testing.T) {
	r := newRig(t)
	r.advance(3 * time.Hour)
	m := r.machine("a")
	_, err := m.join(r.token("berlin-1", "").Token)
	must(t, err)
	r.advance(-3 * time.Hour)
	_, err = m.connect(0)
	must(t, err)
	must(t, m.renew())
	_, err = m.connect(0)
	must(t, err)
}

// A copy that only asks for a certificate, and gets one while the machine is
// away, does not keep it: the machine is asked to renew when it is back.
func TestQuietCopyIsOutrun(t *testing.T) {
	r := newRig(t)
	m, cut := r.joined("berlin-1")
	quiet := r.machine("quiet")
	quiet.id, quiet.root = m.id, m.root
	cut()
	eventually(t, "disconnected", func() bool { return r.node("berlin-1").Stale })
	must(t, quiet.renew())
	_, err := m.connect(0)
	must(t, err)
	eventually(t, "asked to renew", m.asked.Load)
	_, err = quiet.connect(0) // its certificate is the newer one, and proves nothing: nobody was connected when it was made
	refused(t, err, "duplicate")
	must(t, m.renew())
	_, err = m.connect(0)
	must(t, err)
	_, err = quiet.connect(0)
	refused(t, err, "certificate_replaced")
}

// Asking for a certificate is enough to give a copy away.
func TestCopyThatOnlyAsks(t *testing.T) {
	r := newRig(t)
	m, _ := r.joined("berlin-1")
	quiet := r.machine("quiet")
	quiet.id, quiet.root = m.id, m.root
	refused(t, quiet.renew(), "duplicate")
	eventually(t, "a try alone makes the machine renew", m.asked.Load)
}

// A copy that was refused stays refused over a restart of the server, whoever comes first.
func TestRefusedCopyIsRemembered(t *testing.T) {
	r := newRig(t)
	m, _ := r.joined("berlin-1")
	clone := r.machine("clone")
	clone.id, clone.root = m.id, m.root
	_, err := clone.connect(0)
	refused(t, err, "duplicate")
	r.close()
	r.open()
	_, err = clone.connect(0)
	refused(t, err, "duplicate")
	_, err = m.connect(0)
	must(t, err)
}
