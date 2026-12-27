package anthropic

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/plugins/ai/internal/aitest"
)

// Fast mode is asked for with speed; a model without it, and a full fast
// limit, answer at standard speed without a wait.
func TestFastMode(t *testing.T) {
	var asked [][2]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		asked = append(asked, [2]any{body["model"], body["speed"]})
		speed := "standard"
		if body["speed"] == "fast" {
			speed = "fast"
			status := map[any]int{"claude-opus-5-6": 400, "claude-fable-5-2": 429}[body["model"]]
			if status != 0 {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"no fast mode"}}`))
				return
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		aitest.SSE(w, "message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":1,"output_tokens":1,"speed":"`+speed+`"}}}`)
		aitest.SSE(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"Yes."}}`)
		aitest.SSE(w, "content_block_stop", `{"type":"content_block_stop","index":0}`)
		aitest.SSE(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`)
		aitest.SSE(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	c, _ := aitest.Start(t, New, map[string]any{"apiKey": "test-key", "baseUrl": srv.URL, "listModels": false})
	for _, tc := range []struct {
		model     string
		ask, fast bool
	}{{"claude-opus-5-5", false, false}, {"claude-opus-5-5", true, true}, {"claude-opus-5-6", true, false}, {"claude-opus-5-6", true, false}, {"claude-fable-5-2", true, false}} {
		turn, err := aitest.Stream(c, &aiv1.StreamRequest{Model: tc.model, Messages: []*aiv1.Message{aitest.User("hi")}, Fast: tc.ask})
		if err != nil {
			t.Fatal(err)
		}
		if turn.Done.Fast != tc.fast {
			t.Errorf("%s: fast %v, want %v", tc.model, turn.Done.Fast, tc.fast)
		}
	}
	want := `[["claude-opus-5-5",null],["claude-opus-5-5","fast"],["claude-opus-5-6","fast"],["claude-opus-5-6",null],["claude-opus-5-6",null],["claude-fable-5-2","fast"],["claude-fable-5-2",null]]`
	if got, _ := json.Marshal(asked); string(got) != want {
		t.Errorf("sent %s\nwant %s", got, want)
	}
}
