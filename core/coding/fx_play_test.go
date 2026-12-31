package coding

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/coding/fxlink"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
	"github.com/lu2000luk/kild/sdk/go/cutoff"
	"github.com/lu2000luk/kild/sdk/go/fsroot"
)

// What the tests of fx.go stand on: a sandbox whose commands are processes of
// this computer, and a small fx in place of the real one, which only CI has
// (KILD_TEST_FX, scripts/test-fx.sh).

// TestMain: this program is also the fx of the tests' sandboxes, and the
// helper that runs it where the real one was not built (scripts/build-kild-fx.sh).
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "fx" {
		os.Exit(playFx(os.Args[1:]))
	}
	if os.Getenv("CODING_TEST_HELPER") != "" {
		silence, _ := time.ParseDuration(os.Args[1])
		os.Exit(fxlink.Help(os.Stdin, os.Stdout, os.Stderr, silence))
	}
	if _, _, err := fxHelper("x86_64"); err != nil {
		self, _ := os.Executable()
		var script bytes.Buffer
		zw := gzip.NewWriter(&script)
		_, _ = io.WriteString(zw, "#!/bin/sh\nexec env CODING_TEST_HELPER=1 "+shellQuote(self)+` "$@"`)
		_ = zw.Close()
		fxHelper = func(string) (string, []byte, error) { return "kild-fx-test", script.Bytes(), nil }
	}
	os.Exit(m.Run())
}

// machine runs a sandbox's commands as processes here, and cuts them off as the real backends do.
type machine struct {
	containerv1connect.UnimplementedContainerServiceHandler
	env []string
}

func (m *machine) Exec(ctx context.Context, st *connect.BidiStream[containerv1.ExecRequest, containerv1.ExecResponse]) error {
	first, err := st.Receive()
	if err != nil {
		return err
	}
	env, mark := cutoff.Mark(first.GetStart().GetEnv(), false)
	guard := cutoff.Guard(ctx, mark, 10*time.Second, func(ctx context.Context, line string) {
		_ = exec.CommandContext(ctx, "/bin/sh", "-c", line).Run()
	})
	defer guard.End()
	argv := first.GetStart().GetCommand()
	c := exec.CommandContext(guard.Context, argv[0], argv[1:]...)
	c.Env = slices.Clone(m.env)
	for k, v := range env {
		c.Env = append(c.Env, k+"="+v)
	}
	var mu sync.Mutex
	c.Stdout = sink(func(b []byte) error {
		mu.Lock()
		defer mu.Unlock()
		return st.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stdout{Stdout: b}})
	})
	c.Stderr = sink(func(b []byte) error {
		mu.Lock()
		defer mu.Unlock()
		return st.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stderr{Stderr: b}})
	})
	in, err := c.StdinPipe()
	if err != nil {
		return err
	}
	if err := c.Start(); err != nil {
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	go guard.Feed(st, func(b []byte) error { _, err := in.Write(b); return err }, func() { _ = in.Close() }, func(uint32, uint32) {})
	_ = c.Wait()
	guard.Ended()
	if err := guard.Context.Err(); err != nil {
		return err
	}
	return st.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_ExitCode{ExitCode: exitOf(c.ProcessState)}})
}

func exitOf(s *os.ProcessState) int32 {
	if w, ok := s.Sys().(syscall.WaitStatus); ok && w.Signaled() {
		return 128 + int32(w.Signal())
	}
	return int32(s.ExitCode()) //nolint:gosec // small
}

type sink func([]byte) error

func (s sink) Write(b []byte) (int, error) { return len(b), s(bytes.Clone(b)) }

func tree(context.Context, string) (*fsroot.Tree, error) { return fsroot.Open("/", fsroot.Options{}) }

func (m *machine) Files(ctx context.Context, r *connect.Request[filesv1.FilesRequest]) (*connect.Response[filesv1.FilesResponse], error) {
	return fsroot.Files(ctx, tree, r)
}

func (m *machine) ReadFile(ctx context.Context, r *connect.Request[filesv1.ReadFileRequest], st *connect.ServerStream[filesv1.ReadFileResponse]) error {
	return fsroot.ReadFile(ctx, tree, r, st)
}

