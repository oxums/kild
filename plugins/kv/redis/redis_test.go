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
	kvv1 "github.com/lu2000luk/kild/gen/kild/kv/v1"
	kvredis "github.com/lu2000luk/kild/plugins/kv/redis"
	"github.com/lu2000luk/kild/test/conformance"
)

func TestConformance(t *testing.T) {
	mr := miniredis.RunT(t)
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "kv", Definition: component.Definition{ID: kvredis.ID, Mode: component.ModeInProc, Factory: kvredis.New},
		Config: json.RawMessage(`{"url":"redis://` + mr.Addr() + `/0","scanCount":20}`)})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

// TestRedisDown pins edge case 18: an unreachable server is CodeUnavailable
// with the address and the command that checks it.
func TestRedisDown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // nothing listens there now
	s := &kvredis.Store{}
	if err := s.Configure(kvredis.Config{URL: "redis://" + addr + "/0", TimeoutMs: 300}); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.Put(context.Background(), connect.NewRequest(&kvv1.PutRequest{Store: "p/kv", Key: "k", Value: []byte("x")}))
	if connect.CodeOf(err) != connect.CodeUnavailable || !strings.Contains(err.Error(), addr) || !strings.Contains(err.Error(), "redis-cli") {
		t.Fatalf("Put with Redis down: %v", err)
	}
}

// TestNoWatch: kv/redis declares no watch and no ordered list, and Watch says so.
func TestNoWatch(t *testing.T) {
	mr := miniredis.RunT(t)
	s := &kvredis.Store{}
	if err := s.Configure(kvredis.Config{URL: "redis://" + mr.Addr() + "/0"}); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	caps, _ := s.GetCapabilities(context.Background(), connect.NewRequest(&kvv1.GetCapabilitiesRequest{}))
	if c := caps.Msg.Capabilities; c.Watch || c.OrderedList || !c.Cas {
		t.Fatalf("capabilities %v", c)
	}
}
