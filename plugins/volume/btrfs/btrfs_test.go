package btrfs

import "testing"

func TestParseQgroupRfer(t *testing.T) {
	out := []byte("Qgroupid    Referenced    Exclusive   Path \n--------    ----------    ---------   ---- \n0/257            16384        16384   kild/v1/data\n")
	if n, ok := parseQgroupRfer(out); !ok || n != 16384 {
		t.Fatalf("parseQgroupRfer = %d %v, want 16384", n, ok)
	}
	if _, ok := parseQgroupRfer([]byte("Qgroupid Referenced Exclusive\n")); ok {
		t.Fatal("parsed a header-only table")
	}
}
