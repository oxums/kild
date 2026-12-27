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

// Mistral's API and many local models refuse a message of the person right
// behind a tool result or another of theirs, and an assistant message without
// words or calls: what answers that were stopped, cut off or failed leave.
func TestStoppedAnswersKeepTheOrder(t *testing.T) {
	say := func(role, text string) *aiv1.Message {
		return &aiv1.Message{Role: role, Content: []*aiv1.Block{{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: text}}}
	}
	call := &aiv1.Message{Role: "assistant", Content: []*aiv1.Block{{Type: aiv1.BlockType_BLOCK_TYPE_TOOL_USE, Id: "c1", Name: "logs"}}}
	result := &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_TOOL_RESULT, ToolUseId: "c1", Text: "ok"}
	for name, c := range map[string]struct {
		in   []*aiv1.Message
		want string
	}{
		"answered":                         {[]*aiv1.Message{say("user", "q"), call, {Role: "user", Content: []*aiv1.Block{result}}, say("assistant", "a"), say("user", "q2")}, "user assistant tool assistant user"},
		"stopped in a tool":                {[]*aiv1.Message{say("user", "q"), call, {Role: "user", Content: []*aiv1.Block{result}}, say("user", "no")}, "user assistant tool assistant user"},
		"stopped, results with the answer": {[]*aiv1.Message{say("user", "q"), call, {Role: "user", Content: append([]*aiv1.Block{result}, withFiles[0].Content...)}}, "user assistant tool assistant user"},
		"failed before a word":             {[]*aiv1.Message{say("user", "q"), say("user", "q")}, "user assistant user"},
		"cut off while thinking":           {[]*aiv1.Message{say("user", "q"), {Role: "assistant"}, say("user", "go on")}, "user assistant user"},
	} {
		var roles []string
		for _, m := range Messages("", c.in, "") {
			roles = append(roles, m["role"].(string))
			if m["role"] == "assistant" && m["content"] == "" && m["tool_calls"] == nil {
				t.Errorf("%s: an empty assistant message", name)
			}
		}
		if got := strings.Join(roles, " "); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
}