func (m *machine) WriteFile(ctx context.Context, st *connect.ClientStream[filesv1.WriteFileRequest]) (*connect.Response[filesv1.WriteFileResponse], error) {
	return fsroot.WriteFile(ctx, tree, st)
}

// played is a sandbox whose programs the test plays, on every system: what git
// says, and whoever speaks to Kild in the helper's place. All else does nothing.
type played struct {
	containerv1connect.UnimplementedContainerServiceHandler
	git    func(command string) string
	noFile string // what stands where a file was changed: link or folder
	fx     string // the version that is there; "": none
	helper func(kild http.RoundTripper, run fxlink.Run) int32
	run    func(command string) (says string, code int32) // of the agent and of coding.setup

	noPause bool // its backend cannot
}

func (p *played) Exec(_ context.Context, st *connect.BidiStream[containerv1.ExecRequest, containerv1.ExecResponse]) error {
	first, err := st.Receive()
	if err != nil {
		return err
	}
	var mu sync.Mutex
	over := false
	send := func(r *containerv1.ExecResponse) error { // nothing after the exit code
		mu.Lock()
		defer mu.Unlock()
		if over {
			return io.ErrClosedPipe
		}
		_, over = r.Msg.(*containerv1.ExecResponse_ExitCode)
		return st.Send(r)
	}
	out := sink(func(b []byte) error {
		return send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stdout{Stdout: b}})
	})
	code := int32(0)
	switch line := strings.Join(first.GetStart().GetCommand(), " "); {
	case strings.Contains(line, `"$fx" acp --help`):
		if p.fx != "" {
			name, _, _ := fxHelper("x86_64")
			_, err = fmt.Fprintf(out, "path /usr/bin/fx\nversion %s\nacp 1\nmachine x86_64\ndir /root/.kild-fx\nhas /root/.kild-fx/%s\n", p.fx, name)
		}
	case strings.Contains(line, `exec "$0" "$1"`):
		in, feed := io.Pipe()
		go func() {
			for {
				m, err := st.Receive()
				if err == nil {
					_, err = feed.Write(m.GetStdin())
				}
				if err != nil {
					_ = feed.CloseWithError(err)
					return
				}
			}
		}()
		defer func() { _ = in.Close() }()
		var kild http.RoundTripper
		if kild, err = fxlink.Dial(in, out, time.Minute); err != nil {
			return err
		}
		var run fxlink.Run
		_, said := to(kild, http.MethodGet, fxlink.PathRun, "", nil)
		if err = json.Unmarshal([]byte(said), &run); err == nil {
			code = p.helper(kild, run)
		}
	case strings.Contains(line, "[ -L "):
		_, err = fmt.Fprintln(out, p.noFile)
	case strings.Contains(line, "git rev-parse"):
		_, err = fmt.Fprintln(out, strings.Repeat("a", 40))
	case p.run != nil && (strings.Contains(line, "fetch ") || strings.Contains(line, " clone ")):
		var says string
		says, code = p.run(line)
		_, err = io.WriteString(out, says)
	case strings.Contains(line, "git ") && p.git != nil:
		_, err = io.WriteString(out, p.git(line))
	}
	if err != nil {
		return err
	}
	return send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_ExitCode{ExitCode: code}})
}

func (p *played) ReadFile(_ context.Context, r *connect.Request[filesv1.ReadFileRequest], _ *connect.ServerStream[filesv1.ReadFileResponse]) error {
	return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s cannot be read", r.Msg.Path))
}

