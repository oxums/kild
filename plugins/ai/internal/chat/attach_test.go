package chat

import (
	"encoding/json"
	"strings"
	"testing"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

var withFiles = []*aiv1.Message{{Role: "user", Content: []*aiv1.Block{
	{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: "look"},
	{Type: aiv1.BlockType_BLOCK_TYPE_IMAGE, Name: "a.png", MediaType: "image/png", Data: []byte("img")},
	{Type: aiv1.BlockType_BLOCK_TYPE_DOCUMENT, Name: "r.pdf", MediaType: "application/pdf", Data: []byte("%PDF")},
}}}

func TestChatCompletionsFileParts(t *testing.T) {
	raw, _ := json.Marshal(Messages("", withFiles, ""))
	want := `[{"content":[{"text":"look","type":"text"},{"image_url":{"url":"data:image/png;base64,aW1n"},"type":"image_url"},` +
		`{"file":{"file_data":"data:application/pdf;base64,JVBERg==","filename":"r.pdf"},"type":"file"}],"role":"user"}]`
	if string(raw) != want {
		t.Fatalf("got  %s\nwant %s", raw, want)
	}
	plain, _ := json.Marshal(Messages("", []*aiv1.Message{{Role: "user", Content: withFiles[0].Content[:1]}}, ""))
	if string(plain) != `[{"content":"look","role":"user"}]` {
		t.Fatalf("text only stays a string: %s", plain)
	}
}

func TestResponsesFileItems(t *testing.T) {
	raw, _ := json.Marshal(input(withFiles, "openai", false))
	for _, want := range []string{
		`{"content":[{"image_url":"data:image/png;base64,aW1n","type":"input_image"}],"role":"user"}`,
		`{"content":[{"file_data":"data:application/pdf;base64,JVBERg==","filename":"r.pdf","type":"input_file"}],"role":"user"}`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("missing %s in %s", want, raw)
		}
	}
}

func TestInputModalities(t *testing.T) {
	if got := strings.Join(inputs([]string{"file", "image", "text", "audio"}), ","); got != "pdf,image,text,audio" {
		t.Fatal(got)
	}
}
