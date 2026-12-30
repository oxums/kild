package isolate

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

// TestCallWaitsForItsSlot: a call that says how long it waits begins within that time and has all of its own time
// then, or it never begins. For one that says nothing the wait is part of its time.
func TestCallWaitsForItsSlot(t *testing.T) {
	var ran atomic.Int32
	free := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if ran.Add(1); r.URL.Path == "/hold" {
			<-free
		}
		time.Sleep(200 * time.Millisecond)
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(u.Port())
	a := New(&Runtime{}, t.TempDir(), nil, func() *Config { return &Config{} })
	a.fns["f"] = &fn{m: &functionv1.Manifest{FunctionId: "f"}, port: port, state: "running", done: make(chan struct{}), sem: make(chan struct{}, 1), logs: newRing(10)}
	call := func(path string, timeout, wait uint32) *functionv1.InvokeResponse {
		t.Helper()
		res, err := a.Invoke(t.Context(), &functionv1.InvokeRequest{FunctionId: "f", TimeoutMs: timeout, WaitMs: wait, Request: &functionv1.HttpRequest{Path: path}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	held := make(chan *functionv1.InvokeResponse, 1)
	go func() {
		res, _ := a.Invoke(t.Context(), &functionv1.InvokeRequest{FunctionId: "f", TimeoutMs: 20_000, Request: &functionv1.HttpRequest{Path: "/hold"}})
		held <- res
	}()
	for end := time.Now().Add(10 * time.Second); ran.Load() == 0 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
	}
	if res := call("/", 20_000, 100); res.Status != http.StatusTooManyRequests || !strings.Contains(res.Error, "busy for 100ms") {
		t.Errorf("no slot within its wait: %v", res)
	}
	if res := call("/", 100, 0); res.Status != http.StatusTooManyRequests || !strings.Contains(res.Error, "busy for 100ms") {
		t.Errorf("no slot within its time: %v", res)
	}
	time.AfterFunc(700*time.Millisecond, func() { close(free) })
	if res := call("/", 600, 15_000); res.Status != http.StatusOK {
		t.Errorf("it waited longer than its own time, and that is not part of it: %v", res)
	}
	if res := <-held; res.GetStatus() != http.StatusOK {
		t.Errorf("the one that had the slot: %v", res)
	}
	if n := ran.Load(); n != 2 {
		t.Errorf("%d calls began, want the two that were answered", n)
	}
}

// TestInvokeHost: the function sees the name it was called at, not its runtime's local address.
func TestInvokeHost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(r.Host)) }))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(u.Port())
	a := New(&Runtime{}, t.TempDir(), nil, func() *Config { return &Config{} })
	a.fns["f"] = &fn{m: &functionv1.Manifest{FunctionId: "f"}, port: port, state: "running", done: make(chan struct{}), sem: make(chan struct{}, 1), logs: newRing(10)}
	res, err := a.Invoke(t.Context(), &functionv1.InvokeRequest{FunctionId: "f", TimeoutMs: 20_000, Request: &functionv1.HttpRequest{Path: "/", Headers: []*functionv1.Header{{Name: "Host", Value: "api.example.com"}}}})
	if err != nil || string(res.Body) != "api.example.com" {
		t.Errorf("called at %q (%v)", res.GetBody(), err)
	}
}

// TestReplacedProcessEndsItsCalls: a new version takes every new call at once, and the process of the old one
// ends when the calls that still ran in it have their answers.
func TestReplacedProcessEndsItsCalls(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	rt := &Runtime{Name: "test", VersionArgs: []string{"-test.run=^$"}, Prepare: func(_ *Config, _ string, port int, m *functionv1.Manifest, _ map[string]string) (Launch, error) {
		env := BaseEnv()
		env["ISOLATE_TEST_PORT"], env["ISOLATE_TEST_VERSION"] = strconv.Itoa(port), m.Version
		return Launch{Args: []string{"-test.run=^TestAsFunction$"}, Env: env}, nil
	}}
	a := New(rt, t.TempDir(), slog.New(slog.DiscardHandler), func() *Config { return &Config{Binary: self, StartTimeoutMs: 60_000} })
	t.Cleanup(a.Close)
	deploy := func(version string) *fn {
		t.Helper()
		if _, err := a.Deploy(t.Context(), &functionv1.Manifest{FunctionId: "f", Version: version, Entry: "index.js", Files: files("index.js", "export default {}")}); err != nil {
			t.Fatal(err)
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.fns["f"]
	}
	call := func(path string) string {
		res, err := a.Invoke(t.Context(), &functionv1.InvokeRequest{FunctionId: "f", TimeoutMs: 30_000, Request: &functionv1.HttpRequest{Path: path}})
		return fmt.Sprintf("%d %s%s %v", res.GetStatus(), res.GetBody(), res.GetError(), err)
	}
	old := deploy("one")
	slow := make(chan string, 1)
	go func() { slow <- call("/slow") }()
	for end := time.Now().Add(10 * time.Second); len(old.sem) == 0 && time.Now().Before(end); time.Sleep(time.Millisecond) {
	}
	now := deploy("two")
	select {
	case got := <-slow:
		t.Fatalf("the slow call ended before the new version was there: %s", got)
	default:
	}
	if got := call("/"); got != "200 two <nil>" {
		t.Errorf("a new call: %s", got)
	}
	if got := <-slow; got != "200 one <nil>" {
		t.Errorf("the call that ran in the old version: %s", got)
	}
	select {
	case <-old.done:
	case <-time.After(10 * time.Second):
		t.Error("the old process goes on without anything to do")
	}
	if _, err := os.Stat(now.dir); err != nil || !now.alive() {
		t.Errorf("the new version: %v, alive %v", err, now.alive())
	}
}

// TestAsFunction is the process of a function for the test above.
func TestAsFunction(t *testing.T) {
	port := os.Getenv("ISOLATE_TEST_PORT")
	if port == "" {
		t.Skip("this is the process that TestReplacedProcessEndsItsCalls starts")
	}
	t.Fatal(http.ListenAndServe("127.0.0.1:"+port, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { //nolint:gosec // a test
		if r.URL.Path == "/slow" {
			time.Sleep(3 * time.Second)
		}
		_, _ = fmt.Fprint(w, os.Getenv("ISOLATE_TEST_VERSION"))
	})))
}
