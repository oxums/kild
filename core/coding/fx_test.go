package coding

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/coding/fxlink"
	"github.com/lu2000luk/kild/core/store"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	aifake "github.com/lu2000luk/kild/plugins/ai/fake"
)

// fxBench is a coding service whose sandboxes run their commands here, with fx where its installer puts it.
type fxBench struct {
	*bench
	home, work string
	node       *httptest.Server // the backend that the sandboxes are on

	mu     sync.Mutex
	asked  []*aiv1.StreamRequest // what the model was sent
	refuse func(n int) error     // instead of the nth answer
}

// fxs are the programs that a test of the whole way runs with: the small one
// of these tests (""), and the real ones that KILD_TEST_FX names.
func fxs() []string {
	return append([]string{""}, strings.Fields(os.Getenv("KILD_TEST_FX"))...)
}

func newFxBench(t *testing.T, fx string, turns ...aifake.Turn) *fxBench {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("a sandbox's commands run on this computer, which takes Linux")
	}
	dir := t.TempDir()
	b := &fxBench{home: filepath.Join(dir, "home"), work: filepath.Join(dir, "workspace")}
	if fx == "" {
		fx, _ = os.Executable()
	}
	bin := filepath.Join(b.home, ".local", "bin")
	if err := errors.Join(os.MkdirAll(bin, 0o755), os.Symlink(fx, filepath.Join(bin, "fx"))); err != nil {
		t.Fatal(err)
	}
	node, client := newNode(t, &machine{env: []string{"HOME=" + b.home, "PATH=/usr/local/bin:/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "LANG=C.UTF-8",
		"GORACE=atexit_sleep_ms=0"}}) // each program here is this test, and would sleep for a second as it ends
	b.node, b.bench = node, newBench(t, turns...)
	b.parts.machine = client
	repo := filepath.Join(dir, "repo")
	b.sh(`git init -q -b main "$0" && cd "$0" && echo hello >README.md && mkdir old && echo x >old/gone.txt && git add . && git -c user.name=t -c user.email=t@example.org commit -q -m first`, repo)
	b.forge.url = "file://" + repo
	for k, v := range map[string]any{"coding.workdir": b.work, "coding.fx.stop_grace": 1000, "coding.fx.link_timeout": 10_000} {
		b.everywhere(k, v)
	}
	hook := func(w http.ResponseWriter, r *http.Request) bool {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		req := &aiv1.StreamRequest{}
		if err := proto.Unmarshal(body[min(5, len(body)):], req); err != nil {
			t.Error(err)
		}
		b.mu.Lock()
		b.asked = append(b.asked, req)
		n, refuse := len(b.asked), b.refuse
		b.mu.Unlock()
		if refuse != nil {
			if err := refuse(n); err != nil {
				if off := (breaksOff{}); errors.As(err, &off) {
					off.write(w)
				} else {
					_ = connect.NewErrorWriter().Write(w, r, err)
				}
				return false
			}
		}
		return true
	}
	b.model.Store(&hook)
	return b
}

// breaksOff is a provider that fails in the middle of an answer, after these words.
type breaksOff struct{ words string }

func (breaksOff) Error() string { return "it breaks off" }

func (b breaksOff) write(w http.ResponseWriter) {
	text, _ := proto.Marshal(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_Text{Text: &aiv1.TextDelta{Text: b.words}}})
	w.Header().Set("Content-Type", "application/connect+proto")
	for flags, part := range map[byte][]byte{0: text} {
		_, _ = w.Write(append(binary.BigEndian.AppendUint32([]byte{flags}, uint32(len(part))), part...)) //nolint:gosec // small
	}
	end := []byte(`{"error":{"code":"unavailable","message":"the connection broke"}}`)
	_, _ = w.Write(append(binary.BigEndian.AppendUint32([]byte{2}, uint32(len(end))), end...))
}

func (b *fxBench) sh(line string, args ...string) string {
	b.t.Helper()
	c := exec.Command("/bin/sh", append([]string{"-c", line}, args...)...)
	out, err := c.CombinedOutput()
	if err != nil {
		b.t.Fatalf("%s: %v: %s", line, err, out)
	}
	return string(out)
}

func (b *fxBench) requests() []*aiv1.StreamRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.asked)
}

func (b *fxBench) fails(refuse func(n int) error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refuse = refuse
}

// submit starts a task that no automation started.
func (b *fxBench) submit(headless bool) string {
	b.t.Helper()
	t, err := b.Submit(b.ctx, b.env, "usr_test", NewTask{Prompt: "do it", Repository: "acme/web", Headless: headless})
	if err != nil {
		b.t.Fatal(err)
	}
	return t.ID
}

// rests waits until nobody works on a task, whatever became of it.
func (b *fxBench) rests(id string) *record {
	b.t.Helper()
	b.until("the task ends", func() bool {
		r, err := b.load(b.ctx, id)
		return !b.AtWork(id) && (err != nil || r.State != StateQueued && r.State != StateWorking)
	})
	r, err := b.load(b.ctx, id)
	if err != nil {
		b.t.Fatal(err)
	}
	return r
}

func (b *fxBench) say(id, text string) {
	b.t.Helper()
	if _, err := b.Send(b.ctx, b.env, id, text, false); err != nil {
		b.t.Fatal(err)
	}
}

// line checks what the agent has not read.
func (b *fxBench) line(id string, want ...string) []QueuedMessage {
	b.t.Helper()
	q, err := b.Queue(b.ctx, id)
	var got []string
	for _, m := range q {
		got = append(got, m.Text)
	}
	if err != nil || !slices.Equal(got, want) {
		b.t.Fatalf("in line: %q, %v; want %q", got, err, want)
	}
	return q
}

func (b *fxBench) until(what string, ok func() bool) {
	b.t.Helper()
	for deadline := time.Now().Add(40 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			b.t.Fatalf("not in time: %s", what)
		}
	}
}

// pids waits for a file with process ids in the checkout.
func (b *fxBench) pids(name string, n int) []string {
	b.t.Helper()
	var ids []string
	b.until(name+" is written", func() bool {
		raw, _ := os.ReadFile(filepath.Join(b.work, name))
		ids = strings.Fields(string(raw))
		return len(ids) >= n
	})
	return ids
}

func (b *fxBench) gone(ids []string) {
	b.t.Helper()
	b.until("its processes are gone", func() bool {
		return !slices.ContainsFunc(ids, func(id string) bool {
			stat, err := os.ReadFile("/proc/" + id + "/stat")
			return err == nil && !strings.Contains(string(stat), ") Z ") // a zombie waits for its parent only
		})
	})
}

func shell(command string) aifake.ToolCall {
	return call("shell", map[string]string{"action": "run", "command": command})
}

func calls(c ...aifake.ToolCall) aifake.Turn { return aifake.Turn{ToolCalls: c} }

// story is a transcript in short: what happened, one a line.
func outline(evs []ai.LoopEvent) string {
	var sb strings.Builder
	for _, e := range evs {
		_, _ = fmt.Fprintf(&sb, "%s %s %v %s%s\n", e.Type, e.Tool, e.IsError, e.Text, e.Result)
	}
	return sb.String()
}

var anyToken = regexp.MustCompile(`kfx_[A-Z2-7]{26}`)

