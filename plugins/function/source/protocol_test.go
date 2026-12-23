package source

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

// presets/README.md as a table, over every preset. KILD_TEST_PRESETS says how the functions run:
//
//	""       as processes: Go, and Node, Bun and Python when they are installed
//	local    the same, with Java, .NET and Rust when they are installed
//	docker   all nine, each built with its Dockerfile and run like the container backend runs it
const envPresets = "KILD_TEST_PRESETS"

const testToken = "a-token"

var docker = os.Getenv(envPresets) == "docker"

// instance is one running function.
type instance struct {
	preset, url string
	log         func() string
	term        func() // SIGTERM
	wait        func(time.Duration) (int, error)
}

// started has the running functions by preset and folder, so that tests share them.
var started sync.Map

func TestMain(m *testing.M) {
	code := m.Run()
	started.Range(func(_, v any) bool {
		if v.(*starting).in != nil {
			v.(*starting).in.kill()
		}
		return true
	})
	for _, d := range tempDirs {
		_ = os.RemoveAll(d)
	}
	os.Exit(code)
}

type starting struct {
	sync.Once
	in  *instance
	err error
}

var tempDirs []string

var tempLock sync.Mutex

func tempDir() string {
	d, err := os.MkdirTemp("", "kild-preset-*")
	if err != nil {
		panic(err)
	}
	tempLock.Lock()
	defer tempLock.Unlock()
	tempDirs = append(tempDirs, d)
	return d
}

func (in *instance) kill() {
	in.term()
	_, _ = in.wait(15 * time.Second)
}

var errNoTool = errors.New("not installed")

// function starts the files once and shares it; what is not installed is skipped.
func function(t *testing.T, preset, name string, files func() []*functionv1.File) *instance {
	t.Helper()
	v, _ := started.LoadOrStore(preset+"/"+name, &starting{})
	s := v.(*starting)
	s.Do(func() { s.in, s.err = start1(preset, name, files()) })
	if errors.Is(s.err, errNoTool) {
		t.Skipf("%s is not run here (%s=%q)", preset, envPresets, os.Getenv(envPresets))
	}
	if s.err != nil {
		t.Fatal(s.err)
	}
	return s.in
}

func start1(preset, name string, files []*functionv1.File) (*instance, error) {
	m := &functionv1.Manifest{FunctionId: "res_test_" + preset, Version: "dep_1", Preset: preset, Entry: entries[preset], Files: files, TriggerToken: "tests"}
	if d := (planner{}).Check(m); len(d.D.Errors) > 0 {
		return nil, fmt.Errorf("the check refuses the fixture: %v", d.D.Errors)
	}
	var in *instance
	var err error
	if docker {
		in, err = startDocker(m, name)
	} else {
		in, err = startLocal(m)
	}
	if err != nil {
		return nil, err
	}
	in.preset = preset
	for end := time.Now().Add(90 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if strings.Contains(in.log(), " listening on :") {
			return in, nil
		}
		if time.Now().After(end) {
			in.kill()
			return nil, fmt.Errorf("%s never listened:\n%s", preset, in.log())
		}
	}
}

// entries are the fixtures' entry files.
var entries = map[string]string{"node": "index.js", "bun": "index.js", "python": "main.py", "go": "function.go", "rust": "src/lib.rs", "php": "index.php", "ruby": "function.rb", "java": "Function.java", "dotnet": "Function.cs"}

func fixture(t *testing.T, preset string) func() []*functionv1.File {
	return func() []*functionv1.File {
		dir := preset
		if preset == "bun" {
			dir = "node"
		}
		return readFiles(t, os.DirFS("testdata/"+dir))
	}
}

