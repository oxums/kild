package assistant_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/assistant"
	"github.com/lu2000luk/kild/core/config"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

// checkHistory is what every provider asks of a conversation: each tool call
// has its result in the user turn right behind it.
func checkHistory(t *testing.T, msgs []*aiv1.Message) {
	t.Helper()
	open := map[string]bool{}
	for i, m := range msgs {
		if m.Role == "assistant" && len(open) > 0 && i > 0 && msgs[i-1].Role == "user" {
			t.Fatalf("message %d: tool calls %v have no result", i, open)
		}
		for _, b := range m.Content {
			switch b.Type {
			case aiv1.BlockType_BLOCK_TYPE_TOOL_USE:
				open[b.Id] = true
			case aiv1.BlockType_BLOCK_TYPE_TOOL_RESULT:
				delete(open, b.ToolUseId)
			}
		}
	}
	if len(open) > 0 {
		t.Fatalf("tool calls %v have no result", open)
	}
}

func (p *provider) last() []*aiv1.Message {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reqs[len(p.reqs)-1]
}

// Stop in the middle of a sentence, then ask on at once: what was said stays
// in the conversation, and the new message waits for the stopped answer
// instead of being refused.
func TestStopThenSendAtOnce(t *testing.T) {
	s, p, _, ctx := setup(t)
	var ev []ai.LoopEvent
	c, err := s.Send(ctx, chat("hello", "", &ev))
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.say = "Half an ans"
	p.mu.Unlock()
	p.set(0, true)
	stopped, stop := context.WithCancel(ctx)
	first, talking := make(chan error, 1), make(chan struct{})
	go func() {
		in := chat("tell me more", c.ID, &ev)
		in.Emit = func(e ai.LoopEvent) {
			if e.Type == "text" {
				close(talking)
			}
		}
		_, err := s.Send(stopped, in)
		first <- err
	}()
	<-talking
	p.set(0, false)
	time.AfterFunc(100*time.Millisecond, stop) // the Stop arrives after the next message
	var ev2 []ai.LoopEvent
	c, err = s.Send(ctx, chat("no, this instead", c.ID, &ev2))
	if err != nil {
		t.Fatalf("the message after Stop: %v", err)
	}
	if err := <-first; !errors.Is(err, context.Canceled) && (err == nil || !strings.Contains(err.Error(), "cancel")) {
		t.Fatalf("the stopped answer: %v", err)
	}
	checkHistory(t, p.last())
	v := assistant.ViewOf(c)
	if n := len(v.Items); n != 6 || v.Items[3].Text != "Half an ans" || v.Items[4].Text != "no, this instead" {
		t.Fatalf("view %+v", v.Items)
	}
}

// An answer nobody stopped is not waited for.
func TestSendWhileAnswering(t *testing.T) {
	s, p, _, ctx := setup(t)
	var ev []ai.LoopEvent
	c, err := s.Send(ctx, chat("hello", "", &ev))
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.say = "wait"
	p.mu.Unlock()
	p.set(0, true)
	running, stop := context.WithCancel(ctx)
	first, talking := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(first)
		in := chat("more", c.ID, &ev)
		in.Emit = func(e ai.LoopEvent) {
			if e.Type == "text" {
				close(talking)
			}
		}
		_, _ = s.Send(running, in)
	}()
	<-talking
	var ev2 []ai.LoopEvent
	if _, err := s.Send(ctx, chat("and?", c.ID, &ev2)); err == nil || !strings.Contains(err.Error(), assistant.ErrBusy.Error()) {
		t.Errorf("want ErrBusy, got %v", err)
	}
	stop()
	<-first
}

