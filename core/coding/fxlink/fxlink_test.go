package fxlink_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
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

	"github.com/lu2000luk/kild/core/coding/fxlink"
	"github.com/lu2000luk/kild/core/nodes/link"
)

// TestMain: this program is also the fx that the helper runs.
func TestMain(m *testing.M) {
	if as := os.Getenv("FXLINK_TEST"); as != "" {
		os.Exit(fx(as))
	}
	os.Exit(m.Run())
}

func fx(as string) int {
	switch as {
	case "facts": // what it was started with
		in, _ := io.ReadAll(os.Stdin)
		dir, _ := os.Getwd()
		file, _ := os.ReadFile(os.Getenv("SETTINGS"))
		_ = json.NewEncoder(os.Stdout).Encode(map[string]string{"args": strings.Join(os.Args[1:], " "), "stdin": string(in), "dir": filepath.Base(dir), "file": string(file)})
		fmt.Fprintln(os.Stderr, "a word on stderr")
		return 3
	case "ask": // the model, as often as FXLINK_ASKS says, all at once
		base, _ := os.ReadFile(os.Getenv("SETTINGS"))
		var wg sync.WaitGroup
		for range len(os.Getenv("FXLINK_ASKS")) {
			wg.Go(func() {
				res, err := http.Post(string(base)+"/chat/completions", "application/json", strings.NewReader("hello"))
				if err != nil {
					fmt.Println("error", err)
					return
				}
				b, _ := io.ReadAll(res.Body)
				fmt.Printf("%d %s\n", res.StatusCode, b)
			})
		}
		wg.Wait()
		res, err := http.Post(strings.TrimSuffix(string(base), "/v1")+"/v1/models", "", nil)
		if err == nil {
			fmt.Println("models", res.StatusCode)
		}
	case "echo": // says back what it reads, line by line
		for in := bufio.NewReader(os.Stdin); ; {
			line, err := in.ReadString('\n')
			if err != nil {
				fmt.Print("the end")
				return 0
			}
			fmt.Print(line)
		}
	case "polite": // ends when it is told to
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, syscall.SIGTERM)
		fmt.Println("ready")
		<-stop
		fmt.Println("bye")
		return 143
	case "deaf":
		signal.Ignore(syscall.SIGTERM)
		fmt.Println("ready")
		time.Sleep(time.Minute)
	case "leaves": // something behind that holds its output open
		self, _ := os.Executable()
		c := exec.Command(self)
		c.Env, c.Stdout, c.Stderr = append(os.Environ(), "FXLINK_TEST=deaf"), os.Stdout, os.Stderr
		_ = c.Start()
		_ = os.WriteFile(os.Getenv("SETTINGS"), fmt.Append(nil, c.Process.Pid), 0o600)
	}
	return 0
}

// kild is the other end: what it says to run, what it hears and when it says stop.
type kild struct {
	run    fxlink.Run
	tells  func(say func(string)) // what it gives fx to read
	model  http.HandlerFunc
	stop   chan struct{}
	ready  chan struct{} // closed at fx's first output
	mu     sync.Mutex
	output bytes.Buffer
}

func (k *kild) said() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.output.String()
}

// start runs the helper against k. cut ends the connection between them.
func start(t *testing.T, k *kild) (ended <-chan int, errs *bytes.Buffer, cut func()) {
	t.Helper()
	k.stop, k.ready = make(chan struct{}), make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+fxlink.PathRun, func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(k.run) })
	mux.HandleFunc("GET "+fxlink.PathInput, func(w http.ResponseWriter, r *http.Request) {
		if k.tells == nil {
			<-r.Context().Done()
			return
		}
		k.tells(func(line string) {
			_, _ = io.WriteString(w, line)
			w.(http.Flusher).Flush()
		})
	})
	mux.HandleFunc("GET "+fxlink.PathStop, func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-k.stop:
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("POST "+fxlink.PathOutput, func(_ http.ResponseWriter, r *http.Request) {
		first := sync.OnceFunc(func() { close(k.ready) })
		for b := make([]byte, 4096); ; {
			n, err := r.Body.Read(b)
			k.mu.Lock()
			k.output.Write(b[:n])
			k.mu.Unlock()
			if n > 0 {
				first()
			}
			if err != nil {
				return
			}
		}
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != fxlink.PathModel || k.model == nil {
			t.Errorf("Kild was asked for %s", r.URL)
			return
		}
		k.model(w, r)
	})
	here, there := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = link.Serve(ctx, here, mux, 2*time.Second, 32) }()
	code := make(chan int, 1)
	errs = &bytes.Buffer{}
	go func() { code <- fxlink.Help(there, there, errs, 2*time.Second); _ = there.Close() }()
	t.Cleanup(func() { cancel(); _ = here.Close(); _ = there.Close() })
	return code, errs, func() { cancel(); _ = here.Close() }
}

func me(t *testing.T, as string, env ...string) fxlink.Run {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "deep", "settings.json")
	return fxlink.Run{Args: []string{self, "one", "two words"}, Env: append(env, "FXLINK_TEST="+as, "SETTINGS="+file), Dir: t.TempDir(),
		Files: map[string]string{file: fxlink.Base}, AtOnce: 2, GraceMs: 200}
}

func wait(t *testing.T, ended <-chan int) int {
	t.Helper()
	select {
	case code := <-ended:
		return code
	case <-time.After(20 * time.Second):
		t.Fatal("the helper runs on")
		return 0
	}
}