func readFiles(t *testing.T, dir fs.FS) (files []*functionv1.File) {
	t.Helper()
	err := fs.WalkDir(dir, ".", func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || strings.HasSuffix(p, "-error.txt") {
			return err
		}
		b, err := fs.ReadFile(dir, p)
		files = append(files, &functionv1.File{Path: p, Content: b})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func writeFiles(dir string, files []*functionv1.File) error {
	for _, f := range files {
		p := filepath.Join(dir, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, f.Content, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// ---- as processes ----

func freePort() string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	defer func() { _ = ln.Close() }()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return port
}

// steps runs commands in dir; the first that fails ends it with its output.
func steps(dir string, env []string, cmds ...[]string) error {
	for _, c := range cmds {
		cmd := exec.Command(c[0], c[1:]...)
		cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%s: %w\n%s", strings.Join(c, " "), err, out)
		}
	}
	return nil
}

func startLocal(m *functionv1.Manifest) (*instance, error) {
	tools := map[string]string{"node": "node", "bun": "bun", "python": "python3", "go": "go"}
	if os.Getenv(envPresets) == "local" {
		tools["java"], tools["dotnet"], tools["rust"] = "javac", "dotnet", "cargo"
	}
	tool := tools[m.Preset]
	if tool == "python3" && runtime.GOOS == "windows" {
		tool = "python"
	}
	if tool == "" {
		return nil, errNoTool
	}
	if _, err := exec.LookPath(tool); err != nil {
		return nil, errNoTool
	}
	root := tempDir()
	app, kild := filepath.Join(root, "app"), filepath.Join(root, "kild")
	if err := writeFiles(app, m.Files); err != nil {
		return nil, err
	}
	put := func(kv ...string) error {
		var fs []*functionv1.File
		for i := 0; i < len(kv); i += 2 {
			fs = append(fs, &functionv1.File{Path: kv[i], Content: []byte(kv[i+1])})
		}
		return writeFiles(root, fs)
	}
	var cmd []string
	var err error
	exe := filepath.Join(kild, "function")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	slash := filepath.ToSlash
	switch m.Preset {
	case "node", "bun":
		cmd, err = []string{tool, filepath.Join(kild, "shim.mjs")}, put("kild/shim.mjs", string(shimJS))
	case "python":
		cmd, err = []string{tool, filepath.Join(kild, "kild.py")}, put("kild/kild.py", string(shimPy))
	case "go":
		cmd = []string{exe}
		if contentOf(m, "go.mod") == "" {
			err = put("app/go.mod", "module "+goModule+"\n\ngo 1.24\n")
		}
		err = errors.Join(err, put("app/"+goMain+"/shim.go", shimFile("go/shim.go.txt"), "app/"+goMain+"/main.go", goMainFile(m)),
			steps(app, []string{"GOWORK=off", "GOFLAGS="}, []string{"go", "build", "-buildvcs=false", "-o", exe, "./" + goMain}))
	case "java":
		classes := filepath.Join(kild, "classes")
		cmd = []string{"java", "-cp", classes, "kild.Shim"}
		err = errors.Join(put("kild/Shim.java", shimFile("java/Shim.java")),
			steps(app, nil, []string{"javac", "-encoding", "UTF-8", "-d", classes, filepath.Join(kild, "Shim.java"), "Function.java"}))
	case "dotnet":
		cmd = []string{"dotnet", filepath.Join(kild, "out", "kild-shim.dll")}
		err = errors.Join(put("app/function.csproj", shimFile("dotnet/function.csproj"), "kild/shim/Program.cs", dotnetProgram(m), "kild/shim/Kild.csproj", dotnetProject(slash(filepath.Join(app, "function.csproj")))),
			steps(app, []string{"DOTNET_CLI_TELEMETRY_OPTOUT=1", "DOTNET_NOLOGO=1"}, []string{"dotnet", "publish", filepath.Join(kild, "shim", "Kild.csproj"), "-c", "Release", "-o", filepath.Join(kild, "out"), "-nologo", "-maxcpucount:1", "-nodeReuse:false", "-p:UseSharedCompilation=false"}))
	case "rust":
		cmd = []string{filepath.Join(root, "target", "debug", "kild-function"+filepath.Ext(exe))}
		err = errors.Join(put("kild/shim/Cargo.toml", strings.ReplaceAll(rustManifest(m), `"/app"`, `"`+slash(app)+`"`), "kild/shim/src/shim.rs", shimFile("rust/shim.rs"), "kild/shim/src/main.rs", rustMain(m)),
			steps(app, []string{"CARGO_BUILD_JOBS=2"}, []string{"cargo", "build", "--manifest-path", filepath.Join(kild, "shim", "Cargo.toml"), "--target-dir", filepath.Join(root, "target")}))
	}
	if err != nil {
		return nil, err
	}
	port := freePort()
	env := []string{"PORT=" + port, "KILD_ENTRY=" + filepath.Join(app, filepath.FromSlash(m.Entry)), "GREETING=hello", "KILD_TRIGGER_TOKEN=" + testToken, "KILD_CLASS=Function", "PYTHONUNBUFFERED=1"}
	c := exec.Command(cmd[0], cmd[1:]...)
	c.Dir, c.Env = app, append(os.Environ(), env...)
	if m.Preset == "java" { // start.sh does this in the image
		c.Env = append(c.Env, "KILD_TRIGGER_TOKEN=")
		c.Stdin = strings.NewReader(testToken + "\n")
	}
	var out lockedBuffer
	c.Stdout, c.Stderr = &out, &out
	if err := c.Start(); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	return &instance{url: "http://127.0.0.1:" + port, log: out.String,
		term: func() {
			if runtime.GOOS == "windows" { // it has no signals for other processes; node and java may be launchers of the real one
				_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(c.Process.Pid)).Run()
			} else {
				_ = c.Process.Signal(syscall.SIGTERM)
			}
		},
		wait: func(d time.Duration) (int, error) {
			select {
			case err := <-done:
				done <- err
				return c.ProcessState.ExitCode(), nil
			case <-time.After(d):
				_ = c.Process.Kill()
				return 0, fmt.Errorf("still running after %s", d)
			}
		}}, nil
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.ReplaceAll(l.b.String(), "\r\n", "\n") // Windows
}

// ---- in Docker ----

// dockerBuild builds m as the engine does: the Dockerfile, and the files in files/ beside it.
func dockerBuild(m *functionv1.Manifest, tag string) (string, error) {
	dir := tempDir()
	df, err := Dockerfile(&Config{}, m, 8080)
	if err == nil {
		var files []*functionv1.File
		for _, f := range m.Files {
			files = append(files, &functionv1.File{Path: "files/" + f.Path, Content: f.Content})
		}
		err = writeFiles(dir, append(files, &functionv1.File{Path: "Dockerfile", Content: []byte(df)}))
	}
	if err != nil {
		return "", err
	}
	cmd := exec.Command("docker", "buildx", "build", "--load", "--progress=plain", "-t", tag, dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("docker build of %s: %w\n%s", m.Preset, err, out)
	}
	return string(out), nil
}

func startDocker(m *functionv1.Manifest, name string) (*instance, error) {
	tag := "kild-test-preset-" + m.Preset + ":" + name
	if _, err := dockerBuild(m, tag); err != nil {
		return nil, err
	}
	// As c/docker runs it: no capabilities, no new privileges, an init is not there.
	out, err := exec.Command("docker", "run", "-d", "-p", "127.0.0.1::8080", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--memory=512m",
		"-e", "GREETING=hello", "-e", "KILD_TRIGGER_TOKEN="+testToken, tag).Output()
	if err != nil {
		return nil, fmt.Errorf("docker run %s: %w", tag, err)
	}
	id := strings.TrimSpace(string(out))
	run := func(args ...string) string {
		b, _ := exec.Command("docker", args...).CombinedOutput()
		return strings.TrimSpace(string(b))
	}
	addr, _, _ := strings.Cut(run("port", id, "8080/tcp"), "\n")
	return &instance{url: "http://" + addr, log: func() string { return run("logs", id) },
		term: func() { run("kill", "--signal=TERM", id) },
		wait: func(d time.Duration) (int, error) {
			defer run("rm", "-f", id)
			ctx, cancel := context.WithTimeout(context.Background(), d)
			defer cancel()
			b, err := exec.CommandContext(ctx, "docker", "wait", id).Output()
			if err != nil {
				return 0, fmt.Errorf("still running after %s: %w", d, err)
			}
			var code int
			_, err = fmt.Sscan(string(b), &code)
			return code, err
		}}, nil
}

// ---- the table ----

type call struct {
	method, path, body string
	header             http.Header
	status             int
	want               map[string]string // header → value
	contains           []string          // the answer's body has these
	logs               string            // the function logged this
}

func trigger(kind, body string) call {
	return call{method: "POST", path: "/", body: body, header: http.Header{"X-Kild-Trigger": {kind}, "X-Kild-Trigger-Token": {testToken}}}
}

func (c call) expect(status int, contains ...string) call {
	c.status, c.contains = status, contains
	return c
}
func (c call) logged(s string) call     { c.logs = s; return c }
func (c call) answers(k, v string) call { c.want = map[string]string{k: v}; return c }

const problemType = "application/problem+json"

var protocol = map[string]call{
	"get":                  {method: "GET", path: "/echo?name=a%20b&x=1", status: 200, contains: []string{`"method":"GET"`, `"path":"/echo"`, `"query":"name=a%20b&x=1"`, `"body":""`, `"greeting":"hello"`, `"token":null`, `"trigger":null`}},
	"post":                 {method: "POST", path: "/echo", body: `{"a":"é"}`, status: 200, contains: []string{`"method":"POST"`, `"body":"{\"a\":\"é\"}"`}},
	"delete":               {method: "DELETE", path: "/a/b.c", status: 200, contains: []string{`"method":"DELETE"`, `"path":"/a/b.c"`}},
	"headers":              {method: "GET", path: "/headers", status: 201, want: map[string]string{"x-one": "1", "content-type": "text/plain", "set-cookie": "a=1|b=2"}, contains: []string{"made"}},
	"empty":                {method: "GET", path: "/empty", status: 204},
	"throws":               call{method: "GET", path: "/throw"}.expect(500, `"title":"The function threw"`, "boom. The stack trace is in the function's logs.").answers("content-type", problemType).logged("boom"),
	"foreign trigger":      {method: "POST", path: "/echo", header: http.Header{"X-Kild-Trigger": {"schedule"}, "X-Kild-Trigger-Token": {"guess"}}, status: 200, contains: []string{`"trigger":null`}},
	"trigger, no token":    {method: "POST", path: "/echo", header: http.Header{"X-Kild-Trigger": {"queue"}}, status: 200, contains: []string{`"trigger":null`}},
	"schedule":             trigger("schedule", `{"cron":"*/5 * * * *","scheduledTime":1790000000000}`).expect(204).answers("x-kild-retry", "true").logged("scheduled */5 * * * * 1790000000000"),
	"schedule, defaults":   trigger("schedule", `not json`).expect(204).logged("scheduled  1"),
	"schedule, null":       trigger("schedule", `null`).expect(204).logged("scheduled  1"),
	"any method":           {method: "PROPFIND", path: "/echo", status: 200, contains: []string{`"method":"PROPFIND"`}},
	"schedule throws":      trigger("schedule", `{"cron":"throw","scheduledTime":1}`).expect(500, `"title":"The function threw"`, "boom").answers("content-type", problemType),
	"queue":                trigger("queue", `{"queue":"mail","messages":[{"id":"m1","body":{"retry":true},"attempts":2,"timestamp":1790000000000},{"id":"m2","body":{},"attempts":1,"timestamp":1790000000000}]}`).expect(200, `{"retry":["m1"]}`).answers("content-type", "application/json").logged("message m1 2 of mail"),
	"queue, nothing again": trigger("queue", `{"queue":"mail","messages":[{"id":"m3","body":{}}]}`).expect(200, `{"retry":[]}`).logged("message m3 1 of mail"),
	"queue, no messages":   trigger("queue", ``).expect(200, `{"retry":[]}`),
	"queue throws":         trigger("queue", `{"queue":"mail","messages":[{"id":"m4","body":{"throw":true}}]}`).expect(500, "boom"),
	"unknown trigger":      trigger("email", `{}`).expect(400, `"title":"Unknown trigger"`, "email is not one of schedule, queue."),
}

// noKeepAlive: Go sends a GET again when a kept connection closes under it, and the tests count calls.
var client = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 30 * time.Second}

func (c call) do(t *testing.T, in *instance) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(c.method, in.url+c.path, strings.NewReader(c.body))
	if err != nil {
		t.Fatal(err)
	}
	if c.header != nil {
		req.Header = c.header.Clone()
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatalf("%v\n%s", err, in.log())
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("the answer was cut after %q: %v", b, err)
	}
	return res, string(b)
}

