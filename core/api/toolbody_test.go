package api

import (
	"encoding/json"
	"testing"

	"github.com/danielgtaylor/huma/v2"
)

func TestToolBodyForgives(t *testing.T) {
	op := &opTool{body: true, params: []*huma.Param{{Name: "id", In: "path"}}}
	for name, c := range map[string]struct{ args, want string }{
		"object":         {`{"id":"x","body":{"templateId":"postgres"}}`, `{"templateId":"postgres"}`},
		"string of JSON": {`{"body":"{\"templateId\":\"postgres\"}"}`, `{"templateId":"postgres"}`},
		"flattened":      {`{"id":"x","templateId":"postgres"}`, `{"templateId":"postgres"}`},
		"none":           {`{"id":"x"}`, ``},
	} {
		var in map[string]json.RawMessage
		_ = json.Unmarshal([]byte(c.args), &in)
		if got := string(toolBody(op, in)); got != c.want {
			t.Errorf("%s: body %s, want %s", name, got, c.want)
		}
	}
}