func TestRunsWhatItIsTold(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	k := &kild{run: me(t, "facts")}
	k.tells, k.run.Port = func(say func(string)) { say("the "); say("task\n") }, taken.Addr().(*net.TCPAddr).Port
	k.run.Files = map[string]string{strings.TrimPrefix(k.run.Env[1], "SETTINGS="): `{"base_url":"` + fxlink.Base + `"}`}
	ended, errs, _ := start(t, k)
	if code := wait(t, ended); code != 3 {
		t.Fatalf("exit code %d: %s", code, errs)
	}
	var got map[string]string
	if err := json.Unmarshal([]byte(k.said()), &got); err != nil {
		t.Fatalf("%v: %s", err, k.said())
	}
	if got["args"] != "one two words" || got["stdin"] != "the task\n" || got["dir"] != filepath.Base(k.run.Dir) {
		t.Errorf("it ran with %v", got)
	}
	// Another port, as something has the one it was to take.
	if !strings.HasPrefix(got["file"], `{"base_url":"http://127.0.0.1:`) || strings.Contains(got["file"], fmt.Sprint(k.run.Port)) {
		t.Errorf("settings %s", got["file"])
	}
	if !strings.Contains(errs.String(), "a word on stderr") {
		t.Errorf("stderr %q", errs)
	}
	for file := range k.run.Files {
		st, err := os.Stat(file)
		if err != nil || runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
			t.Errorf("%v, %v", st, err)
		}
	}
}

// TestTellsItMore: what Kild says reaches fx at once, and the end of that is the end of fx's input.
func TestTellsItMore(t *testing.T) {
	k := &kild{run: me(t, "echo")}
	k.tells = func(say func(string)) {
		for i, line := range []string{"one\n", "two\n"} {
			say(line)
			for deadline := time.Now().Add(20 * time.Second); strings.Count(k.said(), "\n") <= i; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Errorf("fx did not read %q", line)
					return
				}
			}
		}
	}
	ended, errs, _ := start(t, k)
	if code := wait(t, ended); code != 0 || k.said() != "one\ntwo\nthe end" {
		t.Errorf("exit code %d, it said %q: %s", code, k.said(), errs)
	}
}

// TestPassesTheModelOn: no more requests at once than it may, and only to the model.
func TestPassesTheModelOn(t *testing.T) {
	var now, most atomic.Int32
	k := &kild{run: me(t, "ask", "FXLINK_ASKS=......"), model: func(w http.ResponseWriter, r *http.Request) {
		n := now.Add(1)
		defer now.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		b, _ := io.ReadAll(r.Body)
		_, _ = fmt.Fprintf(w, "%s %s,", r.Method, b)
		w.(http.Flusher).Flush()
		time.Sleep(50 * time.Millisecond)
		_, _ = io.WriteString(w, "the end")
	}}
	ended, errs, _ := start(t, k)
	if code := wait(t, ended); code != 0 {
		t.Fatalf("exit code %d: %s", code, errs)
	}
	if n := strings.Count(k.said(), "200 POST hello,the end\n"); n != 6 || most.Load() != 2 || !strings.Contains(k.said(), "models 404") {
		t.Errorf("%d answers, %d at once: %s", n, most.Load(), k.said())
	}
}

// TestEnds: fx ends when Kild says so, and when Kild is gone; one that does not listen is killed.
func TestEnds(t *testing.T) {
	for _, as := range []string{"polite", "deaf"} {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, lost %v", as, lost), func(t *testing.T) {
				t.Parallel()
				k := &kild{run: me(t, as)}
				ended, errs, cut := start(t, k)
				select {
				case <-k.ready:
				case code := <-ended:
					t.Fatalf("exit code %d: %s", code, errs)
				case <-time.After(20 * time.Second):
					t.Fatal("fx did not start")
				}
				from := time.Now()
				if lost {
					cut()
				} else {
					close(k.stop)
				}
				code := wait(t, ended)
				if took := time.Since(from); took > 10*time.Second {
					t.Errorf("it took %s", took)
				}
				want := []int{143, 128 + int(syscall.SIGKILL)}[slices.Index([]string{"polite", "deaf"}, as)]
				if lost {
					want = fxlink.Trouble
				}
				if runtime.GOOS != "windows" && code != want { // which has no SIGTERM
					t.Errorf("exit code %d, want %d: %s", code, want, errs)
				}
				if as == "polite" && !lost && runtime.GOOS != "windows" && !strings.HasSuffix(k.said(), "bye\n") {
					t.Errorf("its last words are missing: %q", k.said())
				}
			})
		}
	}
}

// TestDoesNotWaitForWhatFxLeaves: a process that holds fx's output open is not waited for.
func TestDoesNotWaitForWhatFxLeaves(t *testing.T) {
	k := &kild{run: me(t, "leaves")}
	ended, errs, _ := start(t, k)
	code := wait(t, ended)
	pid := 0
	b, _ := os.ReadFile(strings.TrimPrefix(k.run.Env[1], "SETTINGS="))
	if _, err := fmt.Sscan(string(b), &pid); err == nil {
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Kill()
		}
	}
	if code != 0 || pid == 0 {
		t.Errorf("exit code %d, process %d: %s", code, pid, errs)
	}
}

func TestSaysWhatIsWrong(t *testing.T) {
	k := &kild{run: me(t, "facts")}
	k.run.Args[0] = filepath.Join(t.TempDir(), "fx")
	ended, errs, _ := start(t, k)
	if code := wait(t, ended); code != fxlink.Trouble || !strings.HasPrefix(errs.String(), "kild-fx: ") || !strings.Contains(errs.String(), "fx") {
		t.Errorf("exit code %d: %s", code, errs)
	}
	var out, said bytes.Buffer
	if code := fxlink.Help(strings.NewReader(""), &out, &said, time.Second); code != fxlink.Trouble || said.Len() == 0 {
		t.Errorf("without Kild: exit code %d: %s", code, &said)
	}
}