// A task from its start to its pull request, with a command that fails, one that shows the token and one that commits.
func TestFxDoesTheWork(t *testing.T) {
	for _, fx := range fxs() {
		t.Run(filepath.Base(filepath.Dir(fx)), func(t *testing.T) {
			b := newFxBench(t, fx,
				aifake.Turn{Text: "Let me look.", ToolCalls: []aifake.ToolCall{shell("cat README.md; env | grep kfx_ >leak.txt; env | grep kfx_")}},
				calls(call("write_file", map[string]string{"path": "docs/new.txt", "content": "new\n"})),
				calls(shell("echo broken >&2; exit 7")),
				calls(shell("git rm -q old/gone.txt && echo more >>README.md && git add . && git -c user.name=t -c user.email=t@example.org commit -q -m mine; echo rest >rest.txt")),
				aifake.Turn{Text: "Added docs/new.txt."})
			task := b.start(Origin{})
			if task.State != StateDone || !strings.HasPrefix(task.Agent, "fx 0.0.2") {
				t.Fatalf("%s by %s: %s\n%s", task.State, task.Agent, task.Message, b.transcript(task.ID))
			}
			pr := b.forge.opened()[0]
			files := map[string]string{}
			for _, f := range pr.Files {
				files[f.Path] = string(f.Content)
				if f.Deleted {
					files[f.Path] = "deleted"
				}
			}
			want := map[string]string{"README.md": "hello\nmore\n", "docs/new.txt": "new\n", "rest.txt": "rest\n", "old/gone.txt": "deleted", "leak.txt": "KILD_FX_TOKEN=[token]\n"}
			if fmt.Sprint(files) != fmt.Sprint(want) || !slices.Equal(task.Changed, []string{"README.md", "docs/new.txt", "leak.txt", "old/gone.txt", "rest.txt"}) {
				t.Errorf("files %v, changed %v", files, task.Changed)
			}
			if !strings.Contains(pr.Body, "Added docs/new.txt.") {
				t.Errorf("body %q", pr.Body)
			}
			// The page looks as it does with Kild's own agent.
			_, evs, err := b.Get(b.ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			got := outline(evs)
			for _, s := range []string{"text  false Let me look.\ntool_call shell", "tool_result shell false", "hello", "KILD_FX_TOKEN=[token]", "tool_call write_file", "tool_result shell true exit 7\nbroken\n", "text  false Added docs/new.txt."} {
				if !strings.Contains(got, s) {
					t.Errorf("no %q in\n%s", s, got)
				}
			}
			if n, m := strings.Count(got, "tool_call "), strings.Count(got, "tool_result "); n != 4 || m != 4 || strings.Count(got, "turn ") != 5 || strings.Contains(got, "note") {
				t.Errorf("%d calls, %d results in\n%s", n, m, got)
			}
			if task.Usage == nil || task.Usage.Input == 0 || task.Usage.Output == 0 {
				t.Errorf("usage %+v", task.Usage)
			}
			// The rules reach the model, and the token reaches nobody.
			raw, _ := b.Store.GetRecord(b.ctx, RecordKind, task.ID)
			if anyToken.Match(raw.Data) {
				t.Error("the token is in the record")
			}
			for _, r := range b.requests() {
				if !strings.HasSuffix(r.System, fmt.Sprintf(systemFx, "10m0s")+systemAutomation+systemAccess) || anyToken.MatchString(r.String()) {
					t.Errorf("system prompt %q", tail(r.System, 300))
				}
			}
			if left := b.sh(`grep -rl kfx_ "$0" || true`, filepath.Join(b.home, ".kild-fx", "home", "settings.json")); left != "" {
				t.Errorf("the token is on the disk: %s", left)
			}
		})
	}
}

// The next message goes on with fx's session, and with a summary when that is gone.
func TestFxFollowUp(t *testing.T) {
	for _, fx := range fxs() {
		t.Run(filepath.Base(filepath.Dir(fx)), func(t *testing.T) {
			b := newFxBench(t, fx, calls(shell("echo one >one.txt; echo MARK-1")), aifake.Turn{Text: "Made one."}, calls(shell("echo two >two.txt")), aifake.Turn{Text: "Made two."})
			id := b.submit(false)
			first := b.rests(id)
			if first.State != StateIdle || first.Session == "" || lastText(first) != "Made one." {
				t.Fatalf("%s, session %q: %s\n%s", first.State, first.Session, first.Message, b.transcript(id))
			}
			b.say(id, "and two")
			second := b.rests(id)
			if second.State != StateIdle || second.Session != first.Session || lastText(second) != "Made two." || !slices.Equal(second.Changed, []string{"one.txt", "two.txt"}) {
				t.Fatalf("%s, session %q, changed %v: %s\n%s", second.State, second.Session, second.Changed, second.Message, b.transcript(id))
			}
			if last := fmt.Sprint(b.requests()[len(b.requests())-1].Messages); !strings.Contains(last, "MARK-1") || !strings.Contains(last, "and two") {
				t.Errorf("the session did not go on: %s", last)
			}
			asked := len(b.requests())
			b.say(id, "/rename Two files") // from 0.0.21 on fx does that without the model
			if r := b.rests(id); r.State != StateIdle || r.Session != first.Session || strings.Contains(outline(r.Events), "note") || !strings.HasPrefix(r.Message, "Waiting for your next message") {
				t.Errorf("%s, session %q: %s\n%s", r.State, r.Session, r.Message, b.transcript(id))
			}
			if n := len(b.requests()) - asked; n != 0 && !strings.Contains(fx, "0.0.20") {
				t.Errorf("/rename asked the model %d times", n)
			}
			if err := os.RemoveAll(filepath.Join(b.home, ".kild-fx", "home")); err != nil {
				t.Fatal(err)
			}
			before := len(b.requests())
			b.say(id, "and three")
			third := b.rests(id)
			if third.State != StateIdle || third.Session == first.Session || third.Session == "" {
				t.Fatalf("%s, session %q: %s\n%s", third.State, third.Session, third.Message, b.transcript(id))
			}
			said := fmt.Sprint(b.requests()[before].Messages)
			for _, s := range []string{"You go on with work that began before", "do it", "Made one.", "and two", "Made two.", "and three"} {
				if !strings.Contains(said, s) {
					t.Errorf("the summary lacks %q: %s", s, said)
				}
			}
			if !strings.Contains(outline(third.Events), "note  false fx could not go on with its session, so a new one starts with a summary: ") {
				t.Errorf("transcript\n%s", outline(third.Events))
			}
		})
	}
}

// waits is a command that runs until the test makes the file go.
func waits(also string) aifake.Turn {
	return calls(shell("echo $$ >>pids; until [ -e go ]; do sleep 0.05; done; rm go; " + also))
}

// What the user says while fx works is read at its next step, or right after its last one. fx gives back what it has not read.
func TestFxSteer(t *testing.T) {
	for _, fx := range fxs() {
		t.Run(filepath.Base(filepath.Dir(fx)), func(t *testing.T) {
			b := newFxBench(t, fx, waits("echo one >one.txt"), waits("echo two >two.txt"), aifake.Turn{Text: "Made two files."}, aifake.Turn{Text: "And the docs."}, aifake.Turn{Text: "Still here."})
			id := b.submit(false)
			b.pids("pids", 1)
			b.say(id, "use tabs\n\nand no spaces")
			b.say(id, "make it blue")
			b.say(id, "and round")
			q := b.line(id, "use tabs\n\nand no spaces", "make it blue", "and round")
			if err := b.DropMessage(b.ctx, id, q[1].ID); err != nil {
				t.Fatal(err)
			}
			b.line(id, "use tabs\n\nand no spaces", "and round")
			b.fails(func(n int) error {
				if n == 3 { // its last answer is on its way
					b.say(id, "and the docs")
				}
				return nil
			})
			asks := b.flip(id) // what it asks next waits for this
			f := b.at(id).fx
			b.sh(`touch "$0"`, filepath.Join(b.work, "go"))
			b.until("fx says that its step has them", func() bool {
				f.mu.Lock()
				defer f.mu.Unlock()
				return !slices.ContainsFunc(f.steers, func(m *steer) bool { return !m.taken })
			})
			asks()
			b.pids("pids", 2)
			b.line(id)
			if err := b.DropMessage(b.ctx, id, q[0].ID); err == nil || !strings.Contains(err.Error(), "the agent has it already") {
				t.Errorf("a message that was read: %v", err)
			}
			b.sh(`touch "$0"`, filepath.Join(b.work, "go"))
			r := b.rests(id)
			b.line(id)
			got := outline(r.Events)
			parts := []string{"tool_result shell false exit 0\n", "user  false use tabs\n\nand no spaces\n", "user  false and round\n", "tool_call shell", "tool_result shell false exit 0\n", "text  false Made two files.\n", "user  false and the docs\n", "text  false And the docs.\n"}
			for rest, i := got, 0; i < len(parts); i++ {
				_, after, ok := strings.Cut(rest, parts[i])
				if rest = after; !ok {
					t.Errorf("no %q behind what comes before it in\n%s", parts[i], got)
					break
				}
			}
			if r.State != StateIdle || r.Session == "" || strings.Count(got, "user ") != 3 || strings.Contains(got, "note ") || !slices.Equal(r.Changed, []string{"one.txt", "pids", "two.txt"}) {
				t.Errorf("%s, session %q, changed %v: %s\n%s", r.State, r.Session, r.Changed, r.Message, got)
			}
			asked := b.requests()
			for i, has := range []int{0, 2, 2, 3} { // how many of the messages stand in each request
				said, n := fmt.Sprint(asked[i].Messages), 0
				for _, text := range []string{`use tabs\n\nand no spaces`, "and round", "and the docs"} {
					n += strings.Count(said, text)
				}
				if n != has || strings.Contains(said, "make it blue") {
					t.Errorf("%d messages in request %d: %s", n, i+1, said)
				}
			}
			if len(asked) != 4 || len(r.Messages) != 6 || r.Heard != 6 { // the task, two messages, an answer, a message, an answer
				t.Errorf("%d requests; %d messages are kept, and fx has heard %d", len(asked), len(r.Messages), r.Heard)
			}
			b.say(id, "are you there?")
			if r = b.rests(id); r.Session == "" || lastText(r) != "Still here." || strings.Contains(fmt.Sprint(b.requests()[4].Messages), "This got no answer yet") {
				t.Errorf("session %q: %s\n%s", r.Session, r.Message, outline(r.Events))
			}
		})
	}
}

// A stop leaves in line what fx has not read. The next message goes on with that.
func TestFxSteerStop(t *testing.T) {
	for _, fx := range fxs() {
		t.Run(filepath.Base(filepath.Dir(fx)), func(t *testing.T) {
			b := newFxBench(t, fx, waits("true"), aifake.Turn{Text: "Tabs it is."}, aifake.Turn{Text: "Tabs it is."})
			id := b.submit(false)
			b.pids("pids", 1)
			b.say(id, "use tabs")
			if _, err := b.StopAnswer(b.ctx, id); err != nil {
				t.Fatal(err)
			}
			b.rests(id)
			b.line(id, "use tabs")
			before := len(b.requests())
			b.say(id, "go on")
			r := b.rests(id)
			b.line(id)
			if got := outline(r.Events); lastText(r) != "Tabs it is." || !strings.Contains(got, "note  false Stopped.\nuser  false use tabs\nuser  false go on\n") {
				t.Errorf("%s: %s\n%s", r.State, r.Message, got)
			}
			if said := fmt.Sprint(b.requests()[before].Messages); strings.Count(said, "use tabs") != 1 || strings.Index(said, "use tabs") > strings.LastIndex(said, "go on") {
				t.Errorf("it heard %s", said)
			}
		})
	}
}

// fx learns what it missed: a message that failed before the model had it, and what Kild's own agent did since.
func TestFxCatchesUp(t *testing.T) {
	for _, fx := range fxs() {
		t.Run(filepath.Base(filepath.Dir(fx)), func(t *testing.T) {
			two, three := calls(shell("echo two >two.txt")), aifake.Turn{Text: "Three."}
			b := newFxBench(t, fx, aifake.Turn{Text: "One."}, two, two, three, three) // fx puts words of its own where an answer broke off, and the model counts them
			id := b.submit(false)
			first := b.rests(id)
			say := func(text string, refuse func(n int) error) (*record, string) {
				t.Helper()
				before := len(b.requests())
				b.fails(func(n int) error {
					if refuse != nil {
						return refuse(n - before)
					}
					return nil
				})
				b.say(id, text)
				r, asked := b.rests(id), b.requests()[before:]
				if len(asked) == 0 {
					t.Fatalf("nobody asked the model: %s", r.Message)
				}
				return r, fmt.Sprint(asked[0].Messages)
			}
			refused := connect.NewError(connect.CodePermissionDenied, errors.New("the key is not valid any more"))
			const missing = "This got no answer yet:"
			say("and two", func(int) error { return refused })
			if r, heard := say("try again", func(n int) error { // it answers once, and is refused after that
				if n > 1 {
					return refused
				}
				return nil
			}); r.Session != first.Session || strings.Count(heard, missing) != 1 || !strings.Contains(heard, "and two") || !strings.Contains(heard, "try again") {
				t.Errorf("session %q after %q: %s", r.Session, first.Session, heard)
			}
			if r, heard := say("and now?", nil); r.Session != first.Session || strings.Contains(heard, `The user says now:\nand now?`) || !strings.Contains(heard, "try again") || lastText(r) != "Three." {
				t.Errorf("session %q after %q, it says %q: %s", r.Session, first.Session, lastText(r), heard)
			}
			b.set("coding.agent", "kild")
			if r, _ := say("do this yourself", nil); r.Agent != "kild" || !strings.HasPrefix(r.Message, "Waiting for your next message") {
				t.Errorf("%s: %s", r.Agent, r.Message)
			}
			b.set("coding.agent", "auto")
			r, heard := say("and fx again", nil)
			if r.Session == first.Session || !strings.Contains(heard, "You go on with work that began before") || !strings.Contains(heard, "do this yourself") {
				t.Errorf("session %q after %q: %s", r.Session, first.Session, heard)
			}
			if got := outline(r.Events); !strings.Contains(got, "note  false fx could not go on with its session, so a new one starts with a summary: Kild's own agent answered in between") {
				t.Errorf("transcript\n%s", got)
			}
		})
	}
}

func TestMissed(t *testing.T) {
	a := &aiv1.Message{Role: "assistant", Content: []*aiv1.Block{{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: "yes"}}}
	msgs := []*aiv1.Message{ai.UserText("one"), a, ai.UserText("two"), ai.UserText("three"), ai.UserText("now")}
	for heard, want := range map[int]string{2: "This got no answer yet:\ntwo\n\nthree\n\nThe user says now:\n", 3: "This got no answer yet:\nthree\n\nThe user says now:\n", 4: "", 9: ""} {
		if got, ok := missed(msgs, heard); got != want || !ok {
			t.Errorf("%d heard: %q, %v", heard, got, ok)
		}
	}
	if got, ok := missed(msgs, 1); ok {
		t.Errorf("somebody else answered since: %q", got)
	}
	if got, ok := missed(msgs[:1], 0); got != "" || !ok {
		t.Errorf("the first message: %q, %v", got, ok)
	}
}

// Cancel ends fx and everything that it started, also what left its session.
func TestFxCancel(t *testing.T) {
	for _, fx := range fxs() {
		for _, deaf := range []bool{false, true} {
			if deaf && fx != "" {
				continue
			}
			t.Run(fmt.Sprintf("%s, deaf %v", filepath.Base(filepath.Dir(fx)), deaf), func(t *testing.T) {
				work := calls(shell(`sleep 300 & echo $! >>pids; setsid sh -c 'echo $$ >>pids; exec sleep 300' >/dev/null 2>&1 & echo $$ >>pids; sleep 300`))
				turns := []aifake.Turn{work}
				if deaf {
					turns = []aifake.Turn{calls(call("deaf", nil)), work}
				}
				b := newFxBench(t, fx, turns...)
				id := b.submit(true)
				ids := b.pids("pids", 3)
				from := time.Now()
				if _, err := b.Cancel(b.ctx, id); err != nil {
					t.Fatal(err)
				}
				r := b.rests(id)
				b.gone(ids)
				if took := time.Since(from); took > 15*time.Second {
					t.Errorf("it took %s", took)
				}
				if got := outline(r.Events); r.State != StateCancelled || !strings.Contains(got, "tool_result shell true") {
					t.Errorf("%s: %s\n%s", r.State, r.Message, got)
				}
			})
		}
	}
}

// Stop ends fx's answer with all that it runs, and the next message goes on with its session.
func TestFxStop(t *testing.T) {
	for _, fx := range fxs() {
		t.Run(filepath.Base(filepath.Dir(fx)), func(t *testing.T) {
			b := newFxBench(t, fx, calls(shell("echo half >half.txt; echo $$ >pids; sleep 300")), aifake.Turn{Text: "Made the rest."}, aifake.Turn{Text: "Made the rest."}) // fx itself may answer the stop
			id := b.submit(false)
			ids := b.pids("pids", 1)
			if _, err := b.StopAnswer(b.ctx, id); err != nil {
				t.Fatal(err)
			}
			first := b.rests(id)
			b.gone(ids)
			if first.State != StateIdle || first.Message != "Stopped." || !slices.Equal(first.Changed, []string{"half.txt", "pids"}) || first.Events[len(first.Events)-1].Code != CodeStopped {
				t.Errorf("%s, changed %v: %s\n%s", first.State, first.Changed, first.Message, outline(first.Events))
			}
			b.say(id, "go on")
			r := b.rests(id)
			if got := outline(r.Events); r.State != StateIdle || r.Session != first.Session || r.Session == "" || lastText(r) != "Made the rest." || strings.Contains(got, "error ") {
				t.Errorf("%s, session %q after %q: %s\n%s", r.State, r.Session, first.Session, r.Message, got)
			}
			if last := fmt.Sprint(b.requests()[len(b.requests())-1].Messages); !strings.Contains(last, "do it") || !strings.Contains(last, "half.txt") || !strings.Contains(last, "go on") {
				t.Errorf("the session did not go on: %s", last)
			}
		})
	}
}

// A stop ends the command of Kild's own agent too, with all that it started.
func TestStopOfKildsAgent(t *testing.T) {
	b := newFxBench(t, "", calls(call("run", map[string]string{"command": "sleep 300 & echo $! $$ >pids; sleep 300"})))
	b.set("coding.agent", "kild")
	id := b.submit(false)
	ids := b.pids("pids", 2)
	if _, err := b.StopAnswer(b.ctx, id); err != nil {
		t.Fatal(err)
	}
	if r := b.rests(id); r.State != StateIdle || r.Agent != "kild" {
		t.Errorf("%s by %s: %s", r.State, r.Agent, r.Message)
	}
	b.gone(ids)
}

// What the provider says decides: refused is the end, away and an answer that breaks off are asked again.
func TestFxModelFails(t *testing.T) {
	for _, fx := range fxs() {
		t.Run(filepath.Base(filepath.Dir(fx)), func(t *testing.T) {
			b := newFxBench(t, fx, calls(shell("echo one >one.txt")), aifake.Turn{Text: "Made one."}, aifake.Turn{Text: "Made one."}) // it may send the words before the break
			away := connect.NewError(connect.CodeUnavailable, errors.New("the model is overloaded"))
			b.fails(func(n int) error {
				switch n {
				case 1, 4:
					return away
				case 3:
					return breaksOff{"I was ab"}
				}
				return nil
			})
			if r := b.rests(b.submit(false)); r.State != StateIdle || lastText(r) != "Made one." || !strings.Contains(outline(r.Events), "note  false The model did not answer, so it is asked again. model provider ai/fake: the model is overloaded") ||
				!strings.Contains(outline(r.Events), "I was ab\nnote  false The model broke off its answer, so it is asked again. model provider ai/fake: the connection broke") {
				t.Errorf("%s: %s\n%s", r.State, r.Message, outline(r.Events))
			}
			b.sh(`rm -r "$0"`, b.work) // a sandbox of its own
			b.set("coding.fx.retry_for", 2000)
			b.fails(func(int) error { return away })
			if r := b.rests(b.submit(false)); r.State != StateIdle || r.Message != "model provider ai/fake: the model is overloaded. It was asked again for 2s (coding.fx.retry_for)" {
				t.Errorf("%s: %s\n%s", r.State, r.Message, outline(r.Events))
			}
			b.sh(`rm -r "$0"`, b.work)
			b.fails(func(int) error {
				return connect.NewError(connect.CodePermissionDenied, errors.New("the key is not valid any more"))
			})
			from, id := time.Now(), b.submit(false)
			if r := b.rests(id); r.State != StateIdle || !strings.Contains(r.Message, "model provider ai/fake: the key is not valid any more") || !strings.Contains(outline(r.Events), "error  false "+r.Message) || time.Since(from) > 30*time.Second {
				t.Errorf("%s after %s: %s", r.State, time.Since(from), r.Message)
			}
			before := len(b.requests())
			b.fails(func(int) error { return nil })
			b.say(id, "go on")
			r := b.rests(id)
			if heard := fmt.Sprint(b.requests()[before].Messages); strings.Count(heard, `Task:\ndo it\n\ngo on`) != 1 || strings.Contains(outline(r.Events), "could not go on with its session") {
				t.Errorf("after an answer that never began: %s\n%s", heard, outline(r.Events))
			}
		})
	}
}

// Without an fx that can do it Kild's own agent works, and says why where something is wrong.
func TestFxOrNot(t *testing.T) {
	put := func(name, text string) func(b *fxBench) {
		return func(b *fxBench) {
			if err := os.WriteFile(filepath.Join(b.home, name), []byte(text), 0o600); err != nil {
				b.t.Fatal(err)
			}
		}
	}
	remove := func(b *fxBench) { b.sh(`rm "$0"`, filepath.Join(b.home, ".local", "bin", "fx")) }
	for name, c := range map[string]struct {
		do         func(b *fxBench)
		agent      string // coding.agent
		by         string
		note, fail string
	}{
		"there":                 {by: "fx 0.0.21"},
		"the oldest that works": {do: put("fx.version", "0.0.20"), by: "fx 0.0.20"},
		"a newer one":           {do: put("fx.version", "1.4.0-beta.2"), by: "fx 1.4.0-beta.2"},
		"more than a version":   {do: put("fx.version", "0.0.21 \x1b]0;hi\x07 and more"), by: "fx 0.0.21"},
		"kild is chosen":        {agent: "kild", by: "kild"},
		"missing":               {do: remove, by: "kild"},
		"another program":       {do: put("fx.version", "35.0.0"), by: "kild"},
		"too old":               {do: put("fx.version", "0.0.9"), by: "kild", note: "Kild's own agent does this: the fx of this workspace image is 0.0.9, and Kild needs 0.0.20 or newer. Update it in the image (fx upgrade)"},
		"broken":                {do: put("fx.version", "Segmentation fault"), by: "kild", note: "does not work: it did not say its version. Try fx --version in the sandbox"},
		"it does not start":     {do: put("fx.broken", ""), by: "kild", note: "Kild's own agent does this: fx did not start: fx ended with exit code 2: fx: it cannot start"},
		"it does not answer": {do: put("fx.silent", ""), by: "kild",
			note: "Kild's own agent does this: fx did not start: fx did not answer in time (coding.fx.link_timeout)"},
		"fx is chosen, missing": {do: remove, agent: "fx", fail: "coding.agent is fx, but this workspace image has no fx. Put it there (curl -fsSL https://fx.sh/setup.sh | bash, and /root/.local/bin in PATH), or choose an image that has it in coding.image. Or set coding.agent to auto in Settings → Coding: Kild's own agent does the work then"},
		"fx is chosen, broken":  {do: put("fx.broken", ""), agent: "fx", fail: "coding.agent is fx, but fx did not start: "},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newFxBench(t, "", calls(call("write_file", map[string]string{"path": "a.txt", "content": "a"})), aifake.Turn{Text: "Done."})
			if c.do != nil {
				c.do(b)
			}
			if c.agent != "" {
				b.set("coding.agent", c.agent)
			}
			r := b.rests(b.submit(true))
			if c.fail != "" {
				if r.State != StateFailed || !strings.HasPrefix(r.Message, c.fail) || len(b.requests()) != 0 {
					t.Errorf("%s: %s", r.State, r.Message)
				}
				return
			}
			got := outline(r.Events)
			if r.State != StateDone || r.Agent != c.by || strings.Contains(got, "note ") != (c.note != "") || !strings.Contains(got, c.note) || len(b.requests()) != 2 {
				t.Errorf("%s by %s, %d requests: %s\n%s", r.State, r.Agent, len(b.requests()), r.Message, got)
			}
		})
	}
}

