package gemini_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/plugins/ai/gemini"
	"github.com/lu2000luk/kild/plugins/ai/internal/aitest"
)

// Priority inference is asked for, a request Google moved to standard is not
// billed as fast, and a model without it is asked again.
func TestFastTier(t *testing.T) {
	var tiers []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		tiers = append(tiers, body["serviceTier"])
		if len(tiers) == 3 {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":{"code":400,"message":"Priority is not supported for this model.","status":"INVALID_ARGUMENT"}}`))
			return
		}
		served := "standard"
		if len(tiers) == 1 {
			served = "priority"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		aitest.SSE(w, "", `{"serviceTier":"`+served+`","candidates":[{"content":{"role":"model","parts":[{"text":"Yes."}]},"finishReason":"STOP"}]}`)
	}))
	defer srv.Close()
	c, _ := aitest.Start(t, gemini.New, map[string]any{"apiKey": "test-key", "baseUrl": srv.URL + "/v1beta", "maxRetries": 0, "listModels": false})
	for i, want := range []bool{true, false, false} {
		turn, err := aitest.Stream(c, &aiv1.StreamRequest{Messages: []*aiv1.Message{aitest.User("hi")}, Fast: true})
		if err != nil {
			t.Fatal(err)
		}
		if turn.Done.Fast != want {
			t.Errorf("request %d: fast %v, want %v", i+1, turn.Done.Fast, want)
		}
	}
	if got, _ := json.Marshal(tiers); string(got) != `["priority","priority","priority",null]` {
		t.Errorf("sent %s", got)
	}
}