func (c call) check(t *testing.T, in *instance) {
	t.Helper()
	res, body := c.do(t, in)
	if res.StatusCode != c.status {
		t.Fatalf("status %d, want %d: %s\n%s", res.StatusCode, c.status, body, in.log())
	}
	if kind := res.Header.Get("content-type"); strings.Contains(kind, "json") {
		var v any
		if err := json.Unmarshal([]byte(body), &v); err != nil {
			t.Errorf("not JSON: %v: %s", err, body)
		}
		var b bytes.Buffer
		e := json.NewEncoder(&b) // one spelling for nine encoders
		e.SetEscapeHTML(false)
		_ = e.Encode(v)
		body = b.String()
	}
	for _, want := range c.contains {
		if !strings.Contains(body, want) {
			t.Errorf("the answer lacks %s: %s", want, body)
		}
	}
	if (c.status == 204 || c.status == 304) && body != "" {
		t.Errorf("a %d has the body %q", c.status, body)
	}
	for k, want := range c.want {
		if got := strings.Join(res.Header.Values(k), "|"); got != want && !strings.HasPrefix(got, want+";") {
			t.Errorf("%s is %q, want %q", k, got, want)
		}
	}
	if c.logs != "" {
		eventually(t, "the log has "+c.logs, func() bool { return strings.Contains(in.log(), c.logs) })
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Errorf("not so after 5 s: %s", what)
			return
		}
	}
}

