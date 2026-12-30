package api

import (
	"testing"

	"github.com/lu2000luk/kild/core/analytics"
	"github.com/lu2000luk/kild/core/update"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

func TestTCPClientDownloads(t *testing.T) {
	c := tcpClient(&update.Source{Base: "https://dl.example.com"}, "v0.9.0+8522ce7")
	if len(c.Items) != 5 || c.Page != "" || c.Items[0].URL != "https://dl.example.com/v0.9.0/kild-tcp_0.9.0_windows_amd64.zip" || c.Items[4].URL != "https://dl.example.com/v0.9.0/kild-tcp_0.9.0_linux_arm64.tar.gz" {
		t.Errorf("%+v", c)
	}
	if c := tcpClient(&update.Source{Repo: "a/b"}, "dev"); len(c.Items) != 0 || c.Page != "https://github.com/a/b/releases" {
		t.Errorf("a development build: %+v", c)
	}
}

// A TCP connection's access line is no visit (D325).
func TestTCPLinesStayOutOfAnalytics(t *testing.T) {
	r := &telemetryv1.LogRecord{Labels: map[string]string{"stream": "http", "service": "res_a", "project": "prj_a"}, Attributes: map[string]string{"status": "101", "gate": "tcp"}}
	if _, ok := analytics.LineFromRecord(r); ok {
		t.Error("counted")
	}
	r.Attributes["gate"] = "cleared"
	if _, ok := analytics.LineFromRecord(r); !ok {
		t.Error("a request the gate let through is not counted")
	}
	r.Attributes["method"], r.Attributes["path"] = "TCP", " from a probe → 10.89.0.2:8080: i/o timeout" // what the router says about a port
	if _, ok := analytics.LineFromRecord(r); ok {
		t.Error("a message about a port is counted as a page")
	}
}
