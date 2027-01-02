package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/core/config"
	aiv1 "github.com/oxums/kild/gen/kild/ai/v1"
	"github.com/oxums/kild/gen/kild/ai/v1/aiv1connect"
	"github.com/oxums/kild/plugins/ai/openai"
)

// The assistant asks a model that runs as a service through an address that every
// program of this machine can open. So: nobody gets in without the pass of that very
// service, the service never sees the pass, it cannot send Kild on to where it cannot
// go itself, what is saved is the service and not today's address, and it is found
// again after it moved. An answer comes word by word, and ends there when it ends here.
func TestModelOfAService(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	ended, more := make(chan struct{}), make(chan struct{})
	model := func(name string) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get(serviceHeader) != "" {
				t.Error("the service got the pass")
			}
			if r.Method == http.MethodGet {
				_, _ = fmt.Fprintf(w, `{"data":[{"id":%q}]}`, name)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"one"}}]}`+"\n\n")
			_ = http.NewResponseController(w).Flush()
			select {
			case <-r.Context().Done():
				close(ended)
			case <-more:
			}
		}))
		t.Cleanup(s.Close)
		return s
	}
	first, second := model("first"), model("second")
	defer close(more)
	var inside atomic.Int32
	private := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { inside.Add(1) }))
	defer private.Close()
	leads := httptest.NewServer(http.RedirectHandler(private.URL+"/secret", http.StatusTemporaryRedirect))
	defer leads.Close()

	var at atomic.Value
	var asked atomic.Int32
	runs := func(s *httptest.Server) { at.Store(strings.TrimPrefix(s.URL, "http://")) }
	runs(first)
	links := &serviceLinks{key: []byte("test"), wait: func() time.Duration { return 5 * time.Second }, address: func(_ context.Context, env, res string, port int) (string, error) {
		if asked.Add(1); env != "env_a" || res != "res_b" || port != 8000 {
			t.Errorf("asked for %s/%s:%d", env, res, port)
		}
		return at.Load().(string), nil
	}}
	settings := config.NewResolver(config.NewMemStore(), nil)
	for _, k := range []string{"component.drain.timeout", "component.stop.timeout"} {
		if err := settings.Set(config.Ref{Scope: config.ScopeInstance}, k, 200, ""); err != nil {
			t.Fatal(err)
		}
	}
	store := component.NewMemStore()
	host := component.New(component.Options{Store: store, Config: settings, StateDir: t.TempDir()})
	host.Register(component.Definition{ID: openai.ID, Mode: component.ModeInProc, Factory: openai.New})
	host.SetGiven(links.given)
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = host.Close(context.Background()) }()

	const saved = "kild://env_a/res_b:8000/v1"
	cfg := json.RawMessage(`{"baseUrl":"` + saved + `","api":"chat-completions","defaultModel":"first","maxRetries":0}`)
	if res, err := host.TestConfig(ctx, openai.ID, "", cfg); err != nil || !res.Ok {
		t.Fatalf("the test before it is saved: %v %v", res, err)
	}
	in, err := host.Create(ctx, component.CreateRequest{Component: openai.ID, Name: "Own", Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	for s := in; s.State != component.StateServing; time.Sleep(5 * time.Millisecond) {
		if s, err = host.Get(in.ID); err != nil || ctx.Err() != nil {
			t.Fatalf("it does not start: %+v %v", s, err)
		}
	}
	recs, _ := store.ListInstances(ctx)
	if got := string(recs[0].Config); !strings.Contains(got, saved) || strings.Contains(got, "127.0.0.1") || strings.Contains(got, serviceHeader) {
		t.Fatalf("saved: %s", got)
	}
	conn, err := host.Conn(in.ID)
	if err != nil {
		t.Fatal(err)
	}
	ai := aiv1connect.NewAIServiceClient(conn.HTTPClient, conn.BaseURL)

	talk, stop := context.WithCancel(ctx)
	defer stop()
	answer, err := ai.Stream(talk, connect.NewRequest(&aiv1.StreamRequest{Messages: []*aiv1.Message{{Role: "user", Content: []*aiv1.Block{{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: "hi"}}}}}))
	if err != nil {
		t.Fatal(err)
	}
	if !answer.Receive() || answer.Msg().GetText().GetText() != "one" { // the model has not said more yet
		t.Fatalf("first word: %v %v", answer.Msg(), answer.Err())
	}
	stop()
	select {
	case <-ended:
	case <-ctx.Done():
		t.Fatal("the model goes on for nobody")
	}

	models := func() *aiv1.Capabilities {
		t.Helper()
		res, err := ai.GetCapabilities(ctx, connect.NewRequest(&aiv1.GetCapabilitiesRequest{Refresh: true}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.Capabilities
	}
	runs(second)
	if c := models(); !c.Available || !slices.ContainsFunc(c.Models, func(m *aiv1.Model) bool { return m.Id == "second" }) {
		t.Fatalf("after it moved: %v", c)
	}
	runs(leads)
	if c := models(); c.Available || inside.Load() != 0 {
		t.Fatalf("a service led Kild to another address (%d times): %v", inside.Load(), c)
	}

	before := asked.Load()
	for what, pass := range map[string]string{"no pass": "", "another service's": links.pass("env_a/res_c:8000"), "another port's": links.pass("env_a/res_b:22")} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, links.base+"/env_a/res_b:8000/v1/models", nil)
		req.Header.Set(serviceHeader, pass)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusNotFound || asked.Load() != before {
			t.Errorf("%s: %d, and the service was looked for %d times", what, res.StatusCode, asked.Load()-before)
		}
	}
}
