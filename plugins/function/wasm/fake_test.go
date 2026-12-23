package wasm

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/gen/kild/function/v1/functionv1connect"
	"github.com/lu2000luk/kild/sdk/go/fnstream"
)

// The fake runner is this test binary under the name f-wasm: the process gets
// no arguments and none of our variables, so its name tells it what it is, and
// files next to it tell it what to do (mode) and what it did (journal).
func TestMain(m *testing.M) {
	if strings.HasPrefix(filepath.Base(os.Args[0]), "f-wasm") {
		fakeRunner()
		return
	}
	os.Exit(m.Run())
}

type fakeMode struct {
	Fatal   string   `json:"fatal"`   // refuse to start
	Hang    bool     `json:"hang"`    // never get ready
	Deaf    bool     `json:"deaf"`    // stop answering commands once the first function is there
	Crash   string   `json:"crash"`   // stop when this function is loaded
	Dropped int      `json:"dropped"` // report lost lines after each call
	Killed  bool     `json:"killed"`  // --version fails
	Version string   `json:"version"`
	Targets []string `json:"targets"` // what compiled code it loads
}

type fakeProcess struct {
	dir  string
	mode fakeMode
	cfg  hello
	key  []byte
	mu   sync.Mutex // stdout, fns, api, seen
	fns  map[string]*spec
	api  map[string]access
	busy map[string]int
	seen map[string]bool
}

func (f *fakeProcess) say(e map[string]any) {
	b, _ := json.Marshal(e)
	f.mu.Lock()
	defer f.mu.Unlock()
	_, _ = os.Stdout.Write(append(b, '\n'))
}

func (f *fakeProcess) note(format string, a ...any) {
	j, err := os.OpenFile(filepath.Join(f.dir, "journal"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		_, _ = fmt.Fprintf(j, format+"\n", a...)
		_ = j.Close()
	}
}

func fakeRunner() {
	exe, _ := os.Executable()
	f := &fakeProcess{dir: filepath.Dir(exe), fns: map[string]*spec{}, api: map[string]access{}, busy: map[string]int{}, seen: map[string]bool{}}
	if b, err := os.ReadFile(filepath.Join(f.dir, "mode")); err == nil {
		_ = json.Unmarshal(b, &f.mode)
	}
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		if f.mode.Killed {
			os.Exit(137)
		}
		fmt.Println("f-wasm fake" + f.mode.Version)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "precompile" {
		f.precompile()
		return
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 64<<20)
	in.Scan()
	dec := json.NewDecoder(bytes.NewReader(in.Bytes()))
	dec.DisallowUnknownFields()
	err := dec.Decode(&f.cfg)
	if f.mode.Fatal != "" {
		err = fmt.Errorf("%s", f.mode.Fatal)
	}
	if err != nil {
		f.say(map[string]any{"event": "fatal", "error": err.Error()})
		os.Exit(1)
	}
	if f.mode.Hang {
		time.Sleep(time.Hour)
	}
	f.key, _ = hex.DecodeString(f.cfg.Key)
	ln, err := net.Listen(f.cfg.Listen.Network, f.cfg.Listen.Address)
	if err != nil {
		f.say(map[string]any{"event": "fatal", "error": err.Error()})
		os.Exit(1)
	}
	f.note("start %d", os.Getpid())
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "KILD_") {
			f.note("leaked %s", kv)
		}
	}
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	srv := &http.Server{Handler: f, Protocols: &protocols, ReadHeaderTimeout: time.Minute}
	go func() { _ = srv.Serve(ln) }()
	f.say(map[string]any{"event": "ready", "network": f.cfg.Listen.Network, "address": ln.Addr().String(), "version": "fake" + f.mode.Version, "warnings": []string{}, "targets": f.mode.Targets})
	node, _ := json.Marshal(f.cfg.Node)
	rules := string(node)
	for in.Scan() {
		var c struct {
			ID       uint64          `json:"id"`
			Op       string          `json:"op"`
			Function json.RawMessage `json:"function"`
			Node     json.RawMessage `json:"node"`

			door
			Functions map[string]access `json:"functions"`
		}
		if err := json.Unmarshal(in.Bytes(), &c); err != nil {
			f.say(map[string]any{"event": "fatal", "error": err.Error()})
			os.Exit(1)
		}
		f.mu.Lock()
		deaf := f.mode.Deaf && len(f.fns) > 0
		f.mu.Unlock()
		if deaf && (c.Op == "node" || c.Op == "api") {
			select {}
		}
		switch c.Op {
		case "deploy":
			s := &spec{}
			dec := json.NewDecoder(bytes.NewReader(c.Function))
			dec.DisallowUnknownFields()
			if err := dec.Decode(s); err != nil {
				os.Exit(9)
			}
			f.note("deploy %s %s", s.ID, s.Version)
			go f.deploy(c.ID, s)
		case "remove":
			var id string
			_ = json.Unmarshal(c.Function, &id)
			f.note("remove %s", id)
			f.mu.Lock()
			delete(f.fns, id)
			delete(f.api, id)
			f.mu.Unlock()
			f.say(map[string]any{"event": "reply", "id": c.ID})
		case "api":
			f.mu.Lock()
			merge(f.api, c.Functions)
			f.mu.Unlock()
			for id, a := range c.Functions {
				f.note("api %d %s %s %s %d", os.Getpid(), c.Address, c.Key, id, a.Ends)
			}
			f.say(map[string]any{"event": "reply", "id": c.ID})
		case "node":
			if string(c.Node) != rules {
				rules = string(c.Node)
				f.note("node %s", rules)
			}
			f.say(map[string]any{"event": "reply", "id": c.ID})
		case "drain":
			f.note("drain %d", os.Getpid())
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration(f.cfg.DrainMs)*time.Millisecond)
				defer cancel()
				_ = srv.Shutdown(ctx)
				os.Exit(0)
			}()
		}
	}
}

