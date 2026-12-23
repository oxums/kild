package docker

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// TestOneHelperForConnectionsAtOnce: connections that open together share one
// helper container. Each used to look, find none and make one, and Docker
// refused the second name (409).
func TestOneHelperForConnectionsAtOnce(t *testing.T) {
	var mu sync.Mutex
	var labels map[string]string // nil: no such container
	running, made := false, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/images/"):
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/containers/create":
			time.Sleep(50 * time.Millisecond) // time for the others to look
			var body struct{ Labels map[string]string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			defer mu.Unlock()
			if labels != nil {
				http.Error(w, `{"message":"Conflict"}`, http.StatusConflict)
				return
			}
			labels, made = body.Labels, made+1
			w.WriteHeader(http.StatusCreated)
		case strings.HasSuffix(r.URL.Path, "/start"):
			mu.Lock()
			defer mu.Unlock()
			running = true
		case r.Method == http.MethodDelete:
			mu.Lock()
			defer mu.Unlock()
			labels, running = nil, false
		default:
			mu.Lock()
			defer mu.Unlock()
			if labels == nil {
				http.Error(w, `{"message":"no such container"}`, http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"State": map[string]any{"Running": running}, "Config": map[string]any{"Labels": labels}})
		}
	}))
	defer srv.Close()
	b := newBackend(&sdk.Env{InstanceID: "helpers", Logger: slog.New(slog.DiscardHandler)})
	defer b.close()
	if _, err := b.cfg.Set(json.RawMessage(`{"portForwardImage":"busybox:1.37"}`)); err != nil {
		t.Fatal(err)
	}
	b.cl = &client{endpoint: srv.URL, base: srv.URL, http: srv.Client(), stream: srv.Client()}

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if name, err := b.ensureHelper(context.Background(), "kild-db", "then"); err != nil || name != "kild-db-portfwd" {
				t.Errorf("%q, %v", name, err)
			}
		})
	}
	wg.Wait()
	if made != 1 {
		t.Errorf("%d helpers were made", made)
	}
	// The workload restarted since: its helper is replaced, once.
	if _, err := b.ensureHelper(context.Background(), "kild-db", "later"); err != nil || made != 2 {
		t.Errorf("after a restart: %v, %d made", err, made)
	}
}

// A daemon that fails is no empty list: Kild would take every workload for gone,
// and delete the backend with them on it.
func TestListSaysWhenItCannot(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"shutting down"}`, http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	b := newBackend(&sdk.Env{InstanceID: "list", Logger: slog.New(slog.DiscardHandler)})
	defer b.close()
	b.cl = &client{endpoint: srv.URL, base: srv.URL, http: srv.Client(), stream: srv.Client()}
	if res, err := b.List(t.Context(), connect.NewRequest(&containerv1.ListRequest{})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("%v, %v", res, err)
	}
}