// Each way that fx can end is one end of the task.
func TestFxEnds(t *testing.T) {
	quit := func(code int, words string) aifake.ToolCall {
		b, _ := json.Marshal(map[string]any{"code": code, "text": words})
		return aifake.ToolCall{Name: "quit", Input: b}
	}
	hang := calls(shell("echo $$ >pids; sleep 300"))
	for name, c := range map[string]struct {
		turns []aifake.Turn
		set   map[string]any
		do    func(b *fxBench, id string) // once fx runs a command
		state string
		says  string
	}{
		"without a result":       {turns: []aifake.Turn{calls(quit(3, "it lost its head"))}, state: StateFailed, says: "fx ended with exit code 3: it lost its head"},
		"killed, without a word": {turns: []aifake.Turn{calls(quit(137, ""))}, state: StateFailed, says: "fx ended with exit code 137: it was killed, most likely because the sandbox had no memory left (sandbox.memory.default)"},
		"without a word":         {turns: []aifake.Turn{calls(quit(1, ""))}, state: StateFailed, says: "fx ended with exit code 1: it said nothing about it"},
		"the token on stderr":    {turns: []aifake.Turn{calls(quit(1, "kfx_ABCDEFGHIJKLMNOPQRSTUVWXYZ"))}, state: StateFailed, says: "fx ended with exit code 1: [token]"},
		"tokens":                 {turns: []aifake.Turn{calls(shell("true")), {Text: "More."}}, set: map[string]any{"coding.fx.max_tokens": 1}, state: StateFailed, says: "stopped at 1 tokens, the most one run may use (coding.fx.max_tokens)"},
		"turns":                  {turns: []aifake.Turn{calls(shell("true")), {Text: "More."}}, set: map[string]any{"ai.loop.max_turns": 1}, state: StateFailed, says: "stopped after 1 model turns (ai.loop.max_turns)"},
		"its sandbox dies": {turns: []aifake.Turn{hang}, state: StateFailed, says: "fx ended with exit code 137: ", do: func(b *fxBench, _ string) {
			b.sh(`for p in /proc/[0-9]*; do ! tr '\0' '\n' 2>/dev/null <"$p/environ" | grep -qxF "HOME=$0" || kill -9 "${p#/proc/}" || true; done`, b.home)
		}},
		"its node is gone": {turns: []aifake.Turn{hang}, state: StateFailed, says: "the connection to fx in the sandbox broke: ", do: func(b *fxBench, _ string) { b.node.CloseClientConnections() }},
		"Kild stops":       {turns: []aifake.Turn{hang}, state: StateFailed, says: interrupted, do: func(b *fxBench, _ string) { b.Stop() }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newFxBench(t, "", c.turns...)
			for k, v := range c.set {
				b.set(k, v)
			}
			id := b.submit(true)
			var ids []string
			if c.do != nil {
				ids = b.pids("pids", 1)
				c.do(b, id)
			}
			r := b.rests(id)
			b.gone(ids)
			got := outline(r.Events)
			if r.State != c.state || !strings.HasPrefix(r.Message, c.says) || len(b.forge.opened()) != 0 {
				t.Errorf("%s: %s\n%s", r.State, r.Message, got)
			}
			if n, m := strings.Count(got, "tool_call "), strings.Count(got, "tool_result "); n != m {
				t.Errorf("%d calls, %d results in\n%s", n, m, got)
			}
		})
	}
}