// deploy does what the component's bytes say: "refuse <why>", "crash",
// "stopped" (the first time, as by a SIGTERM) or "slow <ms>", then anything.
func (f *fakeProcess) deploy(id uint64, s *spec) {
	unused := ""
	reply := func(why string) {
		e := map[string]any{"event": "reply", "id": id, "error": why, "unused": unused}
		if why == "" {
			e["exports"] = []string{"http", "queue"}
		}
		f.say(e)
	}
	b, err := os.ReadFile(s.Path)
	if err != nil {
		reply("reading the function's artifact: " + err.Error())
		return
	}
	if sum := sha256.Sum256(b); "sha256:"+hex.EncodeToString(sum[:]) != s.Digest {
		reply("the function's artifact on disk changed")
		return
	}
	word, rest, _ := strings.Cut(string(b), " ")
	arg, _, _ := strings.Cut(rest, ";")
	switch {
	case word == "refuse":
		reply(arg)
		return
	case word == "slow":
		n, _ := strconv.Atoi(arg)
		time.Sleep(time.Duration(n) * time.Millisecond)
	case word == "stopped":
		if os.Mkdir(filepath.Join(f.dir, "stopped"), 0o700) == nil {
			os.Exit(143)
		}
	case word == "crash" || f.mode.Crash == s.ID:
		time.Sleep(20 * time.Millisecond) // the others answer first
		_, _ = fmt.Fprintln(os.Stderr, "thread panicked")
		os.Exit(101)
	}
	if c := s.Compiled; c != nil {
		if code, err := os.ReadFile(c.Path); err == nil {
			sum := sha256.Sum256(code)
			key, _ := hex.DecodeString(c.Key)
			sig, _ := hex.DecodeString(c.Signature)
			if ed25519.Verify(key, fmt.Appendf(nil, "kild-wasm-compiled-v1\n%s\n%s\nsha256:%x\n%d", s.Digest, c.Target, sum, len(code)), sig) {
				f.note("shared %s", s.ID)
			} else {
				unused = "its signature does not match"
			}
		} else if !os.IsNotExist(err) {
			unused = err.Error()
		}
	}
	f.mu.Lock()
	f.fns[s.ID] = s
	f.mu.Unlock()
	reply("")
}

