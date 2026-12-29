package isolate

import (
	"net/http"
	"net/http/httptest"
	"net/url"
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
