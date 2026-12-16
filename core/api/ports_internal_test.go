package api

import (
	"net"
	"testing"
)

// A port held by one dual-stack socket (what most programs open) is not free,
// on Windows too, where it doesn't block separate IPv4 and IPv6 binds.
func TestHostFreeSeesDualStackHolder(t *testing.T) {
	held, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	port := held.Addr().(*net.TCPAddr).Port
	if hostFree("tcp", port) {
		t.Fatalf("port %d is held, hostFree says free", port)
	}
	_ = held.Close()
	if !hostFree("tcp", port) {
		t.Fatalf("port %d was released, hostFree says taken", port)
	}
}