// precompile answers with what it was asked to compile.
func (f *fakeProcess) precompile() {
	in := bufio.NewReader(os.Stdin)
	line, _ := in.ReadString('\n')
	var order struct {
		Target                string
		MaxBytes, MemoryBytes uint64
		Threads               int
		Sandbox               string
	}
	dec := json.NewDecoder(strings.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&order); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code, _ := io.ReadAll(in)
	f.note("precompile %s", order.Target)
	if bytes.HasPrefix(code, []byte("bomb")) {
		_, _ = fmt.Fprintln(os.Stderr, "out of memory")
		os.Exit(1)
	}
	_, _ = fmt.Printf("%s for %s", code, order.Target)
}

// ServeHTTP answers for a function. The path says how the call goes.
func (f *fakeProcess) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := r.Header.Get
	id, inv := h("X-Kild-Fn-Id"), h("X-Kild-Fn-Invocation")
	refuse := func(status int, word, why string) {
		w.Header().Set("X-Kild-Fn-Error", word)
		w.Header().Set("X-Kild-Fn-Result", result(status, why, 0))
		w.WriteHeader(status)
		_, _ = io.WriteString(w, why+"\n")
	}
	sig := fnstream.Sign(f.key, id, inv, h("X-Kild-Fn-Trigger"), h("X-Kild-Fn-Timeout"), h("X-Kild-Fn-Time"), r.Method, r.RequestURI, h("Traceparent"))
	f.mu.Lock()
	again := f.seen[inv]
	s := f.fns[id]
	api := f.api[id]
	f.mu.Unlock()
	switch {
	case sig != h("X-Kild-Fn-Signature"):
		refuse(401, fnstream.Unauthorized, "the signature does not match")
		return
	case again:
		refuse(401, fnstream.Unauthorized, "invocation "+inv+" already ran")
		return
	case s == nil || r.URL.Path == "/lost":
		refuse(404, fnstream.NotFound, "the runner has no function "+id)
		return
	}
	f.mu.Lock()
	f.busy[id]++
	over := f.busy[id] > int(s.Concurrency) //nolint:gosec // small
	f.seen[inv] = !over
	f.mu.Unlock()
	defer func() { f.mu.Lock(); f.busy[id]--; f.mu.Unlock() }()
	if over {
		w.Header().Set("Retry-After", "3")
		refuse(429, fnstream.Busy, "all calls this function may answer at once are running (limits.concurrency)")
		return
	}
	n, _ := strconv.Atoi(r.URL.Query().Get("n"))
	timeout, _ := strconv.Atoi(h("X-Kild-Fn-Timeout"))
	lines := uint32(0)
	line := func(text string) {
		lines++
		f.say(map[string]any{"event": "log", "function": id, "level": "info", "text": text, "time": time.Now().UnixMilli(), "invocation": inv})
	}
	body, _ := io.ReadAll(r.Body)
	end := ""
	out := []byte(nil)
	switch r.URL.Path {
	case "/crash":
		_, _ = fmt.Fprintln(os.Stderr, "a hole in the runner")
		os.Exit(134)
	case "/wait":
		select {
		case <-time.After(time.Duration(min(n, timeout)) * time.Millisecond):
		case <-r.Context().Done():
			f.note("stopped %s", inv)
			return
		}
		if n > timeout {
			refuse(504, fnstream.Timeout, "the function did not finish within its time (limits.timeoutMs)")
			return
		}
	case "/big":
		out = bytes.Repeat([]byte("x"), n)
	case "/half":
		out, end = []byte("half"), "the function crashed (a panic or an abort): see its logs"
	case "/log":
		for i := range n {
			line(fmt.Sprintf("line %d of %s", i+1, inv))
		}
	case "/late": // the lines come after the answer
		lines = 2
		defer func() {
			go func() {
				time.Sleep(80 * time.Millisecond)
				line("late 1")
				line("late 2")
			}()
		}()
	}
	if out == nil {
		out, _ = json.Marshal(map[string]any{"pid": os.Getpid(), "spec": s, "api": api, "method": r.Method, "uri": r.RequestURI, "host": r.Host, "header": r.Header, "body": string(body)})
	}
	w.Header().Set("Trailer", "X-Kild-Fn-Result")
	w.Header().Set("X-Answer", "yes")
	_, _ = w.Write(out)
	w.Header().Set("X-Kild-Fn-Result", result(200, end, lines))
	if f.mode.Dropped > 0 {
		f.say(map[string]any{"event": "dropped", "function": s.ID, "lines": f.mode.Dropped})
	}
}

