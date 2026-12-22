package static

import (
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// serveOn runs a static.Server on ln, as a kild static-serve process would,
// and closes stopped when an authorised stop request ends it.
func serveOn(t *testing.T, ln net.Listener, st *Store, h Health) (stopped chan struct{}) {
	t.Helper()
	sv := NewServer(st, h.Manifests, discardLog())
	sv.Health = h
	tok, err := st.ReadToken()
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: sv, ReadHeaderTimeout: 5 * time.Second}
	stopped = make(chan struct{})
	sv.Token, sv.Stop = tok, func() { _ = srv.Close(); close(stopped) }
	go func() { _ = srv.Serve(ln) }() // ends when closed
	t.Cleanup(func() { _ = srv.Close() })
	return stopped
}

// getSite asks addr for a page of env1/web over TCP.
func getSite(t *testing.T, addr string) (int, string) {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/", nil)
	req.Header.Set(SiteHeader, "env1/web")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func TestServeSurvivesCoreRestart(t *testing.T) {
	st := newStore(t)
	fsH, mH := build(t, st, map[string]string{"/index.html": "still here"}, Site{}, FileSetOptions{})
	goLive(t, st, "env1", "web", "d1", fsH, mH)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr, root := ln.Addr().String(), st.Root
	const n = 16
	health := func(v string, pid int) Health {
		return Health{Service: "kild-static-serve", Version: v, Root: root, Addr: addr, Manifests: n, PID: pid}
	}
	oldStopped := serveOn(t, ln, st, health("v1", 111)) // left running by the core before its restart

	var starts [][]string
	sup := &Supervisor{Store: st, Version: "v1", Log: discardLog(), Addr: func() string { return addr }, Manifests: func() int { return n },
		Start: func(args []string) (int, <-chan error, error) {
			starts = append(starts, args)
			ln2, err := net.Listen("tcp", addr)
			if err != nil {
				return 0, nil, err
			}
			serveOn(t, ln2, st, health("v2", 222))
			return 222, make(chan error), nil
		}}

	// The restarted core of the same version adopts the running process.
	if err := sup.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s := sup.Status(); len(starts) != 0 || !s.Running || s.PID != 111 || s.Version != "v1" {
		t.Fatalf("adopt: %d starts, status %+v", len(starts), s)
	}
	if code, body := getSite(t, addr); code != 200 || body != "still here" {
		t.Fatalf("site through the adopted process: %d %q", code, body)
	}

	// An upgraded core replaces the old process, once.
	sup.Version = "v2"
	if err := sup.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-oldStopped: // closed a moment after its listener, which is what Ensure waits for
	case <-time.After(5 * time.Second):
		t.Fatal("the old process was not stopped")
	}
	if len(starts) != 1 {
		t.Fatalf("%d starts, want 1", len(starts))
	}
	args := strings.Join(starts[0], " ")
	for _, want := range []string{"static-serve", "--root " + root, "--addr " + addr, "--manifests " + strconv.Itoa(n)} {
		if !strings.Contains(args, want) {
			t.Errorf("start args %q lack %q", args, want)
		}
	}
	if s := sup.Status(); !s.Running || s.PID != 222 || s.Version != "v2" {
		t.Fatalf("after replace: %+v", s)
	}
	if code, body := getSite(t, addr); code != 200 || body != "still here" {
		t.Fatalf("site through the new process: %d %q", code, body)
	}
	if err := sup.Ensure(t.Context()); err != nil || len(starts) != 1 {
		t.Fatalf("a second check started another process: %v, %d starts", err, len(starts))
	}

	// Another program on the address: a clear reason, nothing started.
	other, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	osrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hello") }), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = osrv.Serve(other) }()
	t.Cleanup(func() { _ = osrv.Close() })
	sup2 := &Supervisor{Store: st, Version: "v2", Log: discardLog(), Addr: func() string { return other.Addr().String() }, Manifests: func() int { return n },
		Start: func([]string) (int, <-chan error, error) { t.Fatal("started over another program"); return 0, nil, nil }}
	if err := sup2.Ensure(t.Context()); err == nil || !strings.Contains(err.Error(), "static.serve.addr") || sup2.Status().Running {
		t.Fatalf("another program: %v %+v", err, sup2.Status())
	}
}