// each runs f for every preset with its fixture.
func each(t *testing.T, f func(t *testing.T, in *instance)) {
	for _, preset := range Presets {
		t.Run(preset, func(t *testing.T) { f(t, function(t, preset, "fixture", fixture(t, preset))) })
	}
}

func TestPresetProtocol(t *testing.T) {
	each(t, func(t *testing.T, in *instance) {
		for name, c := range protocol {
			t.Run(name, func(t *testing.T) { c.check(t, in) })
		}
		t.Run("no-retry", func(t *testing.T) {
			if in.preset == "go" || in.preset == "rust" {
				t.Skip("a handler has no way to say it")
			}
			trigger("schedule", `{"cron":"no-retry","scheduledTime":1}`).expect(204).answers("x-kild-retry", "false").check(t, in)
		})
		if in.preset == "php" { // "or die()" in a handler: the messages are not done
			t.Run("exit", func(t *testing.T) {
				trigger("schedule", `{"cron":"exit","scheduledTime":1}`).expect(500, "called exit or die").check(t, in)
			})
		}
		t.Run("HEAD", func(t *testing.T) {
			res, body := call{method: "HEAD", path: "/headers"}.do(t, in)
			if res.StatusCode != 201 || body != "" || res.Header.Get("x-one") != "1" {
				t.Errorf("%d %q %v", res.StatusCode, body, res.Header)
			}
		})
		t.Run("chunked body", func(t *testing.T) {
			req, _ := http.NewRequest("POST", in.url+"/echo", struct{ io.Reader }{strings.NewReader("one two")}) // no length known
			res, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = res.Body.Close() }()
			if b, _ := io.ReadAll(res.Body); !strings.Contains(string(b), "one two") {
				t.Errorf("the body did not arrive: %s", b)
			}
		})
		t.Run("one connection", func(t *testing.T) { // an answer never leaves something for the next one
			keep := &http.Client{Transport: &http.Transport{MaxConnsPerHost: 1}, Timeout: 20 * time.Second}
			defer keep.CloseIdleConnections()
			for _, p := range []string{"/empty", "/headers", "/throw", "/echo", "/empty", "/echo"} {
				res, err := keep.Get(in.url + p)
				if err != nil {
					t.Fatal(p, err)
				}
				_, _ = io.Copy(io.Discard, res.Body)
				_ = res.Body.Close()
				if want := map[string]int{"/empty": 204, "/headers": 201, "/throw": 500, "/echo": 200}[p]; res.StatusCode != want {
					t.Errorf("%s: %d", p, res.StatusCode)
				}
			}
		})
	})
}