// to asks Kild something in the helper's place.
func to(kild http.RoundTripper, method, path, token string, body io.Reader) (status int, said string) {
	req, _ := http.NewRequest(method, "http://kild"+path, body)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := kild.RoundTrip(req)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// newNode serves h: what runs in the sandboxes of a bench that is made after it, and ends before it.
func newNode(t *testing.T, h containerv1connect.ContainerServiceHandler) (*httptest.Server, containerv1connect.ContainerServiceClient) {
	_, handler := containerv1connect.NewContainerServiceHandler(h)
	node := httptest.NewUnstartedServer(handler)
	node.EnableHTTP2 = true
	node.StartTLS()
	t.Cleanup(func() { node.CloseClientConnections(); node.Close() })
	return node, containerv1connect.NewContainerServiceClient(node.Client(), node.URL)
}

// onMachine is the fake backend with a machine for what runs in its workloads.
type onMachine struct {
	containerv1connect.ContainerServiceClient
	m containerv1connect.ContainerServiceClient
}

func (c onMachine) Exec(ctx context.Context) *connect.BidiStreamForClient[containerv1.ExecRequest, containerv1.ExecResponse] {
	return c.m.Exec(ctx)
}

func (c onMachine) Files(ctx context.Context, r *connect.Request[filesv1.FilesRequest]) (*connect.Response[filesv1.FilesResponse], error) {
	return c.m.Files(ctx, r)
}

func (c onMachine) ReadFile(ctx context.Context, r *connect.Request[filesv1.ReadFileRequest]) (*connect.ServerStreamForClient[filesv1.ReadFileResponse], error) {
	return c.m.ReadFile(ctx, r)
}

func (c onMachine) WriteFile(ctx context.Context) *connect.ClientStreamForClient[filesv1.WriteFileRequest, filesv1.WriteFileResponse] {
	return c.m.WriteFile(ctx)
}

// ---- a small fx: what it says and does as 0.0.20 and 0.0.21 do (fx acp) ----

type said struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []saidCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type saidCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type player struct {
	url, token, model, home string
	client                  http.Client
	print                   io.Writer
	exit                    func(code int)
	between                 func(p *player, next string) // a test's own, before it "asks" the model and before it "ends" a turn

	out     sync.Mutex
	running atomic.Pointer[os.Process]
	deaf    atomic.Bool
	stays   atomic.Bool

	mu     sync.Mutex
	id     string
	talk   []said
	busy   bool
	steers []given       // that it has not read yet
	says   chan struct{} // a person's yes or no
}

type given struct {
	request int
	text    string
}

func (p *player) event(v map[string]any) {
	v["jsonrpc"] = "2.0"
	b, _ := json.Marshal(v)
	p.raw(string(b))
}

func (p *player) raw(line string) {
	p.out.Lock()
	defer p.out.Unlock()
	_, _ = fmt.Fprintln(p.print, line)
}

func (p *player) update(kind string, v map[string]any) {
	v["sessionUpdate"] = kind
	p.event(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": p.id, "update": v}})
}

func (p *player) answers(request int, stop, steering string) {
	v := map[string]any{"stopReason": stop}
	if steering != "" {
		v["_meta"] = map[string]any{"fx": map[string]any{"steering": steering}}
	}
	p.event(map[string]any{"id": request, "result": v})
}

func (p *player) fails(request, code int, why string) {
	p.event(map[string]any{"id": request, "error": map[string]any{"code": code, "message": why}})
}

func (p *player) say(m said) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.talk = append(p.talk, m)
}

func (p *player) file() string { return filepath.Join(p.home, "sessions", p.id+".json") }

func (p *player) save() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.id == "" {
		return
	}
	b, _ := json.Marshal(p.talk)
	_ = os.MkdirAll(filepath.Dir(p.file()), 0o700)
	_ = os.WriteFile(p.file(), b, 0o600)
}

// ends is what it does on its way out: the command goes, the session stays.
func (p *player) ends(code int) {
	if c := p.running.Load(); c != nil {
		_ = c.Kill()
	}
	p.save()
	p.mu.Lock() // nothing is written behind this
	p.exit(code)
}

// fxHere is a sandbox whose fx runs in this process: on every system, and with the test between its steps.
func fxHere(t *testing.T, between func(p *player, next string)) *played {
	home := t.TempDir()
	return &played{fx: "0.0.21", helper: func(kild http.RoundTripper, run fxlink.Run) int32 {
		left := make(chan int, 1)
		said, print := io.Pipe()
		p := &player{home: home, url: "http://kild/v1", model: run.Args[slices.Index(run.Args, "--model")+1], client: http.Client{Transport: kild}, print: print, between: between, exit: func(code int) {
			select {
			case left <- code:
			default: // it goes already
			}
			runtime.Goexit()
		}}
		for _, e := range run.Env {
			if v, ok := strings.CutPrefix(e, fxTokenEnv+"="); ok {
				p.token = v
			}
		}
		heard := make(chan struct{})
		go func() {
			defer close(heard)
			to(kild, http.MethodPost, fxlink.PathOutput, "", said)
		}()
		go func() {
			if status, _ := to(kild, http.MethodGet, fxlink.PathStop, "", nil); status == http.StatusOK {
				p.ends(143)
			}
		}()
		go func() {
			req, _ := http.NewRequest(http.MethodGet, "http://kild"+fxlink.PathInput, nil)
			if res, err := kild.RoundTrip(req); err == nil {
				p.serve(res.Body)
			}
		}()
		code := <-left
		_ = print.Close()
		<-heard
		return int32(code) //nolint:gosec // 0 or 143
	}}
}

