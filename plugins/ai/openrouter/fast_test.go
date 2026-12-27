package openrouter_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/plugins/ai/internal/aitest"
	"github.com/lu2000luk/kild/plugins/ai/openrouter"
)

// A fast request takes the priority tier and the quickest provider; an order
// the admin set stays, and other requests are as before.
func TestFastTier(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body = nil
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		aitest.SSE(w, "", `{"service_tier":"priority","choices":[{"index":0,"delta":{"content":"Yes."},"finish_reason":"stop"}]}`)
		aitest.SSE(w, "", `[DONE]`)
	}))
	defer srv.Close()
	for _, tc := range []struct {
		conf map[string]any
		fast bool
		want string
	}{
		{nil, false, `[null,null]`},
		{nil, true, `["priority",{"sort":"throughput"}]`},
		{map[string]any{"dataCollection": "deny"}, true, `["priority",{"data_collection":"deny","sort":"throughput"}]`},
		{map[string]any{"providerSort": "price"}, true, `["priority",{"sort":"price"}]`},
		{map[string]any{"providerOrder": []string{"groq"}}, true, `["priority",{"order":["groq"]}]`},
	} {
		conf := map[string]any{"listModels": false}
		for k, v := range tc.conf {
			conf[k] = v
		}
		c, _ := aitest.Start(t, openrouter.New, cfg(srv.URL, conf))
		turn, err := aitest.Stream(c, &aiv1.StreamRequest{Messages: []*aiv1.Message{aitest.User("hi")}, Fast: tc.fast})
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := json.Marshal([]any{body["service_tier"], body["provider"]}); string(got) != tc.want || !turn.Done.Fast {
			t.Errorf("%v fast %v: sent %s, want %s", tc.conf, tc.fast, got, tc.want)
		}
	}
}