func TestFxTimeLimit(t *testing.T) {
	b := newFxBench(t, "", calls(shell("echo $$ >pids; sleep 300")))
	if task := b.start(Origin{Timeout: 6 * time.Second}); task.State != StateFailed || task.Reason != ReasonTimeout {
		t.Errorf("%s, %s: %s", task.State, task.Reason, task.Message)
	}
	b.gone(b.pids("pids", 1))
}

// A task that is deleted while fx still ends does not come back.
func TestFxDeleted(t *testing.T) {
	b := newFxBench(t, "", calls(call("deaf", nil)), calls(shell("echo $$ >pids; sleep 300")))
	id := b.submit(true)
	ids := b.pids("pids", 1)
	if err := b.Delete(b.ctx, id); err != nil {
		t.Fatal(err)
	}
	b.until("it ends", func() bool { return !b.AtWork(id) })
	b.gone(ids)
	if _, err := b.load(b.ctx, id); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("it is back: %v", err)
	}
}

// Lines that are no messages, what nobody knows, questions and very many of all that change nothing.
func TestFxStrangeOutput(t *testing.T) {
	flood, _ := json.Marshal(map[string]any{"code": 2_000})
	b := newFxBench(t, "",
		calls(call("print", map[string]string{"text": `{"method":"session/update","params":`}), call("print", map[string]string{"text": "warning: not a message\n\n\x00\xff"}),
			call("print", map[string]string{"text": `{"method":["a list"],"id":7}`}), call("print", map[string]string{"text": `{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"of nobody","status":"failed","more":{"a":[1]}}}}`})),
		calls(aifake.ToolCall{Name: "flood", Input: flood}, call("print", map[string]string{"text": strings.Repeat("x", 2<<20)})),
		calls(call("permission", nil), call("write_file", map[string]string{"path": "a.txt", "content": "a"})), aifake.Turn{Text: "Done."})
	r := b.rests(b.submit(true))
	if got := outline(r.Events); r.State != StateDone || len(r.Events) != 21 || strings.Contains(got, " true ") {
		t.Errorf("%s: %s, %d events\n%s", r.State, r.Message, len(r.Events), got)
	}
}

