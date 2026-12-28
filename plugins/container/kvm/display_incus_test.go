//go:build linux && incus

package kvm

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// display: a browser with the viewer of Kild's page shows a machine's screen,
// types into it, points at it, and follows a change of its size (D396).
//
//	KILD_TEST_DISPLAY=<directory> with the page, the driver and playwright-core;
//	                              pictures of what it saw are put there too

type browser struct {
	*testing.T
	in  io.Writer
	out *bufio.Reader
	dir string

	failed func() // says more, before the test ends
}

func (b *browser) do(what map[string]any, value any) {
	b.Helper()
	line, _ := json.Marshal(what)
	if _, err := fmt.Fprintf(b.in, "%s\n", line); err != nil {
		b.Fatal(err)
	}
	b.answer(value)
}

func (b *browser) answer(value any) {
	b.Helper()
	line, err := b.out.ReadBytes('\n')
	if err != nil {
		b.Fatalf("the browser is gone: %v", err)
	}
	var a struct {
		OK    bool
		Error string
		Value json.RawMessage
	}
	if err := json.Unmarshal(line, &a); err != nil || !a.OK {
		b.Fatalf("the browser: %s %v", a.Error, err)
	}
	if value != nil {
		if err := json.Unmarshal(a.Value, value); err != nil {
			b.Fatal(err)
		}
	}
}

func (b *browser) shot(name string) {
	b.Helper()
	b.do(map[string]any{"shot": filepath.Join(b.dir, name+".png")}, nil)
}

type looked struct {
	Width, Height, Colours int
	Shown                  bool
	At                     [][3]int
}

// until looks at the picture until it is as asked for.
func (b *browser) until(what string, ok func(*looked) bool) *looked {
	b.Helper()
	var l *looked
	for end := time.Now().Add(40 * time.Second); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		l = nil
		b.do(map[string]any{"js": "look([0.07, 0.3], [0.5, 0.3], [0.93, 0.3])"}, &l)
		if l != nil && ok(l) {
			return l
		}
	}
	var log any
	b.do(map[string]any{"js": "({log, end: window.end, canvases: canvases()})"}, &log)
	b.shot("failed")
	var raw string
	b.do(map[string]any{"js": "raw()"}, &raw)
	_ = os.WriteFile(filepath.Join(b.dir, "failed-stream.txt"), []byte(raw), 0o644)
	if b.failed != nil {
		b.failed()
	}
	b.Fatalf("the picture is not %s: %+v\n%v", what, l, log)
	return nil
}

func (r *realHost) isReady(h string) bool {
	res, err := r.vms.List(r.Context(), connect.NewRequest(&containerv1.ListRequest{}))
	return err == nil && slices.ContainsFunc(res.Msg.Workloads, func(w *containerv1.Workload) bool { return w.Handle == h && ready(w) })
}

// look opens a machine's screen in a browser.
func (r *realHost) look(h, dir string) *browser {
	r.Helper()
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.Dir(dir)))
	mux.HandleFunc("/socket", func(w http.ResponseWriter, req *http.Request) {
		ws, err := websocket.Accept(w, req, nil)
		if err != nil {
			return
		}
		defer func() { _ = ws.CloseNow() }()
		st := r.vms.PortForward(req.Context())
		defer func() { _ = st.CloseRequest(); _ = st.CloseResponse() }()
		if err := st.Send(&containerv1.PortForwardRequest{Msg: &containerv1.PortForwardRequest_Start{Start: &containerv1.PortForwardStart{Handle: h, Display: true}}}); err != nil {
			r.Logf("open channel %s: %v", req.URL.Query().Get("channel"), err)
			return
		}
		go func() {
			defer func() { _ = st.CloseRequest() }()
			for {
				_, p, err := ws.Read(req.Context())
				if err != nil || st.Send(&containerv1.PortForwardRequest{Msg: &containerv1.PortForwardRequest_Data{Data: p}}) != nil {
					return
				}
			}
		}()
		for {
			m, err := st.Receive()
			if err != nil {
				r.Logf("channel %s ended: %v", req.URL.Query().Get("channel"), err)
				return
			}
			if p := m.GetData(); len(p) > 0 && ws.Write(req.Context(), websocket.MessageBinary, p) != nil {
				return
			}
		}
	})
	srv := httptest.NewServer(mux)
	r.Cleanup(srv.Close)

	cmd := exec.CommandContext(r.Context(), "node", filepath.Join(dir, "drive.mjs"), srv.URL)
	cmd.Stderr = r.Output()
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		r.Fatal(err)
	}
	r.Cleanup(func() { _ = in.Close(); _ = cmd.Wait() })
	b := &browser{T: r.T, in: in, out: bufio.NewReader(out), dir: dir}
	b.answer(nil)
	return b
}

