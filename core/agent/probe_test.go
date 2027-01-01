package agent

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/portprobe"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
	"github.com/lu2000luk/kild/gen/kild/node/v1/nodev1connect"
)

// A machine opens a port for a question for as long as the server listens to it,
// says when another program has the port, and asks only at other machines.
func TestProbeOnANode(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle(nodev1connect.NewNodeAgentServiceHandler(&nodeService{}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	n := nodev1connect.NewNodeAgentServiceClient(srv.Client(), srv.URL)
	question, answer := portprobe.New()
	open := func(ctx context.Context, port int, question []byte) (*connect.ServerStreamForClient[nodev1.OpenProbeResponse], *nodev1.OpenProbeResponse) {
		t.Helper()
		s, err := n.OpenProbe(ctx, connect.NewRequest(&nodev1.OpenProbeRequest{Protocol: "tcp", Port: uint32(port), Low: 20000, High: 32000, Question: question, Answer: answer, OpenMs: 10_000, PeekMs: 200})) //nolint:gosec // a port
		ok(t, err)
		t.Cleanup(func() { _ = s.Close() })
		if !s.Receive() {
			t.Fatalf("it said nothing: %v", s.Err())
		}
		return s, s.Msg()
	}
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	_, at := open(ctx, 0, question)
	if at.Port < 20000 || at.Port > 32000 || at.Taken || at.Problem != "" {
		t.Fatalf("a free port: %v", at)
	}
	ask := func(host string) (*nodev1.DialProbeResponse, error) {
		ip, err := netip.ParseAddr(host)
		ok(t, err)
		res, err := n.DialProbe(t.Context(), connect.NewRequest(&nodev1.DialProbeRequest{Protocol: "tcp", Address: netip.AddrPortFrom(ip, uint16(at.Port)).String(), Question: question, TimeoutMs: 1000})) //nolint:gosec // a port
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	}
	if _, err := ask("127.0.0.1"); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("it asks at what listens on this machine alone: %v", err)
	}
	mine, own := "", map[string]bool{}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr().Is4() && p.Addr().IsGlobalUnicast() {
			mine = p.Addr().String()
			own[mine] = true
		}
	}
	if mine != "" { // as from outside
		got, err := ask(mine)
		ok(t, err)
		if from, right := portprobe.Right(got.Answer, answer); !right || !own[from.String()] { // another one of them where Docker masquerades
			t.Errorf("asked at %s it met %s, and the answer is right: %v, from %s", mine, got.Met, right, from)
		}
	}

	leave() // the server has its answer, or is gone
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		l, err := net.Listen("tcp4", netip.AddrPortFrom(netip.IPv4Unspecified(), uint16(at.Port)).String()) //nolint:gosec // a port
		if err == nil {
			defer func() { _ = l.Close() }()
			break
		}
		if time.Now().After(end) {
			t.Fatalf("the port stays open: %v", err)
		}
	}
	if _, r := open(t.Context(), int(at.Port), question); !r.Taken || r.Port != 0 { // by this test now
		t.Errorf("another program has the port: %v", r)
	}
	if _, r := open(t.Context(), 0, question[1:]); r.Problem == "" || r.Port != 0 {
		t.Errorf("half a question: %v", r)
	}
}
