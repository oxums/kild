package direct

import (
	"net/netip"
	"slices"
	"testing"
)

func TestPolicy(t *testing.T) {
	p, err := NewPolicy(true, []netip.Prefix{netip.MustParsePrefix("172.20.1.5/20")}, []string{"8.8.8.0/24"}, []string{"10.1.0.0/16"})
	if err != nil {
		t.Fatal(err)
	}
	v4, v6 := Split(p.Deny, false), Split(p.Deny, true)
	for _, want := range []string{"169.254.0.0/16", "168.63.129.16/32", "172.20.0.0/20", "8.8.8.0/24"} {
		if !slices.Contains(v4, want) {
			t.Errorf("deny v4 lacks %s: %v", want, v4)
		}
	}
	if !slices.Contains(v6, "fd00:ec2::254/128") || slices.Contains(v6, "10.0.0.0/8") {
		t.Errorf("deny v6 wrong: %v", v6)
	}
	if a := Split(p.Allow, false); len(a) != 1 || a[0] != "10.1.0.0/16" {
		t.Errorf("allow: %v", a)
	}
	if _, err := NewPolicy(true, nil, []string{"nope"}, nil); err == nil {
		t.Error("a bad range should fail")
	}
}
