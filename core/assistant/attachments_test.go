package assistant_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/assistant"
	"github.com/lu2000luk/kild/core/config"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/gen/kild/ai/v1/aiv1connect"
)

// reader asks read_attachment for the long file on its first turn, then answers.
type reader struct {
	aiv1connect.UnimplementedAIServiceHandler
	mu   sync.Mutex
	reqs []*aiv1.StreamRequest
	id   string // the attachment to read
}

func (p *reader) Stream(_ context.Context, req *connect.Request[aiv1.StreamRequest], st *connect.ServerStream[aiv1.StreamResponse]) error {
	p.mu.Lock()
	p.reqs = append(p.reqs, req.Msg)
	n, id := len(p.reqs), p.id
	p.mu.Unlock()
	msg := &aiv1.Message{Role: "assistant"}
	stop := "end_turn"
	if n%2 == 1 {
		msg.Content = []*aiv1.Block{{Type: aiv1.BlockType_BLOCK_TYPE_TOOL_USE, Id: fmt.Sprintf("toolu_%d", n), Name: assistant.ReadTool, Input: []byte(`{"id":"` + id + `","search":"needle"}`)}}
		stop = "tool_use"
	} else {
		msg.Content = []*aiv1.Block{{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: "found it"}}
	}
	return st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_Done{Done: &aiv1.Done{Message: msg, StopReason: stop, Model: "m"}}})
}

func TestSendWithAttachments(t *testing.T) {
	s, _, cfg, ctx := setup(t)
	p := &reader{}
	mux := http.NewServeMux()
	mux.Handle(aiv1connect.NewAIServiceHandler(p))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	s.AI = ai.New(&ai.Service{Config: cfg, Store: s.Store, Components: comps{srv}})
	if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, assistant.SetAttachInline.Key, 100, ""); err != nil {
		t.Fatal(err)
	}

	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR-pixels")
	img, err := s.Upload(ctx, "usr_test", "shot.png", png)
	if err != nil {
		t.Fatal(err)
	}
	short, err := s.Upload(ctx, "usr_test", "short.md", []byte("# tiny\n"))
	if err != nil {
		t.Fatal(err)
	}
	long, err := s.Upload(ctx, "usr_test", "app.log", []byte(strings.Repeat("noise line\n", 200)+"the needle is here\n"))
	if err != nil {
		t.Fatal(err)
	}
	p.id = long.ID

	// A model that does not read images refuses up front, with the fix.
	var ev []ai.LoopEvent
	in := chat("what is in these?", "", &ev)
	in.Attachments, in.Model, in.Inputs = []string{img.ID}, "text-only", []string{"text"}
	if _, err := s.Send(ctx, in); err == nil || !strings.Contains(err.Error(), "does not read images") {
		t.Fatalf("text-only model: %v", err)
	}

	in.Attachments, in.Model, in.Inputs = []string{img.ID, short.ID, long.ID}, "m", nil
	c, err := s.Send(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	first := p.reqs[0]
	user := first.Messages[len(first.Messages)-1]
	var gotImage, gotShort, gotManifest bool
	for _, b := range user.Content {
		switch {
		case b.Type == aiv1.BlockType_BLOCK_TYPE_IMAGE:
			gotImage = string(b.Data) == string(png) && b.MediaType == "image/png" && b.Name == "shot.png"
		case strings.Contains(b.Text, `name="short.md"`):
			gotShort = strings.Contains(b.Text, "# tiny")
		case strings.Contains(b.Text, `name="app.log"`):
			gotManifest = strings.Contains(b.Text, `inlined="false"`) && !strings.Contains(b.Text, "needle")
		}
	}
	if !gotImage || !gotShort || !gotManifest {
		t.Fatalf("user message: image %v, short inline %v, long as manifest %v", gotImage, gotShort, gotManifest)
	}
	hasTool := false
	for _, tl := range first.Tools {
		hasTool = hasTool || tl.Name == assistant.ReadTool
	}
	if !hasTool {
		t.Fatal("read_attachment not offered")
	}
	var result string
	for _, e := range ev {
		if e.Type == "tool_result" {
			result = e.Result
		}
	}
	if !strings.Contains(result, "the needle is here") || !strings.Contains(result, "1 matching lines") {
		t.Fatalf("read_attachment result: %s", result)
	}

	// Stored without the bytes; the view shows the chips, not the file text.
	for _, raw := range c.Messages {
		if strings.Contains(string(raw), "LXBpeGVscw") { // base64 of "-pixels"
			t.Fatal("image bytes stored in the conversation")
		}
	}
	v := assistant.ViewOf(c)
	if len(v.Items[0].Attachments) != 3 || v.Items[0].Text != "what is in these?" {
		t.Fatalf("view: %+v", v.Items[0])
	}
	if a, _ := s.Attachment(ctx, "usr_test", img.ID); a.ConversationID != c.ID {
		t.Fatalf("attachment not bound: %+v", a)
	}

	// A follow-up replays the image with its bytes filled in again; once
	// deleted, the model is told it is gone.
	if err := s.DeleteAttachment(ctx, "usr_test", img.ID); err != nil {
		t.Fatal(err)
	}
	ev = nil
	if _, err := s.Send(ctx, chat("and now?", c.ID, &ev)); err != nil {
		t.Fatal(err)
	}
	replay := p.reqs[2].Messages[0]
	gone := false
	for _, b := range replay.Content {
		if b.Type == aiv1.BlockType_BLOCK_TYPE_IMAGE {
			t.Fatal("a deleted image was sent")
		}
		gone = gone || strings.Contains(b.Text, "shot.png") && strings.Contains(b.Text, "no longer see it")
	}
	if !gone {
		t.Fatal("the model was not told the image is gone")
	}

	// Deleting the conversation deletes its attachments.
	if err := s.Delete(ctx, "usr_test", c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Attachment(ctx, "usr_test", long.ID); err == nil {
		t.Fatal("attachment kept after its conversation was deleted")
	}
}