// TestHandlerPanic: a handler that fails is a 500, and the process answers the next call (edge case 5).
func TestHandlerPanic(t *testing.T) {
	each(t, func(t *testing.T, in *instance) {
		for range 3 {
			protocol["throws"].check(t, in)
			protocol["queue throws"].check(t, in)
			protocol["get"].check(t, in)
		}
		if n := strings.Count(in.log(), " listening on :"); n != 1 {
			t.Errorf("the process started %d times", n)
		}
	})
}

// TestPresetStreaming: an answer arrives as it is made, a cut one is seen as cut, and no call is made twice (edge case 9).
func TestPresetStreaming(t *testing.T) {
	each(t, func(t *testing.T, in *instance) {
		marks := 0
		calls := func(p string) int {
			t.Helper()
			marks++ // the log arrives later than the answer: once this call is in it, the ones before are too
			mark := fmt.Sprintf("/mark%d", marks)
			if res, err := client.Get(in.url + mark); err == nil {
				_ = res.Body.Close()
			}
			eventually(t, "the log has "+mark, func() bool { return strings.Contains(in.log()+"\n", "called "+mark+"\n") })
			return strings.Count(in.log()+"\n", "called "+p+"\n")
		}
		before := calls("/stream")
		res, err := client.Get(in.url + "/stream")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		first := make([]byte, 4)
		if _, err := io.ReadFull(res.Body, first); err != nil || string(first) != "one\n" {
			t.Fatalf("%q %v", first, err)
		}
		at := time.Now()
		rest, err := io.ReadAll(res.Body)
		if err != nil || string(rest) != "two\n" {
			t.Errorf("the rest is %q %v", rest, err)
		}
		if waited := time.Since(at); waited < 500*time.Millisecond {
			t.Errorf("the first line came with the last, %s apart: the answer is not streamed", waited)
		}
		if n := calls("/stream"); n != before+1 { // the answer is whole, so a second call would be there
			t.Errorf("/stream was called %d times for one request", n-before)
		}

		before = calls("/cut")
		cut, err := client.Get(in.url + "/cut")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cut.Body.Close() }()
		if b, err := io.ReadAll(cut.Body); err == nil {
			t.Errorf("a cut answer looks whole: %q", b)
		} else if string(b) != "one\n" {
			t.Errorf("before the cut came %q", b)
		}
		eventually(t, "the log says why it was cut", func() bool { return strings.Contains(in.log(), "cut here") })
		if n := calls("/cut"); n != before+1 {
			t.Errorf("/cut was called %d times for one request", n-before)
		}

		if slices.Contains([]string{"go", "rust", "java", "dotnet"}, in.preset) { // the others send every part at once
			// The handler wrote, did not flush and failed. A client that kept its connection sends
			// a GET again when that closes without a byte, so what was written must arrive.
			keep := &http.Client{Transport: &http.Transport{MaxConnsPerHost: 1}, Timeout: 20 * time.Second}
			defer keep.CloseIdleConnections()
			if res, err := keep.Get(in.url + "/empty"); err == nil {
				_, _ = io.Copy(io.Discard, res.Body)
				_ = res.Body.Close()
			}
			before = calls("/early")
			early, err := keep.Get(in.url + "/early")
			if err == nil {
				_, err = io.ReadAll(early.Body)
				_ = early.Body.Close()
			}
			if err == nil && early.StatusCode < 500 {
				t.Error("an answer that failed before its first flush looks whole")
			}
			if n := calls("/early"); n != before+1 {
				t.Errorf("/early was called %d times for one request", n-before)
			}
		}

		// A client that leaves takes nothing with it.
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "GET", in.url+"/stream", nil)
		if res, err := client.Do(req); err == nil {
			_, _ = io.ReadAll(res.Body)
			_ = res.Body.Close()
		}
		protocol["get"].check(t, in)
	})
}

