package agent

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
)

// The server asks for limits, and it is not trusted with root's processes.
func TestLimitBuildRefuses(t *testing.T) {
	s := &service{a: &Agent{cfg: config.NewResolver(nil, nil)}}
	uid := os.Getuid() + 1 // not root in any case
	ask := func(pid int) error {
		_, err := s.LimitBuild(context.WithValue(t.Context(), peerKey{}, uid), connect.NewRequest(&agentv1.LimitBuildRequest{Id: "dep_1.lim_1", Pid: uint32(pid), MemoryBytes: 1 << 30}))
		return err
	}
	if _, err := s.LimitBuild(t.Context(), connect.NewRequest(&agentv1.LimitBuildRequest{Id: "a.b", Pid: 42})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("nobody knows whose request it is: %v", err)
	}
	if err := ask(1); connect.CodeOf(err) != connect.CodeFailedPrecondition || err.Error() == "" {
		t.Errorf("a process of root: %v", err)
	}
	if err := ask(os.Getpid()); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("a process of another user: %v", err)
	}
}

// The user at the other end comes from the kernel.
func TestPeerUser(t *testing.T) {
	ln, err := net.Listen("unix", filepath.Join(t.TempDir(), "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	c, err := net.Dial("unix", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	in, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	if uid, ok := withPeer(t.Context(), in).Value(peerKey{}).(int); !ok || uid != os.Getuid() {
		t.Errorf("%d %t", uid, ok)
	}
}
