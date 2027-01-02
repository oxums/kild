package coding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/store"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	aifake "github.com/lu2000luk/kild/plugins/ai/fake"
)

// talk is a workspace whose model says nothing before the test lets it.
type talk struct {
	*bench
	id    string
	asked chan *aiv1.StreamRequest
	lets  chan error // nil: it answers; else it fails with this
	open  atomic.Int64 // requests the model has not ended

	mu    sync.Mutex
	shown []ai.LoopEvent // live
}

// settings of the project before the workspace of newTalkOn starts (newTalkSet).
var settings map[string]any

func newTalk(t *testing.T, turns ...aifake.Turn) *talk {
	t.Helper()
	return newTalkOn(t, nil, turns...)
}

// newTalkOn is one in a sandbox that the test plays.
func newTalkOn(t *testing.T, box *played, turns ...aifake.Turn) *talk {
	t.Helper()
	k := newTalkOf(t, box, turns...)
	for key, v := range settings {
		k.set(key, v)
	}
	k.submits(NewTask{Prompt: "do it", Repository: "acme/web"})
	return k
}

// submits starts the task of k.
func (k *talk) submits(in NewTask) {
	k.t.Helper()
	task, err := k.Submit(k.ctx, k.env, "usr_test", in)
	if err != nil {
		k.t.Fatal(err)
	}
	k.id = task.ID
}

// newTalkOf is one whose task has not begun (submits).
func newTalkOf(t *testing.T, box *played, turns ...aifake.Turn) *talk {
	t.Helper()
	var machine containerv1connect.ContainerServiceClient
	if box != nil {
		_, machine = newNode(t, box)
	}
	k := &talk{bench: newBench(t, turns...), asked: make(chan *aiv1.StreamRequest, 100), lets: make(chan error, 100)}
	k.parts.machine, k.parts.noPause = machine, box != nil && box.noPause
	k.Publish = func(e domain.Event) {
		var v ai.LoopEvent
		if json.Unmarshal(e.Payload, &v) == nil && e.Kind == "coding.task.event" {
			k.mu.Lock()
			k.shown = append(k.shown, v)
			k.mu.Unlock()
		}
	}
	hook := func(w http.ResponseWriter, r *http.Request) bool {
		k.open.Add(1)
		defer k.open.Add(-1)
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		req := &aiv1.StreamRequest{}
		if err := proto.Unmarshal(body[min(5, len(body)):], req); err != nil {
			t.Error(err)
		}
		k.asked <- req
		select {
		case err := <-k.lets:
			if err != nil {
				_ = connect.NewErrorWriter().Write(w, r, err)
			}
			return err == nil
		case <-r.Context().Done(): // the answer was stopped
			return false
		}
	}
	k.model.Store(&hook)
	return k
}

// hears waits until the model is asked, and checks what was said last.
func (k *talk) hears(want string) *aiv1.StreamRequest {
	k.t.Helper()
	select {
	case req := <-k.asked:
		if last := req.Messages[len(req.Messages)-1]; last.Role != "user" || !strings.HasSuffix(ai.Text(last), want) {
			k.t.Fatalf("the model was asked %q, not %q", ai.Text(last), want)
		}
		return req
	case <-time.After(20 * time.Second):
		k.t.Fatalf("nobody asks the model %q", want)
		return nil
	}
}

func (k *talk) send(text string, now bool) {
	k.t.Helper()
	if _, err := k.Send(k.ctx, k.env, k.id, text, now); err != nil {
		k.t.Fatal(err)
	}
}

// line checks what waits.
func (k *talk) line(want ...string) []QueuedMessage {
	k.t.Helper()
	q, err := k.Queue(k.ctx, k.id)
	var got []string
	for _, m := range q {
		got = append(got, m.Text)
	}
	if err != nil || q == nil || !slices.Equal(got, want) {
		k.t.Fatalf("in line: %q, %v; want %q", got, err, want)
	}
	return q
}