func playFx(args []string) int {
	version, _ := os.ReadFile(filepath.Join(os.Getenv("HOME"), "fx.version")) // what a test wants of --version
	switch strings.Join(args, " ") {
	case "--version":
		fmt.Println(cmp.Or(string(version), "0.0.21"))
		return 0
	case "acp --help":
		if string(version) != "35.0.0" { // the JSON viewer of that name
			fmt.Println("      --permission-mode <mode>   Set the session permission mode")
		}
		return 0
	}
	flag := func(name string) string {
		if i := slices.Index(args, name); i > 0 && i+1 < len(args) {
			return args[i+1]
		}
		return ""
	}
	broken := func(code int, why string) int {
		fmt.Fprintln(os.Stderr, "fx:", why)
		return code
	}
	p := &player{home: os.Getenv("FX_HOME"), model: flag("--model"), says: make(chan struct{}, 1), print: os.Stdout, exit: os.Exit}
	if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), "fx.broken")); err == nil {
		return broken(2, "it cannot start")
	}
	for name, d := range map[string]time.Duration{"fx.silent": time.Minute, "fx.slow": 500 * time.Millisecond} {
		if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), name)); err == nil {
			time.Sleep(d)
		}
	}
	var set struct {
		Provider  string
		Providers map[string]struct {
			Protocol string
			BaseURL  string `json:"base_url"`
			Auth     struct{ Type, Env string }
		}
		Models map[string]string
	}
	if b, err := os.ReadFile(filepath.Join(p.home, "settings.json")); err != nil || json.Unmarshal(b, &set) != nil {
		return broken(2, "settings.json cannot be read")
	}
	to := set.Providers[flag("--provider")]
	if args[0] != "acp" || flag("--permission-mode") != "full-access" ||
		to.Protocol != "openai-chat-completions" || !strings.HasPrefix(to.BaseURL, "http://127.0.0.1:") || set.Models[set.Provider] != p.model {
		return broken(2, "it was started wrong: "+strings.Join(args, " "))
	}
	p.url, p.token = to.BaseURL, os.Getenv(to.Auth.Env)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM)
	go func() {
		for range stop {
			if !p.deaf.Load() {
				p.ends(143)
			}
		}
	}()
	p.serve(os.Stdin)
	return 0
}

// serve hears Kild, line by line.
func (p *player) serve(r io.Reader) {
	for in := bufio.NewReader(r); ; {
		line, err := in.ReadString('\n')
		if err != nil {
			if p.stays.Load() {
				select {}
			}
			p.ends(0)
		}
		var m asked
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			p.event(map[string]any{"id": nil, "error": map[string]any{"code": -32700, "message": err.Error()}})
			continue
		}
		p.hears(m)
	}
}

// asked is what Kild says to it.
type asked struct {
	ID     json.RawMessage
	Method string
	Params struct {
		CWD       string
		SessionID string `json:"sessionId"`
		RequestID int    `json:"requestId"`
		Prompt    []struct{ Text string }
		Meta      struct{ Fx struct{ Steer bool } } `json:"_meta"`
	}
}

