package api

import (
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/functions"
)

func TestFnRates(t *testing.T) {
	var r fnRates
	t0 := time.Unix(100, 0)
	if inv, req := r.at("f", functions.Count{Total: 10, HTTP: 4}, t0, 5*time.Second); inv != 0 || req != 0 {
		t.Fatalf("first sample %v %v", inv, req)
	}
	if inv, req := r.at("f", functions.Count{Total: 16, HTTP: 8}, t0.Add(2*time.Second), 5*time.Second); inv != 3 || req != 2 {
		t.Fatalf("rates %v %v", inv, req)
	}
	if inv, _ := r.at("f", functions.Count{Total: 30, HTTP: 8}, t0.Add(20*time.Second), 5*time.Second); inv != 0 {
		t.Fatalf("after a gap nobody watched: %v", inv)
	}
	if inv, _ := r.at("f", functions.Count{Total: 1}, t0.Add(21*time.Second), 5*time.Second); inv != 0 {
		t.Fatalf("after a restart: %v", inv)
	}
}
