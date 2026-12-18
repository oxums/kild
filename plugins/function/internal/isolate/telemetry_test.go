package isolate

import (
	"strings"
	"testing"
)

func TestUntag(t *testing.T) {
	const tr, sp = "4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7"
	tg, text := untag("\x1e" + `{"l":"warn","t":"` + tr + `","s":"` + sp + `","a":{"k":"v"}}` + "\x1f charged")
	if tg.Level != "warn" || tg.Trace != tr || tg.Span != sp || tg.Attrs["k"] != "v" || text != "charged" {
		t.Errorf("tag %+v text %q", tg, text)
	}
	if tg, text := untag("\x1e" + `{"l":"loud","t":"xyz","s":""}` + "\x1f x"); tg.Level != "" || tg.Trace != "" || text != "x" {
		t.Errorf("unknown level and a bad trace id must be dropped: %+v", tg)
	}
	for _, plain := range []string{"plain line", "\x1enot json\x1f x", "\x1e{\"l\":\"info\"} no end"} {
		if tg, text := untag(plain); tg.Level != "" || text != plain {
			t.Errorf("%q came back as %+v %q", plain, tg, text)
		}
	}
	r := newRing(4)
	r.add("info", "\x1e"+`{"l":"error","t":"`+tr+`","s":"`+sp+`"}`+"\x1f boom", "fn")
	if l := r.since(0, 1); len(l) != 1 || l[0].Level != "error" || l[0].TraceId != tr || l[0].Text != "boom" {
		t.Errorf("ring line %+v", l)
	}
}

func TestSignalsAndBundle(t *testing.T) {
	if s := SignalsOf(map[string]string{"KILD_TELEMETRY": `{"traces":true,"logs":true,"sample":0.5}`}); !s.Traces || !s.Logs || s.Metrics || s.Sample != 0.5 {
		t.Errorf("signals %+v", s)
	}
	if s := SignalsOf(nil); s != (Signals{}) {
		t.Errorf("unset: %+v", s)
	}
	if a, b := OTLPAddress("http://127.0.0.1:4318"), OTLPAddress("https://otel.example.com:443"); a != "127.0.0.1:4318" || b != "" {
		t.Errorf("addresses %q %q", a, b)
	}
	b, err := Build(files("index.ts", `/// <reference path="./.kild/kild.d.ts" />
export default { fetch(): Response { kild.log.info("hi"); return new Response(kild.traceId ?? "") } };`,
		"README.md", "# Not code {{", ".kild/kild.d.ts", "declare const kild: any;"), "index.ts", nil)
	if err != nil {
		t.Fatal(err)
	}
	code := string(b.Code)
	for _, want := range []string{"globalThis.kild", "traceparent", `"KILD_TELEMETRY"`} {
		if !strings.Contains(code, want) {
			t.Errorf("bundle lacks %s", want)
		}
	}
	if strings.Contains(code, "Not code") {
		t.Error("README.md was bundled")
	}
}