func (p *player) hears(m asked) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var id int
	_ = json.Unmarshal(m.ID, &id)
	result := func(v map[string]any) { p.event(map[string]any{"id": id, "result": v}) }
	switch in := m.Params; m.Method {
	case "initialize":
		result(map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"_meta": map[string]any{"fx": map[string]any{"steering": true}}}})
	case "session/new":
		if _, err := os.Stat(in.CWD); err != nil && p.between == nil {
			p.fails(id, -32602, "cwd must name an existing directory")
			return
		}
		p.id, p.talk = fmt.Sprintf("-_%d", time.Now().UnixNano()), []said{{Role: "system", Content: "You are fx."}} // some of fx's own begin so
		result(map[string]any{"sessionId": p.id})
	case "session/resume":
		p.id = in.SessionID
		if b, err := os.ReadFile(p.file()); err != nil || json.Unmarshal(b, &p.talk) != nil {
			p.id = ""
			p.fails(id, -32602, "Session not found")
			return
		}
		result(map[string]any{})
	case "session/prompt":
		text, steer := in.Prompt[0].Text, in.Meta.Fx.Steer
		switch {
		case steer && len(text) > 64<<10:
			p.fails(id, -32602, "Steering prompt text exceeds the 64 KiB limit")
		case steer && p.busy && text == "/compact":
			p.fails(id, -32600, "Compaction cannot steer a running turn")
		case !steer && strings.HasPrefix(text, "/rename "): // without the model
			p.answers(id, "end_turn", "")
		case steer && p.busy:
			p.steers = append(p.steers, given{id, text})
		default:
			p.busy = true
			go p.turn(given{id, text})
		}
	case "$/cancel_request":
		if i := slices.IndexFunc(p.steers, func(g given) bool { return g.request == in.RequestID }); i >= 0 {
			p.steers = slices.Delete(p.steers, i, i+1)
			p.answers(in.RequestID, "cancelled", "dropped")
		}
	case "": // the answer to something it asked
		select {
		case p.says <- struct{}{}:
		default:
		}
	}
}

// reads takes what the user said meanwhile into the conversation.
func (p *player) reads() (read []int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, g := range p.steers {
		p.update("user_message_chunk", map[string]any{"content": map[string]any{"type": "text", "text": g.text}, "_meta": map[string]any{"fx": map[string]any{"steering": map[string]any{"requestId": g.request}}}})
		p.talk = append(p.talk, said{Role: "user", Content: "<user_steering>\nApply this live user update to the current task. Continue working unless the user asks you to stop, the task is complete, or a genuine blocker prevents progress.\n\n" + g.text + "\n</user_steering>"})
		read = append(read, g.request)
	}
	p.steers = nil
	return read
}

// turn answers one prompt, and all that is said until its end.
func (p *player) turn(first given) {
	before := len(p.talk)
	p.say(said{Role: "user", Content: first.text})
	var read []int
	end, why := "end_turn", ""
	for {
		read = append(read, p.reads()...)
		if p.between != nil {
			p.between(p, "asks")
		}
		answer, err := p.ask(p.talk)
		if errors.Is(err, errRefused) { // the real one calls it a refusal only where nothing was done, and forgets the prompt then
			if len(p.talk) == before+1 {
				end = "refusal"
				p.mu.Lock()
				p.talk = p.talk[:before]
				p.mu.Unlock()
			}
			break
		}
		if err != nil {
			why = err.Error()
			break
		}
		p.say(*answer)
		for _, call := range answer.ToolCalls {
			p.update("tool_call", map[string]any{"toolCallId": call.ID, "name": call.Function.Name, "status": "pending", "rawInput": json.RawMessage(call.Function.Arguments)})
			p.update("tool_call_update", map[string]any{"toolCallId": call.ID, "status": "in_progress"})
			text, status := p.tool(call)
			p.update("tool_call_update", map[string]any{"toolCallId": call.ID, "status": status})
			p.say(said{Role: "tool", ToolCallID: call.ID, Content: text})
		}
		p.mu.Lock()
		over := len(answer.ToolCalls) == 0 && len(p.steers) == 0
		p.mu.Unlock()
		if over {
			break
		}
	}
	if p.between != nil {
		p.between(p, "ends")
	}
	p.save()
	p.mu.Lock()
	defer p.mu.Unlock()
	if why != "" {
		p.fails(first.request, -32603, why)
	} else {
		p.answers(first.request, end, "")
	}
	for _, request := range read {
		if why != "" {
			p.fails(request, -32603, why)
		} else {
			p.answers(request, end, "absorbed")
		}
	}
	next := p.steers
	if p.busy = len(next) > 0; p.busy { // they came too late for this one
		p.steers = next[1:]
		go p.turn(next[0])
	}
}

var errRefused = errors.New("refused")

