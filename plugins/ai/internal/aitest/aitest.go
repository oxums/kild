// Package aitest starts a provider in-process for its tests and reads its
// streams. Test helpers only.
package aitest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/gen/kild/ai/v1/aiv1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// Start builds the component, configures it with cfg and serves its ai service.
func Start(t *testing.T, f sdk.Factory, cfg map[string]any) (aiv1connect.AIServiceClient, *sdk.Plugin) {
	t.Helper()
	p, err := f(&sdk.Env{})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(cfg)
	if err := p.Configure(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	p.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return aiv1connect.NewAIServiceClient(srv.Client(), srv.URL), p
}

// Caps asks GetCapabilities.
func Caps(t *testing.T, c aiv1connect.AIServiceClient, refresh bool, key string) *aiv1.Capabilities {
	t.Helper()
	res, err := c.GetCapabilities(context.Background(), connect.NewRequest(&aiv1.GetCapabilitiesRequest{Refresh: refresh, ApiKey: key}))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg.Capabilities
}

// Turn is one streamed turn.
type Turn struct {
	Text  string
	Tools []*aiv1.Block
	// Server are the server tool events (web searches), in order.
	Server []*aiv1.Block
	Done   *aiv1.Done
}

// Stream runs one turn; the error is the stream's.
func Stream(c aiv1connect.AIServiceClient, req *aiv1.StreamRequest) (*Turn, error) {
	st, err := c.Stream(context.Background(), connect.NewRequest(req))
	if err != nil {
		return nil, err
	}
	defer func() { _ = st.Close() }()
	var out Turn
	var text strings.Builder
	for st.Receive() {
		switch ev := st.Msg().Event.(type) {
		case *aiv1.StreamResponse_Text:
			text.WriteString(ev.Text.Text)
		case *aiv1.StreamResponse_ToolUse:
			out.Tools = append(out.Tools, ev.ToolUse)
		case *aiv1.StreamResponse_ServerTool:
			out.Server = append(out.Server, ev.ServerTool)
		case *aiv1.StreamResponse_Done:
			out.Done = ev.Done
		}
	}
	out.Text = text.String()
	return &out, st.Err()
}

// User is a user message.
func User(text string) *aiv1.Message {
	return &aiv1.Message{Role: "user", Content: []*aiv1.Block{{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: text}}}
}

// SSE writes one server-sent event ("" event: data only).
func SSE(w http.ResponseWriter, event, data string) {
	if event != "" {
		_, _ = w.Write([]byte("event: " + event + "\n"))
	}
	_, _ = w.Write([]byte("data: " + data + "\n\n"))
}
