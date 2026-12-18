package anthropic

import (
	"encoding/json"
	"strings"
	"testing"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

func TestImageAndDocumentBlocks(t *testing.T) {
	msgs, err := messages([]*aiv1.Message{{Role: "user", Content: []*aiv1.Block{
		{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: "look"},
		{Type: aiv1.BlockType_BLOCK_TYPE_IMAGE, Id: "att_1", Name: "a.png", MediaType: "image/png", Data: []byte("img")},
		{Type: aiv1.BlockType_BLOCK_TYPE_DOCUMENT, Id: "att_2", Name: "r.pdf", MediaType: "application/pdf", Data: []byte("%PDF")},
		{Type: aiv1.BlockType_BLOCK_TYPE_IMAGE, Id: "att_3", Name: "gone.png", MediaType: "image/png"}, // no bytes: skipped
	}}})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(msgs[0])
	got := string(raw)
	for _, want := range []string{
		`{"source":{"data":"aW1n","media_type":"image/png","type":"base64"},"type":"image"}`,
		`{"source":{"data":"JVBERg==","media_type":"application/pdf","type":"base64"},"title":"r.pdf","type":"document"}`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s in %s", want, got)
		}
	}
	if strings.Contains(got, "gone.png") || strings.Count(got, `"type":"image"`) != 1 {
		t.Fatalf("an image without bytes was sent: %s", got)
	}
}