func (r *realHost) display() {
	dir := os.Getenv("KILD_TEST_DISPLAY")
	if dir == "" {
		r.Skip("KILD_TEST_DISPLAY is not set: no browser to look with")
	}
	ctx := r.Context()
	step := func(name string) { r.Logf("%s  %s", time.Now().Format(time.TimeOnly), name) }
	s := r.machine("screen", "")
	h := r.apply(r.vms, s).Handle

	// The firmware is on the screen before there is a system.
	r.until(r.vms, h, "on", func(w *containerv1.Workload) bool { return w.State == running })
	// The terminal tab is open, as it is when somebody presses "Open display".
	text1 := r.vms.Exec(ctx)
	defer func() { _ = text1.CloseRequest(); _ = text1.CloseResponse() }()
	if err := text1.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Start{Start: &containerv1.ExecStart{Handle: h, Tty: true, Cols: 80, Rows: 24}}}); err != nil {
		r.Fatal(err)
	}
	var mu sync.Mutex
	var said strings.Builder
	go func() {
		for {
			m, err := text1.Receive()
			if err != nil {
				r.Logf("%s  the text console ended: %v", time.Now().Format(time.TimeOnly), err)
				return
			}
			mu.Lock()
			said.Write(m.GetStdout())
			mu.Unlock()
		}
	}()
	console := func(want string) {
		r.Helper()
		for end := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
			mu.Lock()
			all := said.String()
			mu.Unlock()
			if strings.Contains(all, want) {
				return
			}
			if time.Now().After(end) {
				r.Errorf("the text console did not say %q: %q", want, all[max(0, len(all)-800):])
				return
			}
		}
	}
	time.Sleep(time.Second)
	step("the browser opens its screen")
	b := r.look(h, dir)
	early := b.until("there", func(l *looked) bool { return l.Shown })
	b.shot("1-early")
	console("screen is open")
	r.Logf("early: %+v", early)

	for n, end := 0, time.Now().Add(3*time.Minute); !r.isReady(h); time.Sleep(time.Second) {
		if n++; n%5 == 0 {
			b.shot(fmt.Sprintf("1-boot-%02d", n/5))
		}
		if time.Now().After(end) {
			mu.Lock()
			r.Logf("the console: %q", said.String())
			mu.Unlock()
			r.Fatal("it does not come up")
		}
	}
	r.must(h, "ls -l /dev/dri /dev/vcs1 /dev/input || true; cat /proc/fb /sys/class/drm/*/modes 2>/dev/null | head; dmesg | grep -i 'drm\\|virtio_gpu\\|framebuffer' | tail -20; true")
	// Incus starts another QEMU when the system reboots, as this one does on its
	// first start: the viewer hears it, and opens the screen again.
	var again any
	b.do(map[string]any{"js": "window.end ? (open(), log) : null"}, &again)
	r.Logf("after the first start: %v", again)
	b.until("there after the first start", func(l *looked) bool { return l.Shown })
	// This system has a login on its serial port only.
	r.must(h, "(setsid /sbin/getty 38400 tty1 </dev/null >/dev/null 2>&1 &); true")
	text := func() string { return r.must(h, "cat /dev/vcs1 | tr -d '\\000' | fold -w 160 | tail -n 100") }
	for end := time.Now().Add(time.Minute); !strings.Contains(text(), "login:"); time.Sleep(time.Second) {
		if time.Now().After(end) {
			b.shot("failed")
			r.Fatalf("no login prompt on its screen:\n%s", text())
		}
	}
	l := b.until("text", func(l *looked) bool { return l.Colours > 1 })
	b.shot("2-login")
	r.Logf("login: %+v", l)

	step("the keyboard")
	b.do(map[string]any{"js": "view.focus()"}, nil)
	b.do(map[string]any{"keys": []string{"Shift+KeyK", "KeyI", "KeyL", "KeyD", "Minus", "KeyB", "KeyY", "Shift+Minus", "Digit7"}}, nil)
	b.do(map[string]any{"js": "view.type('~typed|/', 20)"}, nil)
	for end := time.Now().Add(20 * time.Second); !strings.Contains(text(), "Kild-by_7~typed|/"); time.Sleep(time.Second) {
		if time.Now().After(end) {
			b.shot("failed")
			r.Errorf("the keys did not arrive:\n%s", text())
			break
		}
	}
	b.shot("3-typed")

	step("the mouse")
	r.must(h, "cat /proc/bus/input/devices; (for i in /dev/input/event*; do timeout 20 cat $i > /tmp/$(basename $i) & done; wait) >/dev/null 2>&1 &")
	time.Sleep(2 * time.Second)
	b.do(map[string]any{"move": []int{100, 100}}, nil)
	b.do(map[string]any{"move": []int{400, 300}}, nil)
	b.do(map[string]any{"click": []int{640, 400}}, nil)
	time.Sleep(20 * time.Second)
	// struct input_event: 16 bytes of time, type, code, value. 3 is an absolute position, 1 a button (0x110: left).
	events := r.must(h, "cd /tmp; for i in event*; do echo $i; od -An -v -t u2 -w24 $i | awk '{print $9, $10, $9 == 1 ? $11 : \"\"}' | sort | uniq -c; done")
	r.Logf("%s", events)
	if !strings.Contains(events, " 3 0 ") || !strings.Contains(events, " 1 272 1") {
		r.Errorf("no position or no click arrived")
	}

	step("a picture through Incus")
	pic, err := r.vms.VmScreenshot(ctx, connect.NewRequest(&containerv1.VmScreenshotRequest{Handle: h}))
	if err != nil {
		r.Error(err)
	} else {
		_ = os.WriteFile(filepath.Join(dir, "4-incus.png"), pic.Msg.Png, 0o644)
	}

	step("a change of size that the viewer asks for")
	// SPICE passes it on once the machine's agent has opened its port, and here this does what spice-vdagentd does.
	r.must(h, "for p in /dev/vport*; do case $(cat /sys/class/virtio-ports/$(basename $p)/name) in com.redhat.spice.0) (sleep 600 <>$p) >/dev/null 2>&1 & ;; esac; done; true")
	const modes = "cat /sys/class/drm/card*-Virtual-1/modes | head -1"
	was := r.must(h, modes)
	b.do(map[string]any{"js": "view.resize(1024, 640)"}, nil)
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(time.Second) {
		now := r.must(h, modes)
		if now == "1024x640" {
			break
		}
		if time.Now().After(end) {
			r.Errorf("the graphics card was not told: its first mode is %s, and was %s", now, was)
			break
		}
	}
	time.Sleep(2 * time.Second)
	var after any
	b.do(map[string]any{"js": "({log, size})"}, &after)
	r.Logf("after asking for a size: %v", after)
	b.shot("5-asked")

	step("a change of size that the machine makes")
	b.failed = func() {
		pic, err := r.vms.VmScreenshot(ctx, connect.NewRequest(&containerv1.VmScreenshotRequest{Handle: h}))
		if err == nil {
			_ = os.WriteFile(filepath.Join(dir, "failed-incus.png"), pic.Msg.Png, 0o644)
		}
		r.Logf("modetest: %s; %v", r.must(h, "cat /tmp/modetest; ps | grep modetest"), err)
	}
	r.must(h, "apk add --no-cache libdrm-tests")
	_, _, _ = r.run(r.vms, h, "id=$(modetest -M virtio_gpu -c | awk '$3==\"connected\"{print $1; exit}'); (sleep 25 | modetest -M virtio_gpu -s $id:800x600 > /tmp/modetest 2>&1) >/dev/null 2>&1 &")
	bars := b.until("800x600 colour bars", func(l *looked) bool { return l.Width == 800 && l.Height == 600 && l.Colours > 6 && l.Shown })
	b.shot("6-bars")
	for n := range 2 {
		r.must(h, "pkill sleep; pkill modetest; sleep 1; true")
		_, _, _ = r.run(r.vms, h, "id=$(modetest -M virtio_gpu -c | awk '$3==\"connected\"{print $1; exit}'); (sleep 200 | modetest -M virtio_gpu -s $id:800x600 > /tmp/modetest 2>&1) >/dev/null 2>&1 &")
		b.until(fmt.Sprintf("colour bars, time %d", n), func(l *looked) bool { return l.Width == 800 && l.Height == 600 && l.Colours > 6 && l.Shown })
	}
	r.Logf("bars: %+v; %s", bars, r.must(h, "cat /tmp/modetest"))

	var canvases int
	b.do(map[string]any{"js": "atOnce()"}, &canvases)
	if canvases != 1 {
		r.Errorf("two sizes in one message leave %d canvases", canvases)
	}

	step("again after a break")
	b.do(map[string]any{"js": "view.close()"}, nil)
	console("The console is back")
	time.Sleep(time.Second)
	if err := text1.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Stdin{Stdin: []byte("\r")}}); err != nil {
		r.Error(err)
	}
	console("login:")
	b.do(map[string]any{"js": "open()"}, nil)
	b.until("there again", func(l *looked) bool { return l.Shown && l.Colours > 1 })
	b.shot("7-again")

	step("somebody else opens it")
	b.do(map[string]any{"js": "window.first = view; open()"}, nil)
	b.until("there for the second", func(l *looked) bool { return l.Shown })
	b.do(map[string]any{"js": "({log, end: window.end})"}, &after)
	r.Logf("two at once: %v", after)
	b.shot("8-two")

	step("too large")
	b.do(map[string]any{"js": "view.close(); history.replaceState(0, '', '?pixels=1000'); open(); new Promise((f) => setTimeout(f, 3000))"}, nil)
	var end struct{ Why string }
	b.do(map[string]any{"js": "window.end"}, &end)
	if end.Why != "too_large" {
		r.Errorf("a picture above the limit: %+v", end)
	}

	step("it is shut down")
	b.do(map[string]any{"js": "history.replaceState(0, '', '?'); open()"}, nil)
	b.until("there before the end", func(l *looked) bool { return l.Shown })
	if _, err := r.vms.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: h, Force: true})); err != nil {
		r.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	b.do(map[string]any{"js": "({log, end: window.end})"}, &after)
	r.Logf("after the power was cut: %v", after)
	if !strings.Contains(fmt.Sprint(after), "end:map[") {
		r.Error("the viewer did not hear that the machine is off")
	}
	b.shot("9-off")
}
