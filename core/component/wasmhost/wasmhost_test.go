package wasmhost_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/component/nativeshim"
	"github.com/lu2000luk/kild/core/component/wasmhost"
	"github.com/lu2000luk/kild/core/component/wasmhost/wasmtest"
	egressv1 "github.com/lu2000luk/kild/gen/kild/egress/v1"
)

func TestMain(m *testing.M) {
	wasmtest.Main()
	os.Exit(m.Run())
}

const ensure = "/kild.egress.v1.EgressService/Ensure"

func settings() wasmhost.Settings {
	return wasmhost.Settings{File: "hello.wasm", Instance: "cmp_1", LogLevel: "info", MemoryBytes: 32 << 20, RunnerMemoryBytes: 1 << 30, CompileThreads: 2,
		StartTimeoutMs: 60_000, CallTimeoutMs: 300, MaxMessageBytes: 100_000, LogLines: 100, LogLineBytes: 1000, TableElements: 10_000, Instances: 100,
		Requests: 4, ConnectTimeoutMs: 1000, Node: wasmhost.Node{Deny: []string{}, Allow: []string{}, Host: []string{}}, Sandbox: "best-effort"}
}

type lines struct {
	mu  sync.Mutex
	all []string
}

func (l *lines) add(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all = append(l.all, s)
}

func (l *lines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.all, "\n")
}

func start(t *testing.T, how string, set func(*wasmhost.Settings)) (*wasmhost.Child, *lines, error) {
	t.Helper()
	s, log := settings(), &lines{}
	if set != nil {
		set(&s)
	}
	c, err := wasmhost.Start(context.Background(), wasmhost.Options{Binary: os.Args[0], Env: wasmtest.Env(how), Settings: s, Log: log.add, Grace: 300 * time.Millisecond})
	if c != nil {
		t.Cleanup(c.Kill)
	}
	return c, log, err
}

func call(c *wasmhost.Child, project string) (string, error) {
	req, _ := proto.Marshal(&egressv1.EnsureRequest{ProjectId: project})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	b, err := c.Call(ctx, ensure, req)
	res := &egressv1.EnsureResponse{}
	_ = proto.Unmarshal(b, res)
	return res.PublicAddress, err
}

func ended(t *testing.T, c *wasmhost.Child) error {
	t.Helper()
	select {
	case <-c.Done():
		return c.Err()
	case <-time.After(20 * time.Second):
		t.Fatal("the process did not end")
		return nil
	}
}

func TestWasmHostCalls(t *testing.T) {
	c, log, err := start(t, "", func(s *wasmhost.Settings) { s.Internet, s.CallTimeoutMs = []string{}, 5000 })
	if err != nil {
		t.Fatal(err)
	}
	var all sync.WaitGroup
	for _, p := range []string{"a", "b", "slow", "c", "d"} { // at once: they take turns
		all.Go(func() {
			if got, err := call(c, p); got != p || err != nil {
				t.Errorf("%s: %q %v", p, got, err)
			}
		})
	}
	all.Wait()
	if _, err := c.Call(context.Background(), "/x.Y/Nothing", nil); connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Errorf("an error keeps its code: %v", err)
	}
	if _, err := c.Call(context.Background(), ensure, make([]byte, 100_001)); connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "component.wasm.max_message") {
		t.Errorf("a request over the limit: %v", err)
	}
	// Healthy, also while a call is under way and the one that asks has little time.
	if _, err := c.Call(context.Background(), nativeshim.HealthMethod, nil); err != nil {
		t.Error(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _, _ = call(c, "slow") }()
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.Call(ctx, nativeshim.HealthMethod, nil); err != nil {
		t.Errorf("a component that works is healthy: %v", err)
	}
	if _, err := c.Call(ctx, ensure, nil); connect.CodeOf(err) != connect.CodeDeadlineExceeded || !strings.Contains(err.Error(), "one at a time") {
		t.Errorf("a call that waits for another: %v", err)
	}
	<-done
	c.Close()
	if err := ended(t, c); err != nil {
		t.Errorf("Kild stopped it, and it says %v", err)
	}
	if _, err := call(c, "late"); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("a call after the end: %v", err)
	}
	if !strings.Contains(log.String(), `\"internet\":[]`) || strings.Contains(log.String(), "null") {
		t.Errorf("any public host is an empty list, never null: %s", log)
	}
}

