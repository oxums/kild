package rfc2136_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/miekg/dns"

	"github.com/lu2000luk/kild/core/component"
	dnsv1 "github.com/lu2000luk/kild/gen/kild/dns/v1"
	"github.com/lu2000luk/kild/gen/kild/dns/v1/dnsv1connect"
	"github.com/lu2000luk/kild/plugins/dns/rfc2136"
	"github.com/lu2000luk/kild/test/conformance"
)

const (
	keyName = "kild-key."
	secret  = "c2VjcmV0LXNlY3JldC1zZWNyZXQtc2VjcmV0LTMyYg=="
)

// server is an authoritative server for example.com in memory, run by
// miekg/dns with TSIG checked on every request: SOA queries, AXFR and
// UPDATE as RFC 2136 §2.5 describes them. badTime answers every request
// NOTAUTH with TSIG error BADTIME, as a server whose clock is off does.
type server struct {
	mu      sync.Mutex
	rrs     []dns.RR
	badTime bool
}

func (s *server) reply(w dns.ResponseWriter, req, m *dns.Msg) {
	if t := req.IsTsig(); t != nil {
		m.SetTsig(t.Hdr.Name, t.Algorithm, 300, int64(t.TimeSigned)) //nolint:gosec // a 48-bit time
	}
	_ = w.WriteMsg(m)
}

func (s *server) ServeDNS(w dns.ResponseWriter, req *dns.Msg) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := new(dns.Msg).SetReply(req)
	if req.IsTsig() == nil || w.TsigStatus() != nil {
		m.Rcode = dns.RcodeNotAuth
		_ = w.WriteMsg(m)
		return
	}
	if s.badTime {
		m.Rcode = dns.RcodeNotAuth
		t := req.IsTsig()
		m.SetTsig(t.Hdr.Name, t.Algorithm, 300, int64(t.TimeSigned)) //nolint:gosec // a 48-bit time
		m.IsTsig().Error = dns.RcodeBadTime
		_ = w.WriteMsg(m)
		return
	}
	soa, _ := dns.NewRR("example.com. 3600 IN SOA ns1.example.com. admin.example.com. 1 7200 3600 1209600 300")
	q := req.Question[0]
	if !strings.EqualFold(q.Name, "example.com.") {
		m.Rcode = dns.RcodeNotAuth
		s.reply(w, req, m)
		return
	}
	switch {
	case req.Opcode == dns.OpcodeUpdate:
		for _, rr := range req.Ns {
			h := rr.Header()
			switch h.Class {
			case dns.ClassANY:
				var keep []dns.RR
				for _, x := range s.rrs {
					if !(strings.EqualFold(x.Header().Name, h.Name) && x.Header().Rrtype == h.Rrtype) {
						keep = append(keep, x)
					}
				}
				s.rrs = keep
			case dns.ClassNONE:
				var keep []dns.RR
				for _, x := range s.rrs {
					c := dns.Copy(rr)
					c.Header().Class, c.Header().Ttl = dns.ClassINET, x.Header().Ttl
					if !dns.IsDuplicate(x, c) {
						keep = append(keep, x)
					}
				}
				s.rrs = keep
			default:
				s.rrs = append(s.rrs, dns.Copy(rr))
			}
		}
	case q.Qtype == dns.TypeAXFR:
		m.Answer = append(append([]dns.RR{soa}, s.rrs...), soa)
	default:
		m.Answer = []dns.RR{soa}
	}
	s.reply(w, req, m)
}

func start(t *testing.T, s *server) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	srv := &dns.Server{Listener: l, Handler: s, TsigSecret: map[string]string{keyName: secret}, NotifyStartedFunc: func() { close(started) },
		MsgAcceptFunc: func(dns.Header) dns.MsgAcceptAction { return dns.MsgAccept }} // the default refuses UPDATE with NOTIMP
	go func() { _ = srv.ActivateAndServe() }()
	<-started
	t.Cleanup(func() { _ = srv.Shutdown() })
	return l.Addr().String()
}

func config(addr string) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{"server": addr, "zones": "example.com", "keyName": "kild-key", "algorithm": "hmac-sha256", "secret": secret})
	return raw
}

func TestConformance(t *testing.T) {
	addr := start(t, &server{})
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "dns", Config: config(addr),
		Definition: component.Definition{ID: rfc2136.ID, Mode: component.ModeInProc, Factory: rfc2136.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

// TestTSIGClock (edge case 20): a server that answers BADTIME gets an error
// that names the clock and the fix.
func TestTSIGClock(t *testing.T) {
	addr := start(t, &server{badTime: true})
	p, _ := rfc2136.New(nil)
	if err := p.Configure(context.Background(), config(addr)); err != nil {
		t.Fatal(err)
	}
	h := p.Test(context.Background(), config(addr))
	if h.Ok || !strings.Contains(h.Message, "clock") || !strings.Contains(h.Message, "NTP") {
		t.Fatalf("Test: ok %v, %q; want a failure naming the clock and NTP", h.Ok, h.Message)
	}
	c := client(t, addr)
	_, err := c.UpsertRecords(context.Background(), connect.NewRequest(&dnsv1.UpsertRecordsRequest{Zone: "example.com",
		Records: []*dnsv1.Record{{Name: "www", Type: "A", Data: "192.0.2.1", TtlSeconds: 300}}}))
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != connect.CodeFailedPrecondition || !strings.Contains(ce.Message(), "BADTIME") {
		t.Fatalf("error %v, want FailedPrecondition naming BADTIME", err)
	}
}

// TestWrongKey: a secret the server does not share is refused with the key named.
func TestWrongKey(t *testing.T) {
	addr := start(t, &server{})
	raw, _ := json.Marshal(map[string]any{"server": addr, "zones": "example.com", "keyName": "kild-key", "secret": "b3RoZXI="})
	p, _ := rfc2136.New(nil)
	h := p.Test(context.Background(), raw)
	if h.Ok || !strings.Contains(h.Message, "kild-key") {
		t.Fatalf("Test: ok %v, %q; want a failure naming the key", h.Ok, h.Message)
	}
}

func client(t *testing.T, addr string) dnsv1connect.DNSServiceClient {
	t.Helper()
	p, _ := rfc2136.New(nil)
	if err := p.Configure(context.Background(), config(addr)); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	p.Mount(mux)
	cs := httptest.NewServer(mux)
	t.Cleanup(cs.Close)
	return dnsv1connect.NewDNSServiceClient(cs.Client(), cs.URL)
}