// ask asks the model, again for as long as it is told to come back or an answer breaks off.
func (p *player) ask(talk []said) (*said, error) {
	for {
		body, _ := json.Marshal(map[string]any{"model": p.model, "stream": true, "stream_options": map[string]any{"include_usage": true}, "messages": talk,
			"tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "shell", "parameters": map[string]any{"type": "object"}}}}})
		req, _ := http.NewRequest(http.MethodPost, p.url+"/chat/completions", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+p.token)
		res, err := p.client.Do(req)
		if err != nil {
			return nil, err
		}
		if res.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests && !strings.Contains(string(b), "insufficient_quota") {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			return nil, errRefused
		}
		out := &said{Role: "assistant"}
		for in := bufio.NewReader(res.Body); ; {
			line, err := in.ReadString('\n')
			data, ok := strings.CutPrefix(strings.TrimSpace(line), "data: ")
			if data == "[DONE]" {
				_ = res.Body.Close()
				return out, nil
			}
			if err != nil {
				break
			}
			if !ok {
				continue
			}
			var c struct {
				Error   *struct{ Message string }
				Choices []struct {
					Delta struct {
						Content   string
						ToolCalls []struct {
							saidCall
							Index int
						} `json:"tool_calls"`
					}
				}
			}
			if err := json.Unmarshal([]byte(data), &c); err != nil {
				return nil, err
			}
			if c.Error != nil {
				return nil, errors.New("ProviderError")
			}
			for _, ch := range c.Choices {
				out.Content += ch.Delta.Content
				for _, t := range ch.Delta.ToolCalls {
					if t.Index == len(out.ToolCalls) {
						out.ToolCalls = append(out.ToolCalls, t.saidCall)
					}
					out.ToolCalls[t.Index].Function.Arguments += t.Function.Arguments
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// tool runs a call.
func (p *player) tool(call saidCall) (text, status string) {
	var in struct {
		Command, Path, Content, Text string
		Code                         int
	}
	_ = json.Unmarshal([]byte(call.Function.Arguments), &in)
	switch call.Function.Name {
	case "shell":
		c := exec.Command("/bin/sh", "-c", in.Command)
		var out bytes.Buffer
		c.Stdout, c.Stderr = &out, &out
		c.WaitDelay = 100 * time.Millisecond
		if err := c.Start(); err != nil {
			return err.Error(), "failed"
		}
		p.running.Store(c.Process)
		_ = c.Wait()
		n := c.ProcessState.ExitCode()
		res, _ := json.Marshal(map[string]any{"state": "completed", "exit_code": n, "duration_ms": 1, "output_delta": out.String()})
		return string(res), map[bool]string{true: "completed", false: "failed"}[n == 0]
	case "write_file":
		_ = os.MkdirAll(filepath.Dir(in.Path), 0o755)
		if err := os.WriteFile(in.Path, []byte(in.Content), 0o644); err != nil {
			return err.Error(), "failed"
		}
		return "Wrote " + in.Path, "completed"
	// What fx never does by itself, for the tests.
	case "print":
		p.raw(in.Text)
	case "flood":
		for i := range in.Code {
			p.update("something_new", map[string]any{"n": i})
			p.event(map[string]any{"id": i, "method": "session/something_new", "params": map[string]any{"n": i}})
		}
	case "permission": // for a hook of the repository
		p.event(map[string]any{"id": "perm-1", "method": "session/request_permission", "params": map[string]any{"sessionId": p.id, "options": []any{}}})
		<-p.says
	case "stay":
		p.stays.Store(true)
	case "quit":
		fmt.Fprint(os.Stderr, in.Text)
		os.Exit(in.Code)
	case "leave": // with fx's own stderr
		c := exec.Command("/bin/sh", "-c", "echo $$ >pids; exec sleep 300")
		c.Stdout, c.Stderr = os.Stderr, os.Stderr
		_ = c.Start()
	case "deaf":
		p.deaf.Store(true)
	case "help": // what a subagent asks for
		if a, err := p.ask([]said{{Role: "system", Content: "<subagent_role>helper</subagent_role>"}, {Role: "user", Content: in.Text}}); err != nil {
			return err.Error(), "failed"
		} else {
			return a.Content, "completed"
		}
	default:
		return "no such tool", "failed"
	}
	return "ok", "completed"
}
