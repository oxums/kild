package activator

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestHoldWakeReplay: concurrent requests to a sleeping target are held,
// trigger one wake, and are all replayed to the woken upstream unchanged.
func TestHoldWakeReplay(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_, _ = io.WriteString(w, r.Method+" "+r.Host+" "+r.URL.Path+" "+string(b))
	}))
	defer up.Close()
	var wakes atomic.Int32
	release := make(chan struct{})
	a := New(func(ctx context.Context, k Key) (string, error) {
		if wakes.Add(1) == 1 {
			<-release // the first wake takes a while; later calls find it awake
		}
		return strings.TrimPrefix(up.URL, "http://"), nil
	}, Options{})
	defer a.Close()
	addr, err := a.Endpoint(Key{Deployment: "dep_1", Port: 8080, Proto: "http"})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	got := make([]string, 5)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest("POST", "http://"+addr+"/x", strings.NewReader("body"))
			req.Host = "app.example.com"
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				got[i] = err.Error()
				return
			}
			b, _ := io.ReadAll(res.Body)
			_ = res.Body.Close()
			got[i] = string(b)
		}()
	}
	for a.Held("dep_1") < 1 {
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
	wg.Wait()
	for _, g := range got {
		if g != "POST app.example.com /x body" {
			t.Fatalf("replayed request got %q", g)
		}
	}
}

// TestWakeFailureAnd503: a failed wake answers 503 with Retry-After and the
// reason; a full target refuses at once.
func TestWakeFailureAnd503(t *testing.T) {
	a := New(func(ctx context.Context, k Key) (string, error) { return "", errors.New("image pull failed") },
		Options{MaxWait: func() time.Duration { return time.Second }, Label: func(Key) string { return "web" }})
	defer a.Close()
	addr, _ := a.Endpoint(Key{Deployment: "d", Port: 80, Proto: "http"})
	res, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != 503 || res.Header.Get("Retry-After") == "" || !strings.Contains(string(b), "image pull failed") || !strings.Contains(string(b), "web") {
		t.Fatalf("%d %q", res.StatusCode, b)
	}

	block := make(chan struct{})
	full := New(func(ctx context.Context, k Key) (string, error) { <-block; return "", errors.New("x") },
		Options{MaxHeld: func() int { return 1 }})
	defer full.Close()
	defer close(block)
	faddr, _ := full.Endpoint(Key{Deployment: "f", Port: 80, Proto: "http"})
	go func() { _, _ = http.Get("http://" + faddr + "/") }()
	for full.Held("f") < 1 {
		time.Sleep(5 * time.Millisecond)
	}
	res, err = http.Get("http://" + faddr + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != 503 {
		t.Fatalf("full target answered %d", res.StatusCode)
	}
}

// TestTCPWake: a TCP connection is held, then spliced to the woken upstream.
func TestTCPWake(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		_, _ = io.Copy(c, c) // echo
		_ = c.Close()
	}()
	a := New(func(ctx context.Context, k Key) (string, error) { return ln.Addr().String(), nil }, Options{})
	defer a.Close()
	addr, _ := a.Endpoint(Key{Deployment: "d", Port: 5432, Proto: "tcp"})
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_, _ = c.Write([]byte("ping"))
	_ = c.(*net.TCPConn).CloseWrite()
	b, _ := io.ReadAll(c)
	if string(b) != "ping" {
		t.Fatalf("echo %q", b)
	}
	// Retain without the key closes its listener.
	a.Retain(nil)
	time.Sleep(50 * time.Millisecond)
	if c2, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
		_ = c2.Close()
		t.Fatalf("listener still open after Retain")
	}
}
