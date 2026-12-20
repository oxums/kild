package redis_test

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/alicebob/miniredis/v2"

	"github.com/lu2000luk/kild/core/component"
	queuev1 "github.com/lu2000luk/kild/gen/kild/queue/v1"
	qredis "github.com/lu2000luk/kild/plugins/queue/redis"
	"github.com/lu2000luk/kild/test/conformance"
)

func TestConformance(t *testing.T) {
	mr := miniredis.RunT(t)
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "queue", Definition: component.Definition{ID: qredis.ID, Mode: component.ModeInProc, Factory: qredis.New},
		Config: json.RawMessage(`{"url":"redis://` + mr.Addr() + `/0","pollMs":20}`)})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

// TestRedisDown pins edge case 19: an unreachable server is CodeUnavailable
// with the address and the command that checks it.
func TestRedisDown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // nothing listens there now
	s := &qredis.Store{}
	if err := s.Configure(qredis.Config{URL: "redis://" + addr + "/0", TimeoutMs: 300}); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.Publish(context.Background(), connect.NewRequest(&queuev1.PublishRequest{Queue: "p/q", Messages: []*queuev1.OutMessage{{Body: []byte("x")}}}))
	if connect.CodeOf(err) != connect.CodeUnavailable || !strings.Contains(err.Error(), addr) || !strings.Contains(err.Error(), "redis-cli") {
		t.Fatalf("Publish with Redis down: %v", err)
	}
}

// TestOrderingKeyRefused: q/redis keeps no ordering keys, so a message with one is refused, not silently unordered.
func TestOrderingKeyRefused(t *testing.T) {
	mr := miniredis.RunT(t)
	s := &qredis.Store{}
	if err := s.Configure(qredis.Config{URL: "redis://" + mr.Addr() + "/0"}); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if _, err := s.Ensure(ctx, connect.NewRequest(&queuev1.EnsureRequest{Queue: "p/q"})); err != nil {
		t.Fatal(err)
	}
	_, err := s.Publish(ctx, connect.NewRequest(&queuev1.PublishRequest{Queue: "p/q", Messages: []*queuev1.OutMessage{{Body: []byte("x"), Group: "g"}}}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "q/builtin") {
		t.Fatalf("Publish with an ordering key: %v", err)
	}
}
