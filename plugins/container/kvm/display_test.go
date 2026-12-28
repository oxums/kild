package kvm

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/sdk/go/portfwd"
)

// The screen (D396): its connections share one operation of Incus, and the
// text console steps aside for them and comes back.
func TestVmDisplay(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	in := box(t, f, c)
	text := openExec(t, c, &containerv1.ExecStart{Handle: in.Name, Tty: true, Cols: 80, Rows: 24})
	in.console <- "box login: "
	until(t, text, "box login: ")

	channel := func() (*portfwd.Stream, func()) {
		t.Helper()
		st, reset, err := portfwd.OpenDisplay(t.Context(), c, in.Name)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(reset)
		return st, reset
	}
	echo := func(st *portfwd.Stream, what string) {
		t.Helper()
		if err := st.Send(&containerv1.PortForwardRequest{Msg: &containerv1.PortForwardRequest_Data{Data: []byte(what)}}); err != nil {
			t.Fatal(err)
		}
		for got := ""; got != what; {
			m, err := st.Receive()
			if err != nil {
				t.Fatalf("after %q: %v", got, err)
			}
			got += string(m.GetData())
		}
	}
	first, end1 := channel()
	second, end2 := channel()
	echo(first, "main")
	echo(second, "picture")
	if n := len(f.sent("POST", "/console")); n < 2 || n > 20 { // the text, and the screen once it was let go
		t.Errorf("%d console operations", n)
	}
	until(t, text, "screen is open")
	made := len(f.sent("POST", "/console"))
	end1()
	echo(second, "still there")
	end2()
	until(t, text, "The console is back")
	in.console <- "again"
	until(t, text, "again")

	// Again, right away, while the text console is about to connect.
	third, end3 := channel()
	echo(third, "third")
	if n := len(f.sent("POST", "/console")); n <= made {
		t.Error("no operation of its own")
	}
	end3()

	f.set(func() { f.picture = "\x89PNG\r\n\x1a\n and so on" })
	shot := func() (*connect.Response[containerv1.VmScreenshotResponse], error) {
		return c.VmScreenshot(t.Context(), connect.NewRequest(&containerv1.VmScreenshotRequest{Handle: in.Name}))
	}
	if res, err := shot(); err != nil || !strings.HasPrefix(string(res.Msg.Png), "\x89PNG") {
		t.Errorf("%v, %v", res, err)
	}
	f.set(func() { f.picture = "<html>" })
	_, err := shot()
	wantErr(t, err, connect.CodeInternal, "something else than a picture")

	_, _, err = portfwd.Open(t.Context(), c, in.Name, 22)
	wantErr(t, err, connect.CodeInvalidArgument, "the environment's network")
	if _, err := c.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: in.Name, Force: true})); err != nil {
		t.Fatal(err)
	}
	_, _, err = portfwd.OpenDisplay(t.Context(), c, in.Name)
	wantErr(t, err, connect.CodeFailedPrecondition, "Start it first")
	_, err = shot()
	wantErr(t, err, connect.CodeFailedPrecondition, "Start it first")
}

// Incus types ESC when a text console ends, and a firmware stops at that: the
// screen waits until the machine is past it, and the console does not get in
// between while the machine restarts.
func TestVmDisplayWhileItStarts(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	in := box(t, f, c)
	text := openExec(t, c, &containerv1.ExecStart{Handle: in.Name, Tty: true, Cols: 80, Rows: 24})
	in.console <- "BdsDxe"
	until(t, text, "BdsDxe")

	// Somebody who gives up while it waits changes nothing.
	f.set(func() { in.started = time.Now() })
	quick, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, _, err := portfwd.OpenDisplay(quick, c, in.Name); err == nil {
		t.Fatal("it did not wait")
	}
	time.Sleep(200 * time.Millisecond)
	in.console <- "Loading"
	until(t, text, "Loading")
	if n := len(f.sent("POST", "/console")); n != 1 {
		t.Errorf("%d console operations: the text console was hung up for nobody", n)
	}

	began := time.Now()
	f.set(func() { in.started = began })
	_, end, err := portfwd.OpenDisplay(t.Context(), c, in.Name)
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took < 1400*time.Millisecond {
		t.Errorf("the console was let go %s after the start", took)
	}
	until(t, text, "screen is open")

	// It restarts: the viewer loses the screen and is back in a moment.
	f.set(func() { in.started = time.Now() })
	made := len(f.sent("POST", "/console"))
	end()
	time.Sleep(700 * time.Millisecond)
	if n := len(f.sent("POST", "/console")); n != made {
		t.Error("the text console took the serial port of a machine that starts")
	}
	began = time.Now()
	_, end, err = portfwd.OpenDisplay(t.Context(), c, in.Name)
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > 1200*time.Millisecond {
		t.Errorf("the screen waited %s for a console that nobody holds", took)
	}
	f.set(func() { in.log = "earlier line\r\nwritten meanwhile\r\n" })
	end()
	if got := until(t, text, "The console is back"); !strings.Contains(got, "written meanwhile") || strings.Contains(got, "earlier line") {
		t.Errorf("what it wrote while the screen was open: %q", got)
	}
}

// Set up before there was a firmwareWait: the machine is left alone all the same.
func TestVmFirmwareWaitDefault(t *testing.T) {
	f := newFake(t)
	b, _ := f.start(map[string]any{"firmwareWait": nil})
	if got := b.firmwareWait(); got != 15*time.Second {
		t.Error(got)
	}
}

// A system that starts writes thousands of tiny pieces. Whoever reads them a little late loses nothing.
func TestVmConsoleManyPieces(t *testing.T) {
	c := &console{size: 4096, viewers: map[*viewer]bool{}, idle: time.NewTimer(time.Hour)}
	v, _ := c.add()
	for range 5000 {
		c.write([]byte("abc"))
	}
	if got := len(c.take(v)); got != 15000 || len(v.end) != 0 {
		t.Errorf("%d bytes, ended: %d", got, len(v.end))
	}
	c.write(make([]byte, 20000))
	if len(v.end) != 1 || c.viewers[v] {
		t.Error("one that never reads is kept")
	}
}

// Somebody holds the console with Incus' own command: it says so, and takes nothing away.
func TestVmDisplayTaken(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	in := box(t, f, c)
	f.set(func() { in.attached = true })
	_, _, err := portfwd.OpenDisplay(t.Context(), c, in.Name)
	wantErr(t, err, connect.CodeFailedPrecondition, "incus console")
}