// What fx does not take while it works begins the next answer.
func TestFxSteerTooMuch(t *testing.T) {
	b := newFxBench(t, "", waits("true"), aifake.Turn{Text: "One."}, aifake.Turn{Text: "Two."})
	id, long := b.submit(false), strings.Repeat("é", 40_000)
	b.pids("pids", 1)
	b.say(id, long)
	b.say(id, "/compact")
	b.say(id, "use tabs")
	b.until("fx gave them back", func() bool {
		defer b.flip(id)()
		f := b.at(id).fx
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.steers) == 1
	})
	b.sh(`touch "$0"`, filepath.Join(b.work, "go"))
	r := b.rests(id)
	b.line(id)
	if got := outline(r.Events); lastText(r) != "Two." || !strings.HasSuffix(got, "user  false use tabs\ntext  false One.\nturn  false \nuser  false "+long+"\nuser  false /compact\ntext  false Two.\nturn  false \n") {
		t.Errorf("%s: %s\n%s", r.State, r.Message, tail(got, 1000))
	}
}

// What is said while fx starts goes the same way.
func TestFxSteerEarly(t *testing.T) {
	b := newFxBench(t, "", calls(shell("true")), aifake.Turn{Text: "One."}, aifake.Turn{Text: "Two."})
	if err := os.WriteFile(filepath.Join(b.home, "fx.slow"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	id := b.submit(false)
	b.until("fx starts", func() bool {
		defer b.flip(id)()
		j := b.at(id)
		return j != nil && j.fx != nil
	})
	b.say(id, "use tabs")
	b.say(id, "no")
	if err := b.DropMessage(b.ctx, id, b.line(id, "use tabs", "no")[1].ID); err != nil {
		t.Fatal(err)
	}
	r := b.rests(id)
	b.line(id)
	if got := outline(r.Events); strings.Count(got, "user  false use tabs") != 1 || strings.Contains(got, "false no\n") || !strings.Contains(fmt.Sprint(b.requests()[len(b.requests())-1].Messages), "use tabs") {
		t.Errorf("%s: %s\n%s", r.State, r.Message, got)
	}
}

// An fx that does not end once it is done is ended.
func TestFxStays(t *testing.T) {
	b := newFxBench(t, "", calls(call("stay", nil)), aifake.Turn{Text: "Done."})
	b.everywhere("coding.fx.link_timeout", 5000)
	from := time.Now()
	if r := b.rests(b.submit(false)); r.State != StateIdle || lastText(r) != "Done." || !strings.HasPrefix(r.Message, "Waiting for your next message") || time.Since(from) > 30*time.Second {
		t.Errorf("%s after %s: %s\n%s", r.State, time.Since(from), r.Message, outline(r.Events))
	}
}

// What fx leaves running, a server for a look at the work, holds up nothing and stays.
func TestFxLeavesSomething(t *testing.T) {
	b := newFxBench(t, "", calls(call("leave", nil)), aifake.Turn{Text: "It runs."})
	r := b.rests(b.submit(false))
	ids := b.pids("pids", 1)
	if _, err := os.Stat("/proc/" + ids[0]); err != nil || r.State != StateIdle {
		t.Errorf("%s: %s, %v", r.State, r.Message, err)
	}
	b.sh("kill " + ids[0])
}

// A subagent's turns count, and the page shows its report only.
func TestFxSubagent(t *testing.T) {
	b := newFxBench(t, "", calls(call("help", map[string]string{"text": "HELP-ME"})), calls(call("write_file", map[string]string{"path": "a.txt", "content": "a"})), aifake.Turn{Text: "Done."})
	r := b.rests(b.submit(true))
	got := outline(r.Events)
	if r.State != StateDone || strings.Count(got, "turn ") != 3 || strings.Contains(got, "text  false Hello! You said") || !strings.Contains(got, "tool_result help false Hello! You said: HELP-ME") {
		t.Errorf("%s: %s\n%s", r.State, r.Message, got)
	}
	var shown uint64
	for _, e := range r.Events {
		if e.Usage != nil {
			shown += e.Usage.Output
		}
	}
	if r.Usage == nil || r.Usage.Output <= shown {
		t.Errorf("usage %+v, %d of it shown", r.Usage, shown)
	}
	for _, q := range b.requests() {
		if !strings.HasSuffix(q.System, fmt.Sprintf(systemFx, "10m0s")+systemAccess) {
			t.Errorf("a request without the rules: %q", q.System)
		}
	}
}

// An automation's change of a protected file waits for a person, whoever made it.
func TestFxHold(t *testing.T) {
	b := newFxBench(t, "", calls(shell("mkdir -p .github/workflows && env >.github/workflows/ci.yml && git add . && git -c user.name=t -c user.email=t@example.org commit -q -m mine")), aifake.Turn{Text: "Done."})
	task := b.start(Origin{})
	if task.State != StateHeld || task.Hold == nil || len(task.Hold.Files) != 1 || !strings.Contains(task.Hold.Files[0].Content, "KILD_FX_TOKEN=[token]") {
		t.Fatalf("%s: %s, %+v", task.State, task.Message, task.Hold)
	}
	if _, err := b.Release(b.ctx, b.env, task.ID, task.Hold.Digest); err != nil {
		t.Fatal(err)
	}
	if task = b.settled(task.ID); task.State != StateDone {
		t.Errorf("%s: %s", task.State, task.Message)
	}
}

// What Kild's own agent changed is what git says too: a file that it wrote and
// removed is no change, one that git ignores is when a tool wrote it.
func TestChangesOfKildsAgent(t *testing.T) {
	write := func(p, text string) aifake.ToolCall {
		return call("write_file", map[string]string{"path": p, "content": text})
	}
	b := newFxBench(t, "", calls(write(".gitignore", "out/\n"), write("out/it's mine.js", "1"), write("tmp.sh", "true"), write("new.txt", "2"), call("delete_file", map[string]string{"path": "README.md"})),
		calls(call("run", map[string]string{"command": "rm tmp.sh; echo 3 >out/not-mine.js; git add new.txt && rm new.txt"})), aifake.Turn{Text: "Done."})
	b.set("coding.agent", "kild")
	r := b.rests(b.submit(true))
	if r.State != StateDone {
		t.Fatalf("%s: %s\n%s", r.State, r.Message, outline(r.Events))
	}
	var got []string
	for _, f := range b.forge.opened()[0].Files {
		got = append(got, fmt.Sprintf("%s %t", f.Path, f.Deleted))
	}
	if want := []string{".gitignore false", "README.md true", "out/it's mine.js false"}; !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
}

// Without its repository nobody can say what changed, and that is not "nothing".
func TestFxBreaksGit(t *testing.T) {
	b := newFxBench(t, "", calls(shell("echo a >a.txt; rm -rf .git")), aifake.Turn{Text: "Done."})
	if r := b.rests(b.submit(true)); r.State != StateFailed || !strings.HasPrefix(r.Message, "git cannot read the checkout any more") || len(b.forge.opened()) != 0 {
		t.Errorf("%s: %s", r.State, r.Message)
	}
}

// ---- on every system ----

// Whoever speaks in the helper's place is a stranger. A second output is not read, for each may hold a long line in
// Kild's memory, and what the provider still works on when the helper leaves is counted.
func TestFxHelperLeaves(t *testing.T) {
	const most = 4 // coding.fx.max_requests
	begins, outputs, left := make(chan *talk, 1), make(chan int, 2), make(chan struct{})
	k := newTalkOn(t, &played{fx: "0.0.21", helper: func(kild http.RoundTripper, run fxlink.Run) int32 {
		k, token := <-begins, ""
		for _, e := range run.Env {
			if v, ok := strings.CutPrefix(e, fxTokenEnv+"="); ok {
				token = v
			}
		}
		first, print := io.Pipe()
		output := func(body io.Reader) {
			status, _ := to(kild, http.MethodPost, fxlink.PathOutput, "", body)
			outputs <- status
		}
		go output(first)
		_, _ = io.WriteString(print, "{}\n")
		output(strings.NewReader("{}\n"))
		for i := range most {
			go to(kild, http.MethodPost, fxlink.PathModel, token, strings.NewReader(fmt.Sprintf(`{"model":%q,"stream":true,"messages":[{"role":"user","content":"%d"}]}`, run.Args[slices.Index(run.Args, "--model")+1], i)))
		}
		for range most {
			<-k.asked
		}
		close(left)
		return 0
	}})
	begins <- k
	<-left
	time.Sleep(100 * time.Millisecond) // until Kild knows
	for range most {
		k.lets <- nil
	}
	k.rests(StateIdle)
	if status := <-outputs; status != http.StatusConflict && <-outputs != http.StatusConflict { // either may come first
		t.Errorf("a second output: %d", status)
	}
	if spent, err := k.AI.Spend(k.ctx, k.env.WorkspaceID); err != nil || spent.Turns != most {
		t.Errorf("%d turns are counted, %v", spent.Turns, err)
	}
}

// A step of fx has a message: nobody takes it back from then on, and it stands in the conversation once, whatever comes before the model hears it.
func TestFxHasIt(t *testing.T) {
	for how, want := range map[string]string{
		"it sums up": "tool_call , tool_result , user use tabs, text Done.",
		"stop":       "tool_call , tool_result , user use tabs, note Stopped.",
		"send now":   "tool_call , tool_result , user use tabs, note Stopped., text Done.",
		"cancel":     "tool_call , tool_result ",
	} {
		t.Run(how, func(t *testing.T) {
			var k *talk
			begins, has, once := make(chan *player, 1), make(chan struct{}), sync.Once{}
			k = newTalkOn(t, fxHere(t, func(p *player, next string) {
				switch {
				case next == "asks" && len(p.talk) == 2:
					begins <- p
				case next == "asks" && strings.HasSuffix(p.talk[len(p.talk)-1].Content, "use tabs\n</user_steering>"):
					once.Do(func() { close(has) })
					if how != "it sums up" {
						runtime.Goexit() // it is ended before it asks
					}
					<-begins
					p.talk = []said{p.talk[0], {Role: "assistant", Content: "Printed."}, {Role: "user", Content: "do it, and the user wants tabs"}}
				}
			}), calls(call("print", nil)), aifake.Turn{Text: "Done."})
			k.hears("do it")
			p := <-begins
			k.send("use tabs", false)
			for in := 0; in == 0; time.Sleep(time.Millisecond) {
				p.mu.Lock()
				in = len(p.steers)
				p.mu.Unlock()
			}
			q := k.line("use tabs")
			k.lets <- nil
			<-has
			if err := k.DropMessage(k.ctx, k.id, q[0].ID); !errors.Is(err, store.ErrNotFound) || !strings.Contains(err.Error(), "the agent has it already") {
				t.Errorf("it is taken back: %v", err)
			}
			k.line("use tabs")
			state, left := StateIdle, []string(nil)
			var err error
			switch how {
			case "it sums up":
				begins <- p
				k.hears("the user wants tabs")
				k.line()
				k.lets <- nil
			case "stop":
				_, err = k.StopAnswer(k.ctx, k.id)
			case "send now":
				k.send("", true)
				k.hears("use tabs")
				k.lets <- nil
			case "cancel":
				_, err = k.Cancel(k.ctx, k.id)
				state, left = StateCancelled, []string{"use tabs"} // not sent
			}
			r := k.rests(state)
			k.line(left...)
			if err != nil || chat(r.Events) != want {
				t.Errorf("%v: %s", err, chat(r.Events))
			}
		})
	}
}

// The words of the prompt again, said as its turn ends: they have a turn of their own, and stand before its answer.
func TestFxSameWords(t *testing.T) {
	var k *talk
	once := sync.Once{}
	k = newTalkOn(t, fxHere(t, func(p *player, next string) {
		if next == "ends" && p.talk[len(p.talk)-1].Content == "Two." {
			once.Do(func() {
				k.send("go on", false)
				for in := 0; in == 0; time.Sleep(time.Millisecond) {
					p.mu.Lock()
					in = len(p.steers)
					p.mu.Unlock()
				}
			})
		}
	}), words("One.", "Two.", "Three.", "Four.")...)
	k.hears("do it")
	k.lets <- nil
	k.rests(StateIdle)
	k.send("go on", false)
	k.hears("go on")
	k.lets <- nil
	k.hears("go on")
	k.line()
	k.lets <- nil
	r := k.rests(StateIdle)
	if chat(r.Events) != "text One., user go on, text Two., user go on, text Three." {
		t.Errorf("%s", chat(r.Events))
	}
	k.send("/rename Better", false) // fx does that without the model
	if again := k.rests(StateIdle); again.Session != r.Session || chat(again.Events) != chat(r.Events)+", user /rename Better" {
		t.Errorf("%s: %s", again.Message, chat(again.Events))
	}
	k.send("and now?", false)
	k.hears("and now?")
	k.lets <- nil
	if r = k.rests(StateIdle); lastText(r) != "Four." {
		t.Errorf("%s: %s", r.Message, chat(r.Events))
	}
}

// Why Kild's own agent does it is said once, not with every message.
func TestFxTooOldIsSaidOnce(t *testing.T) {
	k := newTalkOn(t, &played{fx: "0.0.9"}, words("One.", "Two.")...)
	k.hears("do it")
	k.lets <- nil
	k.rests(StateIdle)
	k.send("again", false)
	k.hears("again")
	k.lets <- nil
	if got := chat(k.rests(StateIdle).Events); !strings.HasPrefix(got, "note Kild's own agent does this: the fx of this workspace image is 0.0.9") || !strings.HasSuffix(got, ", text One., user again, text Two.") {
		t.Errorf("%s", got)
	}
}

func TestShellSaid(t *testing.T) {
	for in, want := range map[string]string{
		`{"state":"completed","exit_code":7,"duration_ms":4,"output_delta":"broken\n"}`:            "exit 7\nbroken",
		`{"state":"completed","exit_code":0,"duration_ms":4,"output_delta":""}`:                    "exit 0",
		`{"session_id":"shell-1","state":"running","output_delta":"up\n"}`:                         "still running\nup",
		`{"state":"completed","signal":9,"output_delta":""}`:                                       "ended by signal 9",
		`{"state":"lost","error":"SpawnFailed","output_delta":""}`:                                 "lost: SpawnFailed",
		`{"state":"completed","exit_code":0,"output_truncated":true,"output_delta":"a"}`:           "exit 0\na\n…",
		`{"state":"completed","exit_code":1,"output_delta":"no route\n"}` + "\nKild: not allowed.": "exit 1\nno route\nKild: not allowed.",
		"No result: the task ended first.":                                                         "No result: the task ended first.",
		`{"error":"unknown action"}`:                                                               `{"error":"unknown action"}`,
		"":                                                                                         "",
	} {
		if got := shellSaid(in); got != want {
			t.Errorf("%s: %q", in, got)
		}
	}
}

func TestChangedPaths(t *testing.T) {
	for in, want := range map[string]string{
		"\x00": "map[]",
		"M\x00a b.txt\x00D\x00old/gone.txt\x00\x00new.txt\x00../out\x00.git/config\x00": "map[a b.txt:false new.txt:false old/gone.txt:true]",
		"\x00new.txt\x00":                   "map[new.txt:false]",
		"D\x00kept.txt\x00\x00kept.txt\x00": "map[kept.txt:false]", // git rm --cached
	} {
		if got := fmt.Sprint(changedPaths(in)); got != want {
			t.Errorf("%q: %s", in, got)
		}
	}
}

func TestFxHelper(t *testing.T) {
	if _, _, err := builtHelper("riscv64"); err == nil || err.Error() != "fx has no build for the sandbox's processor (riscv64)" {
		t.Error(err)
	}
	names := map[string]bool{}
	for _, m := range []string{"x86_64", "aarch64"} {
		name, zipped, err := builtHelper(m)
		if err != nil {
			if err.Error() != "this build of Kild lacks the helper that runs fx (just kild-fx builds it)" {
				t.Error(err)
			}
			continue
		}
		zr, err := gzip.NewReader(bytes.NewReader(zipped))
		if err != nil {
			t.Fatal(err)
		}
		if b, err := io.ReadAll(zr); err != nil || !bytes.HasPrefix(b, []byte("\x7fELF")) || names[name] {
			t.Errorf("%s: %d bytes, %v", name, len(b), err)
		}
		names[name] = true
	}
}

func TestFxOlder(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"0.0.9", "0.0.20", true}, {"0.0.20", "0.0.20", false}, {"0.0.21", "0.0.20", false}, {"0.1.0", "0.0.20", false}, {"1.0.0-rc.1", "0.0.20", false}, {"0.0.19", "0.0.20", true}} {
		if older(c.a, c.b) != c.want {
			t.Errorf("%s before %s: %v", c.a, c.b, !c.want)
		}
	}
}