// TestIdleConnection: a function does not close a connection that waits. Kild's router
// does, and closed by both, a call could be sent into one that is just being closed.
func TestIdleConnection(t *testing.T) {
	conns := map[string]net.Conn{}
	get := func(t *testing.T, preset string) {
		t.Helper()
		c := conns[preset]
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.WriteString(c, "GET /empty HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		res, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil || res.StatusCode != 204 {
			t.Fatalf("%v %v", res, err)
		}
	}
	each(t, func(t *testing.T, in *instance) {
		if in.preset == "php" {
			t.Skip("a worker answers one connection, so it keeps none (apache.conf)")
		}
		c, err := net.Dial("tcp", strings.TrimPrefix(in.url, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		conns[in.preset] = c
		get(t, in.preset)
	})
	time.Sleep(7 * time.Second) // Node's own limit is 5
	for preset, c := range conns {
		t.Run(preset+" later", func(t *testing.T) { get(t, preset); _ = c.Close() })
	}
}

// TestUnfinishedRequests: clients that never send the rest of a request hold nobody else up.
func TestUnfinishedRequests(t *testing.T) {
	each(t, func(t *testing.T, in *instance) {
		if in.preset == "php" {
			t.Skip("each takes a worker until RequestReadTimeout (apache.conf)")
		}
		for range 100 {
			c, err := net.Dial("tcp", strings.TrimPrefix(in.url, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			_, _ = io.WriteString(c, "POST /echo HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\nabc")
		}
		protocol["get"].check(t, in)
	})
}

// special has functions for what only Node, Bun and Python do with an answer: the others' servers and types refuse it.
var special = map[string]string{
	"js": `import http from "node:http";
import zlib from "node:zlib";
const zipped = zlib.gzipSync("a page ".repeat(50));
const other = http.createServer((q, s) => s.writeHead(200, { "content-encoding": "gzip", "content-length": zipped.length, "x-from": "other" }).end(zipped)).listen(0);
export default {
  fetch(req) {
    switch (new URL(req.url).pathname) {
      case "/pass": return fetch("http://127.0.0.1:" + other.address().port);
      case "/nothing": return;
      case "/failed": return Response.error();
      case "/longer": return new Response("too long", { headers: { "content-length": "3" } });
      case "/shorter": return new Response("short", { headers: { "content-length": "9" } });
      case "/none": return new Response(null, { headers: { "content-length": "9" } });
      default: return new Response("ok");
    }
  },
};
`,
	"python": `from __future__ import annotations
import sys
from dataclasses import dataclass
from kild import Response

@dataclass
class Item:
    name: str

async def leaves():
    sys.exit(3)

async def works():
    return "ok"

def fetch(request, env, ctx):
    return {
        "/exit": leaves,
        "/smuggle": lambda: Response("", 302, {"location": "/a\r\nset-cookie: b=1"}),
        "/letters": lambda: Response("", 200, {"x-name": "日本"}),
        "/status": lambda: Response("", "none"),
        "/number": lambda: Response(5),
    }.get(request.path, works)()
`,
}

func TestSpecialAnswers(t *testing.T) {
	start := func(t *testing.T, preset string) *instance {
		text := special["js"]
		if preset == "python" {
			text = special[preset]
		}
		return function(t, preset, "special", func() []*functionv1.File { return []*functionv1.File{{Path: entries[preset], Content: []byte(text)}} })
	}
	get := func(path string) call { return call{method: "GET", path: path} }
	for _, preset := range []string{"node", "bun"} {
		t.Run(preset, func(t *testing.T) {
			in := start(t, preset)
			get("/pass").expect(200, strings.Repeat("a page ", 50)).answers("x-from", "other").check(t, in)
			get("/nothing").expect(500, "fetch() returned undefined, not a Response").check(t, in)
			get("/failed").expect(500, "fetch() returned Response.error()").check(t, in)
			get("/none").expect(200).check(t, in)
			for _, path := range []string{"/longer", "/shorter"} { // never as if it were whole, and nothing is left for the next answer
				if res, err := client.Get(in.url + path); err == nil {
					b, err := io.ReadAll(res.Body)
					_ = res.Body.Close()
					if err == nil && path == "/shorter" {
						t.Errorf("%s: %q looks whole", path, b)
					}
				}
				eventually(t, "the log says what is wrong", func() bool { return strings.Contains(in.log(), path[1:]+" than its content-length") })
			}
		})
	}
	t.Run("python", func(t *testing.T) {
		in := start(t, "python")
		for path, why := range map[string]string{"/smuggle": "'location' has a line break", "/letters": "'x-name' has a line break or a character", "/status": "ValueError", "/number": "the body is of type int", "/exit": "SystemExit: 3"} {
			get(path).expect(500, why).answers("set-cookie", "").check(t, in)
			get("/").expect(200, "ok").check(t, in)
		}
	})
}

// only has a function per preset with nothing but the schedule handler.
var only = map[string]string{
	"node":   "export default { scheduled() {} };\n",
	"bun":    "export default { scheduled() {} };\n",
	"python": "def scheduled(event, env, ctx): pass\n",
	"go":     "package function\n\nimport \"context\"\n\nfunc Scheduled(ctx context.Context, event map[string]any) error { return nil }\n",
	"rust":   "pub async fn scheduled(_event: std::collections::HashMap<String, serde_json::Value>) {}\n",
	"php":    "<?php\nfunction scheduled($event) {}\n",
	"ruby":   "SCHEDULED = ->(event) { }\n",
	"java":   "public class Function { public void scheduled(java.util.Map<String, Object> event) {} }\n",
	"dotnet": "public class Function { public void Scheduled(System.Text.Json.JsonElement tick) {} }\n",
}

// TestPresetWithoutHandler: a function that lacks a handler builds, and says which one is missing.
func TestPresetWithoutHandler(t *testing.T) {
	for _, preset := range Presets {
		t.Run(preset, func(t *testing.T) {
			in := function(t, preset, "only", func() []*functionv1.File {
				files := []*functionv1.File{{Path: entries[preset], Content: []byte(only[preset])}}
				if preset == "go" { // older than what the shim needs
					files = append(files, &functionv1.File{Path: "go.mod", Content: []byte("module old.test/function\n\ngo 1.18\n")})
				}
				if preset == "rust" {
					files = append(files, &functionv1.File{Path: "Cargo.toml", Content: []byte("[package]\nname = \"function\"\nversion = \"0.1.0\"\nedition = \"2024\"\n\n[dependencies]\nserde_json = \"1\"\n")})
				}
				return files
			})
			trigger("schedule", `{}`).expect(204).check(t, in)
			trigger("queue", `{}`).expect(501, `"title":"No queue handler"`).answers("content-type", problemType).check(t, in)
			if preset != "php" { // the file itself answers there
				call{method: "GET", path: "/"}.expect(501, `"title":"No fetch handler"`).answers("content-type", problemType).check(t, in)
			}
		})
	}
}

// TestPresetStarter: what a new function starts with works, all three handlers of it.
func TestPresetStarter(t *testing.T) {
	for _, preset := range Presets {
		if entry, _ := Starter("", preset); entry == "" {
			continue // core/functions has it
		}
		t.Run(preset, func(t *testing.T) {
			if preset == "rust" && !docker {
				t.Skip("compiled in Docker only: it is the slowest")
			}
			if preset == "go" && !docker && runtime.Version() < "go1.27" {
				t.Skip("the starter's go.mod asks for the version in the image, and " + runtime.Version() + " is older")
			}
			in := function(t, preset, "starter", func() []*functionv1.File { _, files := Starter("", preset); return files })
			call{method: "GET", path: "/?name=Ada%20L"}.expect(200, "Hello, Ada L!").check(t, in)
			trigger("schedule", `{"cron":"0 * * * *","scheduledTime":1}`).expect(204).logged("0 * * * *").check(t, in)
			trigger("queue", `{"queue":"mail","messages":[{"id":"m1","body":{"to":"ada"}}]}`).expect(200, `{"retry":[]}`).logged("ada").check(t, in)
		})
	}
}

// TestPresetShutdown: SIGTERM lets a call in progress finish, an idle connection does not hold the process, and the exit code is 0.
func TestPresetShutdown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no SIGTERM")
	}
	for _, preset := range Presets {
		t.Run(preset, func(t *testing.T) {
			in := function(t, preset, "fixture-stop", fixture(t, preset)) // its own: it ends here
			idle, err := net.Dial("tcp", strings.TrimPrefix(in.url, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = idle.Close() }()
			keep := &http.Client{}
			if res, err := keep.Get(in.url + "/empty"); err == nil {
				_, _ = io.Copy(io.Discard, res.Body)
				_ = res.Body.Close() // stays open, idle
			}
			got := make(chan string, 1)
			go func() {
				res, err := client.Get(in.url + "/slow")
				if err != nil {
					got <- err.Error()
					return
				}
				defer func() { _ = res.Body.Close() }()
				b, err := io.ReadAll(res.Body)
				got <- fmt.Sprint(string(b), err)
			}()
			eventually(t, "/slow runs", func() bool { return strings.Contains(in.log(), "called /slow") })
			at := time.Now()
			in.term()
			if s := <-got; s != "done<nil>" {
				t.Errorf("the call in progress ended with %s", s)
			}
			code, err := in.wait(12 * time.Second)
			if err != nil || code != 0 {
				t.Errorf("exit code %d, %v\n%s", code, err, in.log())
			}
			if d := time.Since(at); d > 8*time.Second {
				t.Errorf("it took %s to stop: an idle connection held it", d)
			}
		})
	}
}

// ---- builds: Docker only ----

func needsDocker(t *testing.T) {
	if !docker {
		t.Skipf("builds images: %s=docker (just test-presets)", envPresets)
	}
}

// TestPresetBuilds builds functions with what a build could trip over: 5 MB of files, odd names, a dependency.
func TestPresetBuilds(t *testing.T) {
	needsDocker(t)
	for _, preset := range Presets {
		t.Run(preset, func(t *testing.T) {
			in := function(t, preset, "odd", func() []*functionv1.File {
				return append(append(fixture(t, preset)(), oddFiles...), &functionv1.File{Path: "data/large.txt", Content: bytes.Repeat([]byte("0123456789abcde\n"), 5<<16)})
			})
			protocol["get"].check(t, in)
			protocol["schedule"].check(t, in)
			protocol["queue"].check(t, in)
			out, err := exec.Command("docker", "run", "--rm", "--entrypoint", "sh", "kild-test-preset-"+preset+":odd", "-c", `cd /app && cat data/large.txt | wc -c && find . -type f && ls /tmp/owned /owned 2>/dev/null; id -u`).Output()
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range append(slices.Clone(oddFiles), &functionv1.File{Path: entries[preset]}) {
				if !strings.Contains(string(out), "./"+f.Path+"\n") {
					t.Errorf("%q is not in the image", f.Path)
				}
			}
			if !strings.Contains(string(out), "5242880") || strings.Contains(string(out), "/owned") || !strings.HasSuffix(string(out), "\n10001\n") {
				t.Errorf("%.2000s", out)
			}
		})
	}
}

// broken has a function per compiled preset with a mistake, and where it is.
var broken = map[string]struct{ code, at string }{
	"go":     {"package function\n\nimport \"net/http\"\n\nfunc Handle(w http.ResponseWriter, r *http.Request) {\n\tmissing()\n}\n", "function.go:6:2: "},
	"rust":   {"pub async fn scheduled(_event: serde_json::Value) {\n    missing();\n}\n", "src/lib.rs:2:5: "},
	"java":   {"public class Function {\n  public void scheduled(java.util.Map<String, Object> event) {\n    missing();\n  }\n}\n", "Function.java:3: "},
	"dotnet": {"public class Function\n{\n    public void Scheduled(object tick)\n    {\n        Missing();\n    }\n}\n", "Function.cs:5:9: "},
}

// TestCompileErrorBuild is TestCompileErrorLocation with the real compilers.
func TestCompileErrorBuild(t *testing.T) {
	needsDocker(t)
	for preset, b := range broken {
		t.Run(preset, func(t *testing.T) {
			files := []*functionv1.File{{Path: entries[preset], Content: []byte(b.code)}}
			if preset == "rust" {
				_, starter := Starter("", "rust")
				files = append(files, starter[slices.IndexFunc(starter, func(f *functionv1.File) bool { return f.Path == "Cargo.toml" })])
			}
			out, err := dockerBuild(&functionv1.Manifest{FunctionId: "res_test_" + preset, Preset: preset, Entry: entries[preset], Files: files, TriggerToken: "tests"}, "kild-test-preset-"+preset+":broken")
			if err == nil {
				t.Fatal("it builds")
			}
			// BuildKit writes "#12 0.345 " before each line; the first one of the step is the user's.
			lines := regexp.MustCompile(`(?m)^#\d+ [\d.]+ (.*)$`).FindAllStringSubmatch(out, -1)
			if i := slices.IndexFunc(lines, func(l []string) bool { return strings.HasPrefix(l[1], b.at) }); i < 0 {
				t.Errorf("no line starts with %q:\n%s", b.at, out)
			}
		})
	}
}
