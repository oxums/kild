package gateway_test

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/ai/gateway"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

// A note that takes its time holds the model back, is asked for once, and stands there in every request after that.
func TestNotesThatWait(t *testing.T) {
	l := &line{answer: func(_ context.Context, n int, _ ai.Request, emit func(ai.LoopEvent)) (*aiv1.Done, error) {
		if n == 1 {
			return say(emit, "", use("c1", "shell", `{"command":"curl"}`))
		}
		return say(emit, "ok")
	}}
	ev := &events{}
	o := options(ev)
	asked, answer := make(chan []gateway.Result, 9), make(chan string)
	o.Notes = func(_ context.Context, all []gateway.Result) ([]string, func() []string) {
		asked <- all
		return []string{"NOW"}, func() []string { return []string{<-answer} }
	}
	g, srv := start(t, l, o)
	id := callIDs(t, post(t, srv, g.Token, ask(user("go"))))[0]
	talk := []any{user("go"), assistant("", call(id, "shell", `{"command":"curl"}`)), toolResult(id, "refused")}
	back := make(chan reply)
	go func() { r, _ := send(t.Context(), srv.URL+gateway.Path, g.Token, ask(talk...)); back <- r }()
	if a := <-asked; len(a) != 1 || a[0].ID != id || a[0].Tool != "shell" || string(a[0].Input) != `{"command":"curl"}` || a[0].Text != "refused" || !a[0].New {
		t.Errorf("it is asked about %+v", a)
	}
	select {
	case <-back:
		t.Fatal("the answer did not wait")
	case <-time.After(50 * time.Millisecond):
	}
	if s := ev.String(); len(l.requests()) != 1 || !strings.Contains(s, "tool_result shell c1  refused\nNOW") { // what the command said is shown at once
		t.Fatalf("%d requests; %s", len(l.requests()), s)
	}
	answer <- "LATER"
	want(t, <-back, 200)
	want(t, post(t, srv, g.Token, ask(append(talk, assistant("ok"), user("more"))...)), 200)
	for i, r := range l.requests()[1:] {
		if s := r.Messages[2].Content[0].Text; s != "refused\nNOW\nLATER" {
			t.Errorf("request %d has %q", i, s)
		}
	}
	if len(asked) != 0 || strings.Count(ev.String(), "tool_result") != 1 {
		t.Errorf("asked %d times more; %s", len(asked), ev)
	}

	// Nobody reads the answer any more: the model is not asked for nothing.
	ctx, leaves := context.WithCancel(t.Context())
	id2 := "old"
	go func() {
		_, _ = send(ctx, srv.URL+gateway.Path, g.Token, ask(user("go"), assistant("", call(id2, "shell", `{}`)), toolResult(id2, "x")))
		back <- reply{}
	}()
	if a := <-asked; a[0].New || a[0].Input != nil {
		t.Errorf("a result from before this run: %+v", a)
	}
	leaves()
	<-back
	n := len(l.requests())
	time.Sleep(50 * time.Millisecond) // until the server has seen it
	answer <- "x"
	time.Sleep(50 * time.Millisecond)
	if len(l.requests()) != n {
		t.Error("the model was asked for somebody who left")
	}
}

// An agent that gave up while it waited sends the same request again: then it hears what is known by now, not what was said for the wait.
func TestNotesOfOneWhoLeft(t *testing.T) {
	l := &line{answer: func(_ context.Context, n int, _ ai.Request, emit func(ai.LoopEvent)) (*aiv1.Done, error) {
		if n == 1 {
			return say(emit, "", use("c1", "shell", `{"command":"curl"}`))
		}
		return say(emit, "ok")
	}}
	o := options(&events{})
	var times atomic.Int32
	waits, left := make(chan struct{}, 1), make(chan struct{})
	o.Notes = func(ctx context.Context, _ []gateway.Result) ([]string, func() []string) {
		if times.Add(1) > 1 {
			return []string{"ALLOWED"}, nil
		}
		return []string{""}, func() []string {
			waits <- struct{}{}
			<-ctx.Done()
			close(left)
			return []string{"WAIT"}
		}
	}
	g, srv := start(t, l, o)
	id := callIDs(t, post(t, srv, g.Token, ask(user("go"))))[0]
	talk := ask(user("go"), assistant("", call(id, "shell", `{"command":"curl"}`)), toolResult(id, "refused"))
	ctx, leaves := context.WithCancel(t.Context())
	back := make(chan struct{})
	go func() { _, _ = send(ctx, srv.URL+gateway.Path, g.Token, talk); close(back) }()
	<-waits
	leaves()
	<-back
	<-left
	want(t, post(t, srv, g.Token, talk), 200)
	all := l.requests()
	if s := all[len(all)-1].Messages[2].Content[0].Text; s != "refused\nALLOWED" || len(all) != 2 {
		t.Errorf("the model has %q after %d requests", s, len(all))
	}
}

