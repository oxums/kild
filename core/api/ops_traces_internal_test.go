package api

import "testing"

func TestTraceOf(t *testing.T) {
	for _, c := range []struct{ text, trace, span string }{
		{`{"level":"info","msg":"ok","trace_id":"4BF92F3577B34DA6A3CE929D0E0E4736","span_id":"00F067AA0BA902B7"}`, "4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7"},
		{`{"traceId": "4bf92f3577b34da6a3ce929d0e0e4736"}`, "4bf92f3577b34da6a3ce929d0e0e4736", ""},
		{`{"trace_id":"short"}`, "", ""},
		{`plain line mentioning trace_id 4bf92f3577b34da6a3ce929d0e0e4736`, "", ""},
		{`{"span_id":"00f067aa0ba902b7"}`, "", ""}, // a span id alone links nowhere
	} {
		if tr, sp := traceOf(c.text); tr != c.trace || sp != c.span {
			t.Errorf("traceOf(%s) = %q %q, want %q %q", c.text, tr, sp, c.trace, c.span)
		}
	}
}
