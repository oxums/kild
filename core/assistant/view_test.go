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
