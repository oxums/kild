package assistant

import (
	"testing"

	"github.com/lu2000luk/kild/core/ai"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

// An answer shows the model that served it; merged tool turns keep it.
func TestViewShowsModel(t *testing.T) {
	say := func(s string) *aiv1.Message {
		return &aiv1.Message{Role: "assistant", Content: []*aiv1.Block{{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: s}}}
	}
	c := &Conversation{Messages: encode([]*aiv1.Message{ai.UserText("hi"), say("a"), say("b")}), Models: map[int]string{1: "m-1", 2: "m-2"}, Took: map[int]int64{2: 1500}}
	v := ViewOf(c)
	if len(v.Items) != 2 || v.Items[1].Model != "m-2" || v.Items[1].TookMs != 1500 || v.Items[1].Text != "a\n\nb" {
		t.Fatalf("view %+v", v.Items)
	}
}

// A web search the provider ran shows as a tool row with its result, also
// across a paused turn (pause_turn continues in the next assistant message).
func TestViewShowsServerTools(t *testing.T) {
	use := &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_SERVER_TOOL_USE, Id: "srv_1", Name: "web_search", Input: []byte(`{"query":"go"}`)}
	res := &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_SERVER_TOOL_RESULT, ToolUseId: "srv_1", Name: "web_search", Text: `{"query":"go","sources":[]}`}
	use2 := &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_SERVER_TOOL_USE, Id: "srv_2", Name: "web_search", Input: []byte(`{"query":"more"}`)}
	res2 := &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_SERVER_TOOL_RESULT, ToolUseId: "srv_2", Name: "web_search", Text: `{"query":"more","sources":[]}`, IsError: true}
	text := &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: "Go is a language ([go.dev](https://go.dev))."}
	msgs := []*aiv1.Message{ai.UserText("hi"),
		{Role: "assistant", Content: []*aiv1.Block{use, res, use2}},
		{Role: "assistant", Content: []*aiv1.Block{res2, text}}}
	v := ViewOf(&Conversation{Messages: encode(msgs)})
	if len(v.Items) != 2 {
		t.Fatalf("items %+v", v.Items)
	}
	it := v.Items[1]
	if len(it.Tools) != 2 || it.Text != text.Text {
		t.Fatalf("answer %+v", it)
	}
	if tc := it.Tools[0]; tc.Name != "web_search" || string(tc.Input) != `{"query":"go"}` || tc.Result != res.Text || tc.IsError {
		t.Errorf("first search %+v", tc)
	}
	if tc := it.Tools[1]; tc.Result != res2.Text || !tc.IsError {
		t.Errorf("second search %+v", tc)
	}
	v = ViewOf(&Conversation{Messages: encode(append(msgs[:2:2], ai.UserText("stop")))}) // stopped before the second one ran
	if tc := v.Items[1].Tools[1]; !tc.IsError || tc.Result == "" {
		t.Errorf("stopped search %+v", tc)
	}
}
