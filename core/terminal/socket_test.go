package terminal

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/lu2000luk/kild/core/config"
)

// A session that ends while the socket is between reads (here: before it
// first waits) still sends exit. finish swaps in a fresh notify channel, so
// waiting on notify alone never woke up.
func TestExitAfterFinishBetweenReads(t *testing.T) {
	m := NewManager(Options{Config: config.NewResolver(config.NewMemStore(), nil)})
	defer m.Close()
	s := &Session{ID: "ses", m: m, cancel: func() {}, notify: make(chan struct{}), done: make(chan struct{})}
	s.finish("closed", 0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.Serve(w, r, nil, SocketParams{}, nil, func(context.Context) (*Session, error) { return s, nil })
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()
	for {
		_, b, err := conn.Read(ctx)
		if err != nil {
			t.Fatal("no exit message:", err)
		}
		if strings.Contains(string(b), `"exit"`) {
			return
		}
	}
}
