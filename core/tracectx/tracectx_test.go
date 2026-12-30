package tracectx

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
)

const tr, sp = "4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7"

func TestParse(t *testing.T) {
	if a, b, ok := Parse("00-" + tr + "-" + sp + "-01"); !ok || a != tr || b != sp {
		t.Errorf("valid header: %s %s %v", a, b, ok)
	}
	for _, bad := range []string{"", "00-" + tr + "-" + sp, "ff-" + tr + "-" + sp + "-01", "00-" + strings.ToUpper(tr) + "-" + sp + "-01",
		"00-00000000000000000000000000000000-" + sp + "-01", "00-" + tr + "-0000000000000000-01", "00-" + tr + "-" + sp + "-01-x"} {
		if _, _, ok := Parse(bad); ok {
			t.Errorf("accepted %q", bad)
		}
	}
	if _, _, ok := Parse("01-" + tr + "-" + sp + "-01-future"); !ok {
		t.Error("a later version may add fields (W3C Trace Context: parse the first four)")
	}
}

func TestSampled(t *testing.T) {
	low, high := make([]byte, 16), make([]byte, 16)
	high[8] = 0xff // the last 56 bits decide: 0xff… is past any ratio below 1
	high[9] = 0xff
	if !Sampled(low, 0.01) || Sampled(high, 0.5) || !Sampled(high, 1) || Sampled(low, 0) || Sampled(low[:8], 0.5) {
		t.Error("TraceIdRatioBased over the low 56 bits")
	}
}

func TestBegin(t *testing.T) {
	h := http.Header{"Tracestate": {"a=b"}}
	s, ok := Begin("00-"+tr+"-"+sp+"-01", 1)
	s.Pass(h)
	if a, b, _ := Parse(h.Get("Traceparent")); !ok || s.Parent != sp || a != tr || b != s.SpanID || b == sp || h.Get("Tracestate") != "" {
		t.Errorf("continued: %+v, header %v", s, h)
	}
	if s, ok := Begin("nonsense", 1); !ok || len(s.TraceID) != 32 || s.Parent != "" {
		t.Errorf("started: %+v", s)
	}
}

func TestHeaders(t *testing.T) {
	got := map[string]string{}
	Headers(got, Response, http.Header{"Content-Type": {"text/html"}, "Set-Cookie": {"a=secret"}, "Vary": {"a", "b"}}, Names("Content-Type, set-cookie,vary, x-kild-token,etag"))
	if want := map[string]string{"http.response.header.content-type": "text/html", "http.response.header.vary": "a, b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
