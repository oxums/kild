package main

import "testing"

func TestWaterfall(t *testing.T) {
	spans := []cliSpan{
		{SpanID: "c", ParentSpanID: "a", StartUs: 30},
		{SpanID: "a", StartUs: 0},
		{SpanID: "b", ParentSpanID: "a", StartUs: 10},
		{SpanID: "d", ParentSpanID: "b", StartUs: 12},
		{SpanID: "o", ParentSpanID: "missing", StartUs: 5}, // orphan: its parent was not sent
	}
	got, depth := waterfall(spans)
	order := ""
	for i, s := range got {
		order += s.SpanID + string(rune('0'+depth[i]))
	}
	if order != "a0b1d2c1o0" {
		t.Fatalf("waterfall order %s", order)
	}
}
