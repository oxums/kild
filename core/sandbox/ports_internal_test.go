package sandbox

import (
	"slices"
	"testing"
)

func TestParseListening(t *testing.T) {
	in := `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000:0BB8 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1 1 0000000000000000 100 0 0 10 0
   1: 0100007F:1538 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 2 1 0000000000000000 100 0 0 10 0
   2: 0100007F:1F90 0100007F:9C40 01 00000000:00000000 00:00000000 00000000     0        0 3 1 0000000000000000 100 0 0 10 0
  sl  local_address                         remote_address                        st
   0: 00000000000000000000000001000000:1538 00000000000000000000000000000000:0000 0A 0
   1: 00000000000000000000000001000000:22B8 00000000000000000000000000000000:0000 0A 0
   2: 00000000000000000000000000000000:22B8 00000000000000000000000000000000:0000 0A 0
   3: 0000000000000000FFFF00000100007F:0050 00000000000000000000000000000000:0000 0A 0
`
	got := parseListening(in)
	want := []ListeningPort{{Port: 80, Loopback: true}, {Port: 3000}, {Port: 5432, Loopback: true}, {Port: 8888}}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if len(parseListening("")) != 0 {
		t.Fatal("empty input")
	}
}

func TestValidHost(t *testing.T) {
	for h, ok := range map[string]bool{"3000-sandbox-01j.kild.localhost": true, "a.b": true, "-a.b": false, "a_b.c": false, "a..b": false, "": false, "A.b": false} {
		if validHost(h) != ok {
			t.Errorf("validHost(%q) = %v", h, !ok)
		}
	}
}