func result(status int, why string, lines uint32) string {
	raw, _ := proto.Marshal(&functionv1.InvokeResponse{Status: uint32(status), Error: why, DurationMs: 3, Usage: &functionv1.Usage{LogLines: lines, PeakMemoryBytes: 65536}}) //nolint:gosec // small
	return base64.StdEncoding.EncodeToString(raw)
}

// ---- what the tests use ----

type bench struct {
	*testing.T
	r     *Runner
	c     functionv1connect.FunctionServiceClient
	state string
	bin   string // the fake's directory
	log   testLog
}

// fakeBinary puts the fake into dir. A copy is a new file, as an update makes it.
func fakeBinary(t *testing.T, dir string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(dir, exeName("f-wasm"))
	src, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(to+".new", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		t.Fatal(err)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
	_ = os.Rename(to, to+rand.Text()+".old") // Windows cannot replace a program that runs
	if err := os.Rename(to+".new", to); err != nil {
		t.Fatal(err)
	}
	return to
}

func newBench(t *testing.T, over string) *bench {
	t.Helper()
	b := &bench{T: t, state: t.TempDir(), bin: t.TempDir()}
	fakeBinary(t, b.bin)
	b.open(over)
	return b
}

// config is the settings for the fake: fast, with over on top.
func (b *bench) config(over string) *Config {
	b.Helper()
	cfg, err := parse(nil)
	if err != nil {
		b.Fatal(err)
	}
	cfg.Binary, cfg.HostCheckMs, cfg.StartTimeoutMs, cfg.DrainMs, cfg.CompileTimeoutMs = filepath.Join(b.bin, exeName("f-wasm")), 100, 10_000, 5000, 10_000
	if over != "" {
		if err := json.Unmarshal([]byte(over), cfg); err != nil {
			b.Fatal(err)
		}
	}
	return cfg
}

func (b *bench) open(over string) {
	b.Helper()
	if b.log.t == nil {
		b.log.t = b.T
	}
	r := newRunner(b.state, slog.New(slog.NewTextHandler(&b.log, nil)))
	mux := http.NewServeMux()
	mux.Handle(functionv1connect.NewFunctionServiceHandler(&service{r: r}))
	srv := httptest.NewServer(mux)
	b.Cleanup(func() { srv.Close(); r.close() })
	if err := r.configure(b.Context(), b.config(over)); err != nil {
		b.Fatal(err)
	}
	b.r, b.c = r, functionv1connect.NewFunctionServiceClient(srv.Client(), srv.URL)
}

type testLog struct {
	t   *testing.T
	mu  sync.Mutex
	all []byte
}

func (l *testLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	l.all = append(l.all, p...)
	l.mu.Unlock()
	l.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}

func (b *bench) mode(m fakeMode) {
	b.Helper()
	raw, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(b.bin, "mode"), raw, 0o600); err != nil {
		b.Fatal(err)
	}
}