// Whatever the process does, the call gets an error in bounded time, and the reason names what happened.
func TestWasmHostHostileChild(t *testing.T) {
	for _, x := range []struct {
		project, says string
		code          connect.Code
	}{
		{"loop", "component.wasm.call_timeout", connect.CodeDeadlineExceeded},
		{"memory", "component.wasm.memory", connect.CodeResourceExhausted},
		{"silent", "component.wasm.call_timeout", connect.CodeUnavailable},
		{"die", "Segmentation fault", connect.CodeUnavailable},
		{"huge", "a message of 4294967295 bytes", connect.CodeUnavailable},
		{"short", "a message of 1 bytes", connect.CodeUnavailable},
		{"stranger", "which it was not asked", connect.CodeUnavailable},
		{"noise", "broken out of its sandbox", connect.CodeUnavailable},
		{"closed", "f-wasm ended", connect.CodeUnavailable},
	} {
		t.Run(x.project, func(t *testing.T) {
			t.Parallel()
			c, _, err := start(t, "", func(s *wasmhost.Settings) {
				if x.project == "closed" { // it gets two seconds to end by itself
					s.CallTimeoutMs = 15_000
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := call(c, x.project); connect.CodeOf(err) != x.code || !strings.Contains(err.Error(), x.says) {
				t.Errorf("the call says %v", err)
			}
			if err := ended(t, c); err == nil || !strings.Contains(err.Error(), x.says) {
				t.Errorf("the component ended with %v", err)
			}
		})
	}
}

func TestWasmHostStart(t *testing.T) {
	for how, says := range map[string]string{
		"refuse": "its package does not declare that",
		"mute":   "component.wasm.start_timeout",
		"exit":   "memory allocation of 64 bytes failed",
	} {
		_, _, err := start(t, how, func(s *wasmhost.Settings) {
			if how == "mute" {
				s.StartTimeoutMs = 300
			}
		})
		if err == nil || !strings.Contains(err.Error(), says) || wasmhost.Refused(err) != (how == "refuse") {
			t.Errorf("%s: %v (refused %v)", how, err, wasmhost.Refused(err))
		}
	}
	if c, _, err := start(t, "early", nil); err == nil {
		if err := ended(t, c); err == nil || !strings.Contains(err.Error(), "broken out") {
			t.Errorf("ready twice: %v", err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := wasmhost.Start(ctx, wasmhost.Options{Binary: os.Args[0], Env: wasmtest.Env("mute"), Settings: settings(), Log: func(string) {}}); err == nil {
		t.Error("it waits longer than its caller")
	}
	if _, err := wasmhost.Start(context.Background(), wasmhost.Options{Binary: filepath.Join(t.TempDir(), "f-wasm"), Settings: settings()}); err == nil || !strings.Contains(err.Error(), "did not start") {
		t.Errorf("no program: %v", err)
	}
}

// The settings and the frames are those of the program itself. KILD_F_WASM names it; the component is one of its own tests'.
func TestWasmComponentRealRunner(t *testing.T) {
	bin := os.Getenv("KILD_F_WASM")
	if bin == "" {
		t.Skip("KILD_F_WASM names no f-wasm: just test-wasm-component builds one")
	}
	_, here, _, _ := runtime.Caller(0)
	s, log := settings(), &lines{}
	s.File = filepath.Join(filepath.Dir(here), "../../../tools/f-wasm/tests/guests/component.wasm")
	c, err := wasmhost.Start(context.Background(), wasmhost.Options{Binary: bin, Env: []string{"SystemRoot=" + os.Getenv("SystemRoot")}, Settings: s, Log: log.add})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Kill()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if b, err := c.Call(ctx, "/test/Echo", []byte("hello")); string(b) != "hello" || err != nil {
		t.Fatalf("%q %v", b, err)
	}
	if _, err := c.Call(ctx, "/test/Loop", nil); connect.CodeOf(err) != connect.CodeDeadlineExceeded || !strings.Contains(err.Error(), "component.wasm.call_timeout") {
		t.Errorf("a loop: %v", err)
	}
	if err := ended(t, c); err == nil || !strings.Contains(err.Error(), "component.wasm.call_timeout") {
		t.Errorf("ended with %v", err)
	}
	for _, l := range strings.Split(log.String(), "\n") {
		if !json.Valid([]byte(l)) {
			t.Errorf("the log has %q", l)
		}
	}
}
