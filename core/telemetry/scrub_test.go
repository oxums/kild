package telemetry

import (
	"testing"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

func TestScrubQuery(t *testing.T) {
	for in, want := range map[string]string{
		"play=1&round=11":                    "play=1&round=11",
		"q=a%20b&Token=abc&x":                "q=a%20b&Token=REDACTED&x",
		"api%5Fkey=zzz&sig=1&page=2&secret=": "api%5Fkey=REDACTED&sig=REDACTED&page=2&secret=REDACTED",
	} {
		if got := ScrubQuery(in); got != want {
			t.Errorf("ScrubQuery(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAccessLineQuery(t *testing.T) {
	l := accessLine(&ingressv1.AccessLogEntry{Method: "GET", Host: "a.example.com", Path: "/s?page=2&token=abc", Status: 200}, "nginx")
	if l.Attrs["path"] != "/s" || l.Attrs["query"] != "page=2&token=REDACTED" || l.Attrs["ingress"] != "nginx" {
		t.Errorf("attrs = %v", l.Attrs)
	}
	if l.Text != "GET a.example.com/s?page=2&token=REDACTED 200 0ms 0 B" {
		t.Errorf("text = %q", l.Text)
	}
	if l = accessLine(&ingressv1.AccessLogEntry{Path: "/"}, ""); l.Attrs["query"] != "" || l.Attrs["path"] != "/" {
		t.Errorf("no query: attrs = %v", l.Attrs)
	}
	if _, ok := l.Attrs["query"]; ok {
		t.Error("empty query stored")
	}
}