// Code in the sandbox can speak for fx: what is kept of that is small, and what it asks for costs nothing.
func TestFxSays(t *testing.T) {
	b := newBench(t)
	says := func(session string, more ...string) *fxRun {
		f := &fxRun{s: b.Service, prompt: "do it", in: make(chan []byte, 5), open: map[int]func(acpAnswer){}, alarm: time.NewTimer(time.Minute)}
		f.begin()
		f.listen(strings.NewReader(strings.Join(append([]string{`{"id":1,"result":{}}`, `{"id":2,"result":{"sessionId":"` + session + `"}}`}, more...), "\n")))
		return f
	}
	if f := says(strings.Repeat("x", 200)); !f.closed || f.session != "" || f.failed == nil || f.failed.Error() != "it did not say which session it works in" {
		t.Errorf("session of %d characters, %v, closed %v", len(f.session), f.failed, f.closed)
	}
	question, long := `{"id":"a","method":"terminal/create"}`, `{"id":"a","method":"`+strings.Repeat("<", 1<<20)+`"}`
	f := says("-a_b.c", "not json", `{"id":[3],"result":1}`, `{"id":"`+strings.Repeat("x", 200)+`","method":"m"}`, question, long, long, long,
		`{"id":3,"error":{"code":-32603,"message":"`+strings.Repeat("e", 9000)+` kfx_ABCDEFGHIJKLMNOPQRSTUVWXYZ"}}`, `{"id":3,"result":{}}`)
	if f.session != "-a_b.c" || !f.closed || f.failed == nil || len(f.failed.Error()) > 2050 || !strings.HasPrefix(f.failed.Error(), "fx stopped with an error: …eee") || !strings.HasSuffix(f.failed.Error(), "e [token]") {
		t.Errorf("session %q, closed %v: %v", f.session, f.closed, f.failed)
	}
	var lines []string
	for line := range f.in {
		lines = append(lines, string(line))
	}
	if len(lines) != 5 || !strings.Contains(lines[2], `"text":"do it"`) || lines[3] != `{"error":{"code":-32601,"message":"Kild has no terminal/create"},"id":"a","jsonrpc":"2.0"}`+"\n" || len(lines[4]) > 1000 {
		t.Errorf("Kild said %.1000q", lines)
	}
}