// rests waits until nobody works.
func (k *talk) rests(state string) *record {
	k.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		busy := k.AtWork(k.id)
		r, err := k.load(k.ctx, k.id)
		if err != nil {
			k.t.Fatal(err)
		}
		if !busy && r.State == state {
			return r
		}
		if time.Now().After(deadline) {
			k.t.Fatalf("it is %s, not %s: %s", r.State, state, r.Message)
		}
	}
}

// chat is who said what.
func chat(evs []ai.LoopEvent) string {
	var out []string
	for _, e := range evs {
		if e.Type != "turn" {
			out = append(out, e.Type+" "+e.Text)
		}
	}
	return strings.Join(out, ", ")
}

func words(s ...string) (out []aifake.Turn) {
	for _, w := range s {
		out = append(out, aifake.Turn{Text: w})
	}
	return out
}

// What is said while the agent works is read at its next step: with the results of the tools that ran meanwhile.
func TestChatSteer(t *testing.T) {
	k := newTalk(t, write("a.txt", "a"), write("b.txt", "b"), aifake.Turn{Text: "Done."})
	k.hears("do it")
	k.send(" b\n", false)
	k.send("c \xff", false)
	k.line("b", "c \uFFFD")
	k.lets <- nil
	heard := k.hears("c \uFFFD").Messages
	k.line()
	if r, _, _ := k.Get(k.ctx, k.id); r.State != StateWorking || len(heard) != 5 || ai.Text(heard[3]) != "b" || heard[2].Content[0].Type != aiv1.BlockType_BLOCK_TYPE_TOOL_RESULT {
		t.Errorf("%s, it heard %v", r.State, heard)
	}
	if stored, err := k.load(k.ctx, k.id); err != nil || len(stored.Messages) != 3 { // a restart keeps them
		t.Errorf("%d messages are stored, %v", len(stored.Messages), err)
	}
	k.lets <- nil
	k.hears("")
	k.lets <- nil
	want := "tool_call , tool_result , user b, user c \uFFFD, tool_call , tool_result , text Done."
	if r := k.rests(StateIdle); chat(r.Events) != want {
		t.Errorf("%s", chat(r.Events))
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if chat(k.shown) != want {
		t.Errorf("live: %s", chat(k.shown))
	}
}

// What comes too late for a step begins the next answer, all of it at once.
func TestChatLine(t *testing.T) {
	k := newTalk(t, words("One.", "Two.")...)
	k.hears("do it")
	k.send("b", false)
	k.send("c", false)
	k.lets <- nil
	k.hears("c")
	k.line()
	if r, _, _ := k.Get(k.ctx, k.id); r.State != StateWorking {
		t.Errorf("%s between two answers", r.State)
	}
	k.lets <- nil
	if r := k.rests(StateIdle); chat(r.Events) != "text One., user b, user c, text Two." {
		t.Errorf("%s", chat(r.Events))
	}
}

// Now stops the answer, and all that waits is read at once: also without a new word.
func TestChatNow(t *testing.T) {
	k := newTalk(t, words("One.", "Two.")...)
	k.hears("do it")
	k.send("later", false)
	k.send("no, this", true)
	k.hears("no, this")
	k.line()
	k.send("and this", false)
	k.send("", true)
	k.hears("and this")
	for k.open.Load() > 1 { // the ones that were stopped would take the answer
		time.Sleep(time.Millisecond)
	}
	k.lets <- nil
	want := "note Stopped., user later, user no, this, note Stopped., user and this, text One."
	if r := k.rests(StateIdle); chat(r.Events) != want || r.Events[0].Code != CodeStopped {
		t.Errorf("%s", chat(r.Events))
	}
	k.send("", true) // nothing waits
	if r := k.rests(StateIdle); chat(r.Events) != want {
		t.Errorf("%s", chat(r.Events))
	}
}

// Stop ends the answer, not the workspace, and the line waits for a person.
func TestChatStop(t *testing.T) {
	k := newTalk(t, words("One.", "Two.")...)
	k.hears("do it")
	k.send("later", false)
	if r, err := k.StopAnswer(k.ctx, k.id); err != nil || r.State != StateWorking || r.Message != "Stopping." {
		t.Fatalf("%+v, %v", r, err)
	}
	if r := k.rests(StateIdle); chat(r.Events) != "note Stopped." || r.Message != "Stopped." || r.FinishedAt != nil {
		t.Errorf("%s: %s", r.Message, chat(r.Events))
	}
	if r, err := k.StopAnswer(k.ctx, k.id); err != nil || r.State != StateIdle {
		t.Errorf("a second stop: %v", err)
	}
	k.line("later")
	k.send("go on", false)
	k.hears("go on")
	k.line()
	k.send("more", false)
	k.lets <- nil
	k.hears("more")
	if _, err := k.StopAnswer(k.ctx, k.id); err != nil {
		t.Fatal(err)
	}
	if r := k.rests(StateIdle); chat(r.Events) != "note Stopped., user later, user go on, text One., user more, note Stopped." {
		t.Errorf("%s", chat(r.Events))
	}
}

// What is said right after a stop is answered, with all that waits, however long the agent takes to end.
func TestChatSayAfterStop(t *testing.T) {
	talk := func(t *testing.T) (k *talk, stop, ends func()) {
		var slow atomic.Bool
		end := make(chan struct{})
		k = newTalkOn(t, &played{git: func(string) string {
			if slow.Load() { // so may fx be (coding.fx.stop_grace)
				<-end
			}
			return ""
		}}, words("One.", "Two.")...)
		k.hears("do it")
		k.send("later", false)
		slow.Store(true)
		return k, func() {
			t.Helper()
			if r, err := k.StopAnswer(k.ctx, k.id); err != nil || r.Message != "Stopping." {
				t.Fatal(r, err)
			}
		}, func() { close(end) }
	}
	for _, now := range []bool{false, true} {
		k, stop, ends := talk(t)
		stop()
		k.send("use tabs", now)
		k.send("and the docs", false)
		k.line("later", "use tabs", "and the docs")
		ends()
		k.hears("and the docs")
		k.lets <- nil
		if r := k.rests(StateIdle); chat(r.Events) != "note Stopped., user later, user use tabs, user and the docs, text One." {
			t.Errorf("now %v: %s", now, chat(r.Events))
		}
	}
	// A stop after that means the message too.
	k, stop, ends := talk(t)
	stop()
	k.send("use tabs", false)
	stop()
	ends()
	k.rests(StateIdle)
	k.line("later", "use tabs")
}

// What was said while every place was taken is in the agent's conversation, whatever came in between.
func TestChatWaitsForASlot(t *testing.T) {
	for name, then := range map[string]func(k *talk){
		"it is stopped": func(k *talk) {
			if _, err := k.StopAnswer(k.ctx, k.id); err != nil {
				k.t.Fatal(err)
			}
			k.rests(StateIdle)
		},
		"it is said later":       func(*talk) {},
		"another one goes first": func(*talk) {},
		"Kild restarts":          func(k *talk) { k.restarts() },
	} {
		t.Run(name, func(t *testing.T) {
			k := newTalk(t, words("One.", "Two.")...)
			k.hears("do it")
			k.lets <- nil
			k.rests(StateIdle)
			slots := k.slots
			for range cap(slots) {
				slots <- struct{}{}
			}
			k.send("use tabs", false)
			if r, err := k.load(k.ctx, k.id); err != nil || r.Message != waitsForSlot {
				t.Fatal(r.Message, err)
			}
			then(k)
			k.send("go on", name != "it is said later")
			for range cap(slots) {
				<-slots
			}
			if heard := fmt.Sprint(k.hears("go on").Messages); !strings.Contains(heard, "do it") || !strings.Contains(heard, "use tabs") {
				t.Errorf("it heard %s", heard)
			}
			k.line()
			k.lets <- nil
			k.rests(StateIdle)
		})
	}
}

// The task comes first, also where a workspace of an older Kild has no conversation yet.
func TestHears(t *testing.T) {
	r := &record{CodingTask: CodingTask{Repository: "acme/web", BaseBranch: "next", Prompt: "do it"}, origin: &Origin{Attachment: "And this."}}
	r.hears("go on")
	r.hears("a broken \xff letter")
	var got []string
	for _, raw := range r.Messages {
		m := &aiv1.Message{}
		if err := protojson.Unmarshal(raw, m); err != nil || m.Role != "user" {
			t.Fatal(m, err)
		}
		got = append(got, ai.Text(m))
	}
	if want := []string{"Repository: acme/web\nBranch: next\n\nTask:\ndo it\n\nAnd this.", "go on", "a broken \uFFFD letter"}; !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
}

// An answer that fails ends that answer. The next one knows what was said.
func TestChatFails(t *testing.T) {
	k := newTalk(t, words("One.")...)
	k.hears("do it")
	k.send("later", false)
	k.lets <- connect.NewError(connect.CodePermissionDenied, errors.New("the key is not valid any more"))
	why := "model provider ai/fake: the key is not valid any more"
	if r := k.rests(StateIdle); !strings.Contains(r.Message, why) || chat(r.Events) != "error "+r.Message || r.FinishedAt != nil {
		t.Errorf("%s: %s", r.Message, chat(r.Events))
	}
	k.line("later")
	k.send("again", false)
	if req := k.hears("again"); len(req.Messages) != 3 || !strings.HasSuffix(ai.Text(req.Messages[0]), "do it") || ai.Text(req.Messages[1]) != "later" {
		t.Errorf("it heard %v", req.Messages)
	}
	k.lets <- nil
	if r := k.rests(StateIdle); r.Reason != "" || strings.Contains(r.Message, why) {
		t.Errorf("%q, %q", r.Reason, r.Message)
	}

	// Its time limit is one answer's, too.
	r := k.rests(StateIdle)
	r.State = StateWorking
	ctx, cancel := context.WithDeadline(k.ctx, time.Now())
	defer cancel()
	k.finish(ctx, k.env, r, ctx.Err())
	if r := k.rests(StateIdle); r.Reason != ReasonTimeout || !strings.HasPrefix(r.Message, "Stopped at its time limit (coding.task.timeout).") {
		t.Errorf("%q, %q", r.Reason, r.Message)
	}
}

// Without its checkout there is nothing to go on with.
func TestChatNeverStarted(t *testing.T) {
	k := newTalk(t)
	k.hears("do it")
	r, err := k.load(k.ctx, k.id)
	if err != nil {
		t.Fatal(err)
	}
	r.State = StateCloning
	if k.interrupt(r); r.State != StateFailed || r.FinishedAt == nil || r.Message != interrupted {
		t.Errorf("%s: %s", r.State, r.Message)
	}
	k.lets <- nil
	k.rests(StateIdle)
}

// restarts puts a new service in the place of the old one, as a restart of Kild does.
func (k *talk) restarts() *record {
	k.t.Helper()
	k.restart()
	return k.rests(StateIdle)
}

func (k *talk) restart() {
	k.Stop()
	s := New(&Service{Store: k.Store, Config: k.cfg, AI: k.AI, Sandboxes: k.Sandboxes, Sources: k.forge, Log: k.Log, Lookup: k.Lookup, Own: k.Own, Notify: k.Notify, Origin: k.Origin})
	k.t.Cleanup(s.Stop)
	s.Start(k.ctx)
	k.Service = s
}

// A restart breaks the answer off. The next one still knows the task, and the page the files that changed.
func TestChatRestart(t *testing.T) {
	k := newTalkOn(t, &played{git: func(string) string { return "M\x00a.txt\x00\x00b.txt\x00" }}, words("One.", "Two.")...)
	k.hears("do it")
	k.lets <- nil
	k.rests(StateIdle)
	k.send("more", false)
	k.hears("more")
	k.send("later", false)
	k.Stop()
	const why = "Kild restarted while the agent worked, so this answer broke off. The files are as it left them: send a message to go on."
	r := k.rests(StateIdle)
	if r.Message != why || r.Reason != ReasonInterrupted || chat(r.Events) != "text One., user more, error "+why || !slices.Equal(r.Changed, []string{"a.txt", "b.txt"}) {
		t.Errorf("%s: %s, changed %v", r.Message, chat(r.Events), r.Changed)
	}
	r.State = StateWorking // as a crash leaves it
	if err := k.save(k.ctx, r); err != nil {
		t.Fatal(err)
	}
	if r = k.restarts(); r.Message != why || len(r.Changed) != 2 {
		t.Errorf("%s: %s, changed %v", r.State, r.Message, r.Changed)
	}
	k.line("later")
	k.send("go on", false)
	if req := k.hears("go on"); !strings.HasSuffix(ai.Text(req.Messages[0]), "do it") || ai.Text(req.Messages[len(req.Messages)-2]) != "later" {
		t.Errorf("it heard %v", req.Messages)
	}
	k.line()
	k.lets <- nil
	k.rests(StateIdle)
}

// Stopped in the moment it begins, an answer ends as well: else the workspace works for ever, and nobody does.
func TestChatStopAsItBegins(t *testing.T) {
	k := newTalk(t, words("One.")...)
	k.hears("do it")
	k.lets <- nil
	r := k.rests(StateIdle)
	r.State = StateWorking
	if err := k.save(k.ctx, r); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancelCause(k.ctx)
	stop(errStopped)
	k.work(ctx, k.env, k.id)
	if r := k.rests(StateIdle); r.Message != "Stopped." || chat(r.Events) != "text One., note Stopped." {
		t.Errorf("%s: %s", r.Message, chat(r.Events))
	}
}

// Why a host is not reached is said at every message, also after a restart.
func TestChatEgressNote(t *testing.T) {
	try := aifake.Turn{ToolCalls: []aifake.ToolCall{call("run", map[string]string{"command": "cat Failed to connect to evil.example port 443: Connection refused"})}}
	b := newBench(t, try, aifake.Turn{Text: "Blocked."}, try, aifake.Turn{Text: "Blocked again."})
	b.set("coding.access.mode", "never")
	task, err := b.Submit(b.ctx, b.env, "usr_test", NewTask{Prompt: "do it", Repository: "acme/web"})
	if err != nil {
		t.Fatal(err)
	}
	k := &talk{bench: b, id: task.ID}
	for n := 1; n <= 2; n++ {
		if r := k.rests(StateIdle); strings.Count(b.transcript(task.ID), "may not reach evil.example") != n {
			t.Errorf("message %d: %s\n%s", n, r.Message, b.transcript(task.ID))
		}
		if n == 1 {
			k.send("try again", false)
		}
	}
}

// A pull request that does not open leaves the workspace as it was.
func TestChatPropose(t *testing.T) {
	k := newTalk(t, write("a.txt", "a"), aifake.Turn{Text: "Done."})
	k.hears("do it")
	k.lets <- nil
	k.lets <- nil
	k.rests(StateIdle)
	propose := func(err error) {
		t.Helper()
		k.forge.mu.Lock()
		k.forge.err = err
		k.forge.mu.Unlock()
		if _, err := k.Propose(k.ctx, k.env, k.id); err != nil {
			t.Fatal(err)
		}
	}
	propose(errors.New("the forge is away"))
	if r := k.rests(StateIdle); !strings.HasPrefix(r.Message, "g/forge could not open the pull request: ") || !strings.HasSuffix(chat(r.Events), "error "+r.Message) || r.Events[len(r.Events)-1].Code != CodeNotOpened {
		t.Errorf("%s: %s", r.Message, chat(r.Events))
	}
	propose(nil)
	if r := k.rests(StateDone); r.PR == nil || r.FinishedAt == nil {
		t.Errorf("%+v", r.CodingTask)
	}
}

// What is no file cannot be in a pull request, and the message says what to do about it.
func TestProposeNoFile(t *testing.T) {
	for is, want := range map[string]string{
		"link":     "lib is a link that leads to no file, and a pull request from Kild has only files in it. Have the agent put files there or remove it, then try again",
		"folder":   "lib is a folder with a git repository of its own, and a pull request from Kild has only files in it. Have the agent put files there or remove it, then try again",
		"$(id) or": "could not read lib from the sandbox: Can't do that here: /workspace/lib cannot be read",
	} {
		k := newTalkOn(t, &played{git: func(string) string { return "M\x00lib\x00\x00" }, noFile: is}, aifake.Turn{Text: "Done."})
		k.hears("do it")
		k.lets <- nil
		k.rests(StateIdle)
		if _, err := k.Propose(k.ctx, k.env, k.id); err != nil {
			t.Fatal(err)
		}
		if r := k.rests(StateIdle); r.Message != want {
			t.Errorf("%s: %s", is, r.Message)
		}
	}
}

// A workspace that rested wakes for a message, and for its pull request.
func TestChatRested(t *testing.T) {
	k := newTalk(t, write("a.txt", "a"), aifake.Turn{Text: "Done."}, aifake.Turn{Text: "Still here."})
	k.hears("do it")
	k.lets <- nil
	k.lets <- nil
	rest := func() {
		t.Helper()
		if sb, err := k.Sandboxes.Pause(k.ctx, k.rests(StateIdle).SandboxID); err != nil || sb.State != sandbox.StatePaused {
			t.Fatalf("%+v, %v", sb, err)
		}
		for len(k.asked) > 0 { // what came after the last question
			<-k.asked
		}
	}
	rest()
	k.send("are you there?", false)
	k.hears("are you there?")
	k.lets <- nil
	rest()
	if _, err := k.Propose(k.ctx, k.env, k.id); err != nil {
		t.Fatal(err)
	}
	if r := k.rests(StateDone); r.PR == nil || strings.Contains(chat(r.Events), "error ") {
		t.Errorf("%s: %s", r.Message, chat(r.Events))
	}
}

// Without its sandbox a workspace is over, and says so.
func TestChatGone(t *testing.T) {
	for name, next := range map[string]func(k *talk) error{
		"a message":      func(k *talk) error { _, err := k.Send(k.ctx, k.env, k.id, "go on", false); return err },
		"a pull request": func(k *talk) error { _, err := k.Propose(k.ctx, k.env, k.id); return err },
	} {
		t.Run(name, func(t *testing.T) {
			k := newTalk(t, words("One.")...)
			k.hears("do it")
			k.lets <- nil
			if err := k.Sandboxes.Delete(k.ctx, k.rests(StateIdle).SandboxID); err != nil {
				t.Fatal(err)
			}
			if err := next(k); err != nil {
				t.Fatal(err)
			}
			r := k.rests(StateFailed)
			if r.Message != "the sandbox of this task was deleted, and its files with it (by somebody, by its timeout, see sandbox.timeout_action, or after sandbox.paused_retention): start the task again" || r.FinishedAt == nil || !strings.HasSuffix(chat(r.Events), "error "+r.Message) {
				t.Errorf("%s: %s", r.Message, chat(r.Events))
			}
			if _, err := k.Send(k.ctx, k.env, k.id, "again", false); !errors.Is(err, store.ErrConflict) {
				t.Errorf("a message after its end: %v", err)
			}
		})
	}
}

// A cancel ends the workspace with all that waits in it.
func TestChatCancel(t *testing.T) {
	k := newTalk(t, words("One.")...)
	k.hears("do it")
	k.send("later", false)
	if _, err := k.Cancel(k.ctx, k.id); err != nil {
		t.Fatal(err)
	}
	k.rests(StateCancelled)
	if len(k.asked) != 0 {
		t.Error("the agent went on")
	}
	if err := k.Delete(k.ctx, k.id); err != nil {
		t.Fatal(err)
	}
	k.line() // it went with the task
}

func TestChatRefuses(t *testing.T) {
	k := newTalk(t, words("One.")...)
	k.set("coding.queue.max", 2)
	k.hears("do it")
	no := func(kind error, says string, err error) {
		t.Helper()
		if !errors.Is(err, kind) || !strings.Contains(err.Error(), says) {
			t.Errorf("%v; want %q", err, says)
		}
	}
	send := func(text string) error { _, err := k.Send(k.ctx, k.env, k.id, text, false); return err }
	stop := func() error { _, err := k.StopAnswer(k.ctx, k.id); return err }
	no(store.ErrInvalid, "the message is empty", send(" \n"))
	k.send("b", false)
	k.send("c", false)
	no(store.ErrConflict, "2 messages wait already, as many as may (coding.queue.max)", send("d"))
	b := k.line("b", "c")[0].ID
	if err := k.DropMessage(k.ctx, k.id, b); err != nil {
		t.Fatal(err)
	}
	k.line("c")
	no(store.ErrNotFound, "that message does not wait any more", k.DropMessage(k.ctx, k.id, b))

	// The other states, as they are stored.
	is := func(state string, headless bool) {
		t.Helper()
		r, err := k.load(k.ctx, k.id)
		if err == nil {
			r.State, r.Headless = state, headless
			err = k.save(k.ctx, r)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	is(StateProposing, false)
	no(store.ErrConflict, "the workspace's pull request is being opened", send("d"))
	no(store.ErrConflict, "the workspace is proposing, and only an agent at work can be stopped", stop())
	is(StateDone, false)
	no(store.ErrConflict, "the workspace is done, so it takes no more messages", send("d"))
	is(StateWorking, true)
	no(store.ErrInvalid, "a headless task takes no messages", send("d"))
	no(store.ErrInvalid, "a headless task cannot go on after a stop", stop())
	is(StateCloning, false)
	k.send("before it starts", true) // and there is nothing to stop yet
	if err := k.DropMessage(k.ctx, k.id, k.line("c", "before it starts")[1].ID); err != nil {
		t.Fatal(err)
	}
	k.lets <- nil
	k.hears("c")
	k.lets <- nil
	k.rests(StateIdle)
}

// Messages that arrive while the agent works, and while its answers end, are each read once.
func TestChatRace(t *testing.T) {
	k := newTalk(t, write("a.txt", "a"), write("b.txt", "b"), write("c.txt", "c"), aifake.Turn{Text: "Done."})
	k.hears("do it")
	close(k.lets)
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			if _, err := k.Send(k.ctx, k.env, k.id, fmt.Sprintf("message %d.", i), false); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	r := k.rests(StateIdle)
	k.line()
	got := chat(r.Events)
	for i := range 12 {
		if n := strings.Count(got, fmt.Sprintf("user message %d.", i)); n != 1 {
			t.Errorf("message %d is there %d times", i, n)
		}
	}
	if last := r.Events[len(r.Events)-2]; last.Type != "text" { // then its turn
		t.Errorf("the last one got no answer: %s", got)
	}
}

// A long conversation loses what was done before what was said, and the answers before the questions.
func TestTrim(t *testing.T) {
	var events []ai.LoopEvent
	for _, w := range strings.Fields("look +1 =1 done . >more +2 =2 also .") {
		e := ai.LoopEvent{Type: "text", Text: w}
		switch w[0] {
		case '+':
			e = ai.LoopEvent{Type: "tool_call", ToolID: w[1:], Text: w}
		case '=':
			e = ai.LoopEvent{Type: "tool_result", ToolID: w[1:], Text: w}
		case '.':
			e = ai.LoopEvent{Type: "turn", Text: w}
		case '>':
			e = ai.LoopEvent{Type: "user", Text: w}
		}
		events = append(events, e)
	}
	for most, want := range map[int]string{
		20: "look +1 =1 done . >more +2 =2 also .",
		8:  "look done . >more +2 =2 also .",
		4:  "look done >more also",
		2:  ">more also",
		1:  ">more",
	} {
		var got []string
		for _, e := range trim(events, most) {
			got = append(got, e.Text)
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%d: %q, want %q", most, got, want)
		}
	}
	if events[1].Text != "+1" {
		t.Error("it changed what it was given")
	}
}
