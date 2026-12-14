package cgroup

import "testing"

func TestPSISome(t *testing.T) {
	if got := psiSome("some avg10=2.50 avg60=1.00 avg300=0.10 total=9\nfull avg10=1.00 avg60=0 avg300=0 total=1\n"); got != 2.5 {
		t.Errorf("psiSome = %v, want 2.5", got)
	}
	if got := psiSome(""); got != 0 {
		t.Errorf("psiSome(empty) = %v", got)
	}
}
