package cf

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// cloudflared's own lines (2025.x), trimmed.
const cloudflaredLog = `2026-01-02T10:00:00Z INF Starting metrics server on 127.0.0.1:20241/metrics
2026-01-02T10:00:01Z INF Registered tunnel connection connIndex=0 connection=aaa event=0 ip=198.41.192.7 location=fra06 protocol=quic
2026-01-02T10:00:01Z INF Registered tunnel connection connIndex=1 connection=bbb event=0 ip=198.41.200.13 location=ams01 protocol=quic
2026-01-02T10:00:02Z INF Registered tunnel connection connIndex=2 connection=ccc event=0 ip=198.41.192.27 location=fra06 protocol=quic
2026-01-02T10:00:03Z INF Unregistered tunnel connection connIndex=2 event=0 ip=198.41.192.27`

const cloudflaredMetrics = `# HELP quic_client_smoothed_rtt Calculated smoothed RTT measured on a connection in millisec
# TYPE quic_client_smoothed_rtt gauge
quic_client_smoothed_rtt{conn_index="0"} 20
quic_client_smoothed_rtt{conn_index="1"} 40
quic_client_lost_packets{conn_index="0",reason="timeout"} 3
quic_client_lost_packets{conn_index="1",reason="reordering"} 2
cloudflared_tunnel_ha_connections 2
`

func TestConnectorReadsTunnel(t *testing.T) {
	c := newConnector(slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.cancel = func() {}
	for _, l := range strings.Split(cloudflaredLog, "\n") {
		c.read(l)
	}
	q := parseQUIC(strings.NewReader(cloudflaredMetrics))
	c.quic = q
	h := c.health()
	if h == nil || h.Connections != 2 || !slices.Equal(h.Locations, []string{"ams01", "fra06"}) || h.Protocol != "quic" ||
		h.RttMs != 30 || h.LostPackets != 5 || h.MetricsUrl != "http://127.0.0.1:20241/metrics" {
		t.Fatalf("health %+v, want 2 connections to ams01 and fra06 over quic, 30 ms, 5 lost", h)
	}
	if p := rttProblem(h, &Config{}); p != nil {
		t.Errorf("30 ms under the default 150 raised %v", p)
	}
	if p := rttProblem(h, &Config{RTTWarnMillis: 25}); p == nil || p.Code != "tunnel_rtt" || !strings.Contains(p.Fix, "http2") {
		t.Errorf("30 ms over 25: %v, want tunnel_rtt with the http2 fix", p)
	}
	c.forget()
	if h := c.health(); h != nil {
		t.Errorf("after a restart: %+v, want nothing until cloudflared reports again", h)
	}
}

func TestScrapeQUIC(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, cloudflaredMetrics) }))
	defer srv.Close()
	if q := scrapeQUIC(context.Background(), srv.URL+"/metrics", time.Second); !q.ok || q.rttMs != 30 || q.lost != 5 || q.haConns != 2 {
		t.Errorf("scrape: %+v", q)
	}
	if q := scrapeQUIC(context.Background(), "http://127.0.0.1:1/metrics", time.Second); q.ok {
		t.Errorf("an endpoint that is down reads as ok: %+v", q)
	}
}

func TestTunnelEnv(t *testing.T) {
	def := tunnelEnv(&Config{})
	if !slices.Equal(def, []string{"TUNNEL_TRANSPORT_PROTOCOL=auto", "TUNNEL_EDGE_IP_VERSION=4", "TUNNEL_LOGLEVEL=info"}) {
		t.Errorf("defaults: %v", def)
	}
	c := &Config{Protocol: "http2", EdgeIPVersion: "6", Region: "us", LogLevel: "debug"}
	if got := tunnelEnv(c); !slices.Contains(got, "TUNNEL_TRANSPORT_PROTOCOL=http2") || !slices.Contains(got, "TUNNEL_REGION=us") {
		t.Errorf("set: %v", got)
	}
	if f := tunnelFlags(c); f != "--protocol http2 --edge-ip-version 6 --region us" {
		t.Errorf("flags: %q", f)
	}
}
