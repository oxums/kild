package openai_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/plugins/ai/internal/aitest"
	"github.com/lu2000luk/kild/plugins/ai/openai"
)

// Both wires ask for the tier only when told to, say which tier answered, and
// a server that does not know the field still answers.
func TestFastTier(t *testing.T) {
	for _, api := range []string{"responses", "chat-completions"} {
		for name, tc := range map[string]struct {
			ask, refuse bool
			served      string
			want        []any // the service_tier of each request
			fast        bool
		}{
			"not asked":  {false, false, "default", []any{nil}, false},
			"fast":       {true, false, "priority", []any{"priority"}, true},
			"downgraded": {true, false, "default", []any{"priority"}, false},
			"refused":    {true, true, "", []any{"priority", nil}, false},
		} {
			t.Run(api+" "+name, func(t *testing.T) {
				var tiers []any
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var body map[string]any
					_ = json.NewDecoder(r.Body).Decode(&body)
					tiers = append(tiers, body["service_tier"])
					if tc.refuse && body["service_tier"] != nil {
						w.WriteHeader(400)
						_, _ = w.Write([]byte(`{"error":{"message":"Unknown parameter: 'service_tier'."}}`))
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					if api == "responses" {
						aitest.SSE(w, "response.completed", `{"type":"response.completed","response":{"status":"completed","service_tier":"`+tc.served+`"}}`)
						return
					}
					aitest.SSE(w, "", `{"service_tier":"`+tc.served+`","choices":[{"index":0,"delta":{"content":"Yes."},"finish_reason":"stop"}]}`)
					aitest.SSE(w, "", `[DONE]`)
				}))
				defer srv.Close()
				c, _ := aitest.Start(t, openai.New, cfg(srv.URL, map[string]any{"api": api, "listModels": false, "defaultModel": "gpt-6.2-sol"}))
				turn, err := aitest.Stream(c, &aiv1.StreamRequest{Messages: []*aiv1.Message{aitest.User("hi")}, Fast: tc.ask})
				if err != nil {
					t.Fatal(err)
				}
				got, _ := json.Marshal(tiers)
				if want, _ := json.Marshal(tc.want); string(got) != string(want) || turn.Done.Fast != tc.fast {
					t.Fatalf("sent %s (want %s), fast %v (want %v)", got, want, turn.Done.Fast, tc.fast)
				}
			})
		}
	}
}