// A tool of Kild's own: the agent never sees the call, the model hears the answer, and later requests have both.
func TestOwnTools(t *testing.T) {
	l := &line{answer: func(_ context.Context, n int, _ ai.Request, emit func(ai.LoopEvent)) (*aiv1.Done, error) {
		switch n {
		case 1:
			return say(emit, "I ask.", use("o1", "own", `{"n":1}`))
		case 2:
			return say(emit, "Now.", use("o2", "own", `{"n":2}`), use("c1", "shell", `{"command":"ls"}`), use("o3", "own", `{"n":3}`))
		case 4:
			return say(emit, "", use("o4", "own", `{"n":4}`))
		}
		return say(emit, "Done.")
	}}
	ev := &events{}
	o := options(ev)
	o.Own = []*aiv1.Tool{{Name: "own", InputSchema: []byte(`{"type":"object"}`)}}
	o.Call = func(_ context.Context, c *aiv1.Block) string { return "said " + string(c.Input) }
	g, srv := start(t, l, o)
	tools := func(b m) m {
		b["tools"] = []m{{"type": "function", "function": m{"name": "shell", "parameters": m{"type": "object"}}}, {"type": "function", "function": m{"name": "own", "parameters": m{"type": "object"}}}}
		return b
	}
	first := post(t, srv, g.Token, tools(ask(user("go"))))
	ids := callIDs(t, first)
	if len(ids) != 1 || strings.Contains(first.body, "own") || strings.Contains(first.body, "o2") || strings.Count(first.body, "[DONE]") != 1 || strings.Count(first.body, `"finish_reason":"`) != 1 {
		t.Fatalf("the agent reads %s", first.body)
	}
	reqs := l.requests()
	if len(reqs) != 2 || len(reqs[0].Tools) != 2 || string(reqs[0].Tools[1].InputSchema) != `{"type":"object"}` {
		t.Fatalf("%d requests, tools %v", len(reqs), reqs[0].Tools)
	}
	outline := func(all []*aiv1.Message) string {
		var out []string
		for _, m := range all {
			for _, b := range m.Content {
				out = append(out, strings.TrimSpace(m.Role+" "+b.Text+b.Id+b.ToolUseId))
			}
		}
		return strings.Join(out, ", ")
	}
	if got := outline(reqs[1].Messages); got != `user go, assistant I ask., assistant o1, user said {"n":1}o1` {
		t.Errorf("the model goes on with %s", got)
	}
	want(t, post(t, srv, g.Token, tools(ask(user("go"), assistant("I ask.\n\nNow.", call(ids[0], "shell", `{"command":"ls"}`)), toolResult(ids[0], "a.go")))), 200)
	whole := `user go, assistant I ask., assistant o1, user said {"n":1}o1, assistant Now., assistant o2, assistant c1, assistant o3, user said {"n":2}o2, user said {"n":3}o3, user a.goc1`
	if got := outline(l.requests()[2].Messages); got != whole {
		t.Errorf("it comes back as %s", got)
	}
	// And an answer that ended in words, after a call that nobody else saw.
	last := post(t, srv, g.Token, tools(ask(user("again"))))
	want(t, last, 200, "Done.")
	want(t, post(t, srv, g.Token, tools(ask(user("again"), assistant("Done."), user("thanks")))), 200)
	all := l.requests()
	if got := outline(all[len(all)-1].Messages); got != `user again, assistant o4, user said {"n":4}o4, assistant Done., user thanks` {
		t.Errorf("the last one comes back as %s", got)
	}
	if s := ev.String(); strings.Contains(s, "own") || strings.Count(s, "tool_call") != 1 {
		t.Errorf("the transcript: %s", s)
	}
	if left := g.Unanswered(); len(left) != 0 {
		t.Errorf("unanswered: %v", left)
	}
}

// A model that does nothing but ask ends at the limit like any other.
func TestOwnToolsHaveTurns(t *testing.T) {
	l := &line{answer: func(_ context.Context, n int, _ ai.Request, emit func(ai.LoopEvent)) (*aiv1.Done, error) {
		return say(emit, "", use(fmt.Sprint("o", n), "own", `{}`))
	}}
	o := options(&events{})
	o.Limits.Turns = 3
	o.Own = []*aiv1.Tool{{Name: "own", InputSchema: []byte(`{"type":"object"}`)}}
	o.Call = func(context.Context, *aiv1.Block) string { return "no" }
	g, srv := start(t, l, o)
	r := post(t, srv, g.Token, ask(user("go")))
	if len(l.requests()) != 3 || !strings.Contains(r.body, "insufficient_quota") {
		t.Errorf("%d turns: %d %s", len(l.requests()), r.status, r.body)
	}
}
