package gemini

import (
	"encoding/json"
	"strings"
	"testing"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

func TestInlineDataParts(t *testing.T) {
	raw, _ := json.Marshal(contents([]*aiv1.Message{{Role: "user", Content: []*aiv1.Block{
		{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: "look"},
		{Type: aiv1.BlockType_BLOCK_TYPE_IMAGE, MediaType: "image/png", Data: []byte("img")},
		{Type: aiv1.BlockType_BLOCK_TYPE_DOCUMENT, MediaType: "application/pdf", Data: []byte("%PDF")},
	}}}))
	want := `[{"parts":[{"text":"look"},{"inlineData":{"data":"aW1n","mimeType":"image/png"}},{"inlineData":{"data":"JVBERg==","mimeType":"application/pdf"}}],"role":"user"}]`
	if !strings.Contains(string(raw), want) {
		t.Fatalf("got  %s\nwant %s", raw, want)
	}
}