// An answer cut off at the length limit inside a tool call, new and as stored
// by older versions: the next message is answered.
func TestCutOffToolCall(t *testing.T) {
	s, p, _, ctx := setup(t)
	p.mu.Lock()
	p.cut = true
	p.mu.Unlock()
	var ev []ai.LoopEvent
	c, err := s.Send(ctx, chat("deploy it", "", &ev))
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := assistant.Decode(c)
	if err != nil {
		t.Fatal(err)
	}
	checkHistory(t, msgs)
	if c.Usage[1] == nil || c.Models[1] == "" {
		t.Errorf("the cut answer lost its usage or model: %v %v", c.Usage, c.Models)
	}
	if v := assistant.ViewOf(c); len(v.Items) != 2 || len(v.Items[1].Tools) != 1 || !v.Items[1].Tools[0].IsError {
		t.Errorf("view %+v", v.Items)
	}
	if _, err := s.Send(ctx, chat("go on", c.ID, &ev)); err != nil {
		t.Fatal(err)
	}
	checkHistory(t, p.last())

	// As stored before: the call, then the person's next message.
	old := &ai.Loop{Chain: config.Instance, Messages: []*aiv1.Message{ai.UserText("a"), msgs[1], ai.UserText("b")}}
	if _, err := s.AI.Run(ctx, old); err != nil {
		t.Fatal(err)
	}
	checkHistory(t, p.last())
	if m := p.last()[2]; len(p.last()) != 3 || m.Content[0].Type != aiv1.BlockType_BLOCK_TYPE_TOOL_RESULT || m.Content[1].Text != "b" {
		t.Errorf("want the result ahead of the text in the same message, got %v", p.last())
	}
}

// A file the provider refuses fails the message it came with, not every
// message after it: also in conversations stored with one.
func TestRefusedFileIsNotSentAgain(t *testing.T) {
	s, p, _, ctx := setup(t)
	pdf, err := s.Upload(ctx, "usr_test", "locked.pdf", []byte("%PDF-1.7 locked"))
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.locked = true
	p.mu.Unlock()
	var ev []ai.LoopEvent
	in := chat("what does it say?", "", &ev)
	in.Attachments = []string{pdf.ID}
	c, err := s.Send(ctx, in)
	if err == nil || !strings.Contains(err.Error(), "password protected") {
		t.Fatalf("the locked PDF: %v", err)
	}
	if v := assistant.ViewOf(c); len(v.Items) != 1 || v.Items[0].Text != "what does it say?" || len(v.Items[0].Attachments) != 1 {
		t.Errorf("the question lost its text or its file's chip: %+v", v.Items)
	}
	if _, err := s.Send(ctx, chat("never mind", c.ID, &ev)); err != nil {
		t.Fatalf("the message after it: %v", err)
	}
	if first := p.last()[0]; !strings.Contains(ai.Text(first), "locked.pdf here; the model provider refused it") {
		t.Errorf("the model was not told: %v", first)
	}
}

// After a switch to a model that reads no images, the conversation goes on
// without the ones it holds, and with them again on the way back.
func TestFilesAnotherModelReads(t *testing.T) {
	s, p, _, ctx := setup(t)
	img, err := s.Upload(ctx, "usr_test", "shot.png", []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR-pixels"))
	if err != nil {
		t.Fatal(err)
	}
	var ev []ai.LoopEvent
	in := chat("what is this?", "", &ev)
	in.Attachments = []string{img.ID}
	c, err := s.Send(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		inputs []string
		sent   bool
	}{{[]string{"text"}, false}, {[]string{"text", "image"}, true}} {
		in := chat("and now?", c.ID, &ev)
		in.Inputs = step.inputs
		if _, err := s.Send(ctx, in); err != nil {
			t.Fatal(err)
		}
		msgs := p.last()
		sent := len(msgs[0].Content) == 2 && len(msgs[0].Content[1].Data) > 0
		if told := strings.Contains(ai.Text(msgs[len(msgs)-1]), "can't read them: shot.png"); sent != step.sent || told == step.sent {
			t.Errorf("a model that takes %v: image sent %v, told that it can't see it %v", step.inputs, sent, told)
		}
	}
}