func (b *bench) journal() string {
	raw, _ := os.ReadFile(filepath.Join(b.bin, "journal"))
	return string(raw)
}

func component(code string) *functionv1.Artifact {
	sum := sha256.Sum256([]byte(code))
	return &functionv1.Artifact{Digest: "sha256:" + hex.EncodeToString(sum[:]), Size: uint64(len(code)), MediaType: artifactType}
}

func manifestOf(id, version, code string) *functionv1.Manifest {
	return &functionv1.Manifest{FunctionId: id, Version: version, Artifact: component(code), TriggerToken: "tok", Env: map[string]string{"A": "1", "KILD_TELEMETRY": "{}"}}
}

func (b *bench) upload(art *functionv1.Artifact, chunks ...string) error {
	up := b.c.PutArtifact(b.Context())
	_ = up.Send(&functionv1.PutArtifactRequest{Msg: &functionv1.PutArtifactRequest_Artifact{Artifact: art}})
	for _, c := range chunks {
		_ = up.Send(&functionv1.PutArtifactRequest{Msg: &functionv1.PutArtifactRequest_Chunk{Chunk: []byte(c)}})
	}
	_, err := up.CloseAndReceive()
	return err
}

func (b *bench) tryDeploy(m *functionv1.Manifest) (*functionv1.DeployResponse, error) {
	res, err := b.c.Deploy(b.Context(), connect.NewRequest(&functionv1.DeployRequest{Manifest: m}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// deploy uploads code and deploys it.
func (b *bench) deploy(id, version, code string) *functionv1.Deployment {
	b.Helper()
	if err := b.upload(component(code), code); err != nil {
		b.Fatal(err)
	}
	res, err := b.tryDeploy(manifestOf(id, version, code))
	if err != nil {
		b.Fatal(err)
	}
	if res.MissingArtifact || res.Deployment.State != "running" {
		b.Fatalf("deploy of %s: %v", id, res)
	}
	return res.Deployment
}

func (b *bench) invoke(id, path string) (*functionv1.InvokeResponse, error) {
	p, q, _ := strings.Cut(path, "?")
	res, err := b.c.Invoke(b.Context(), connect.NewRequest(&functionv1.InvokeRequest{FunctionId: id, Request: &functionv1.HttpRequest{Method: "POST", Path: p, Query: q}}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

type echoed struct {
	Pid                     int
	Spec                    spec
	API                     access
	Method, URI, Host, Body string
	Header                  http.Header
}

func (b *bench) echo(id string) echoed {
	b.Helper()
	res, err := b.invoke(id, "/")
	if err != nil {
		b.Fatal(err)
	}
	return b.read(res)
}

func (b *bench) read(res *functionv1.InvokeResponse) echoed {
	b.Helper()
	var e echoed
	if err := json.Unmarshal(res.Body, &e); err != nil || res.Status != 200 {
		b.Fatalf("answer %d %q (%s)", res.Status, res.Body, res.Error)
	}
	return e
}

func (b *bench) state1(id string) *functionv1.Deployment {
	b.Helper()
	res, err := b.c.List(b.Context(), connect.NewRequest(&functionv1.ListRequest{}))
	if err != nil {
		b.Fatal(err)
	}
	for _, d := range res.Msg.Deployments {
		if d.FunctionId == id {
			return d
		}
	}
	return nil
}

func (b *bench) eventually(what string, ok func() bool) {
	b.Helper()
	for end := time.Now().Add(15 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			b.Fatalf("never happened: %s\njournal:\n%s", what, b.journal())
		}
	}
}

func wantErr(t *testing.T, err error, code connect.Code, parts ...string) {
	t.Helper()
	if err == nil || connect.CodeOf(err) != code {
		t.Errorf("error %v, want %s", err, code)
		return
	}
	for _, p := range parts {
		if !strings.Contains(err.Error(), p) {
			t.Errorf("error %q does not say %q", err, p)
		}
	}
}