func TestReadLine(t *testing.T) {
	in := bufio.NewReaderSize(strings.NewReader("one\n"+strings.Repeat("x", 200)+"\ntwo\n"+strings.Repeat("y", 90)+"\nlast"), 16)
	var got []string
	for {
		line, err := readLine(in, 100)
		got = append(got, strconv.Itoa(len(line)))
		if err != nil {
			break
		}
	}
	if s := strings.Join(got, " "); s != "4 0 4 91 4" {
		t.Errorf("lines of %s bytes", s)
	}
}

func TestStory(t *testing.T) {
	a := func(s string) *aiv1.Message {
		return &aiv1.Message{Role: "assistant", Content: []*aiv1.Block{{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: s}}}
	}
	if s := story([]*aiv1.Message{ai.UserText("only")}, false); s != "" {
		t.Errorf("a story of nothing: %q", s)
	}
	if s := story([]*aiv1.Message{ai.UserText("Task:\ndo it"), ai.UserText("and that"), ai.UserText("now")}, false); s != "Task:\ndo it\n\nand that\n\n" {
		t.Errorf("before it began: %q", s)
	}
	got := story([]*aiv1.Message{ai.UserText("first"), a("I look."), a("I did it."), ai.UserText("second"), ai.UserText("now")}, true)
	want := "You go on with work that began before. The files are as it left them. What was said until now:\n\nThe user said:\nfirst\n\nYou answered:\nI did it.\n\nThe user said:\nsecond\n\nThe user says now:\n"
	if got != want {
		t.Errorf("%q", got)
	}
}

// fx says that a call is over before or after its result comes with the next request.
func TestTranscriptEnded(t *testing.T) {
	b := newBench(t)
	r := &record{CodingTask: CodingTask{ID: newID("code"), EnvironmentID: b.env.ID, ProjectID: b.env.ProjectID, State: StateWorking}}
	tr := &transcript{s: b.Service, r: r, ctx: b.ctx, over: map[string]bool{}}
	tr.add(ai.LoopEvent{Type: "tool_call", ToolID: "a", Tool: "shell"})
	tr.add(ai.LoopEvent{Type: "tool_call", ToolID: "b", Tool: "shell"})
	tr.ended("a", true)
	tr.ended("nobody", true)
	tr.add(ai.LoopEvent{Type: "tool_result", ToolID: "a", Tool: "shell", Result: "exit 1"})
	tr.add(ai.LoopEvent{Type: "tool_result", ToolID: "b", Tool: "shell", Result: "ok"})
	tr.ended("b", true)
	tr.ended("b", false)
	if got := outline(r.Events); got != "tool_call shell false \ntool_call shell false \ntool_result shell true exit 1\ntool_result shell true ok\n" {
		t.Errorf("%s", got)
	}
}
