package cutoff

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// caller is the other side of an Exec: what it sends, and how it ends.
type caller struct {
	sends []*containerv1.ExecRequest
	end   error
}

func (c *caller) Receive() (*containerv1.ExecRequest, error) {
	if len(c.sends) == 0 {
		return nil, c.end
	}
	m := c.sends[0]
	c.sends = c.sends[1:]
	return m, nil
}

// TestInput: only a caller that says so ends the input of a command. When it is
// gone without that the command ends, before its connection does.
func TestInput(t *testing.T) {
	data := &containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Stdin{Stdin: []byte("half")}}
	all := &containerv1.ExecRequest{Msg: &containerv1.ExecRequest_CloseStdin{CloseStdin: true}}
	size := &containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Resize{Resize: &containerv1.Resize{Cols: 80, Rows: 24}}}
	lost := errors.New("connection reset")
	for name, c := range map[string]struct {
		sends []*containerv1.ExecRequest
		end   error
		tty   bool
		fed   string // what the command sees
		ended bool   // and whether it is ended when the caller leaves
	}{
		"complete":                 {[]*containerv1.ExecRequest{data, data, all}, io.EOF, false, "half half end", false},
		"complete, then lost":      {[]*containerv1.ExecRequest{data, all}, lost, false, "half end", false},
		"complete without any":     {[]*containerv1.ExecRequest{all}, io.EOF, false, "end", false},
		"ended before any":         {nil, io.EOF, false, "", true},
		"lost before any":          {nil, lost, false, "", true},
		"lost in the middle":       {[]*containerv1.ExecRequest{data}, lost, false, "half", true},
		"ended without a word":     {[]*containerv1.ExecRequest{data}, io.EOF, false, "half", true},
		"a terminal, lost":         {[]*containerv1.ExecRequest{size, data}, lost, true, "80x24 half end", false},
		"a terminal, and it ended": {[]*containerv1.ExecRequest{data}, io.EOF, true, "half end", false},
	} {
		t.Run(name, func(t *testing.T) {
			var fed []string
			ctx, leave := context.WithCancel(t.Context())
			env, mark := Mark(map[string]string{"A": "b"}, c.tty)
			if env["A"] != "b" || (mark == "") != c.tty || env[variable] != mark {
				t.Fatalf("variables %v, mark %q", env, mark)
			}
			var cmd *Command
			ran := make(chan string, 2)
			cmd = Guard(ctx, mark, time.Minute, func(ctx context.Context, line string) {
				if ctx.Err() != nil || cmd.Context.Err() != nil {
					t.Error("its connection ended before the command")
				}
				ran <- line
			})
			cmd.Feed(&caller{c.sends, c.end}, func(p []byte) error { fed = append(fed, string(p)); return nil },
				func() { fed = append(fed, "end") }, func(cols, rows uint32) { fed = append(fed, fmt.Sprintf("%dx%d", cols, rows)) })
			if gone := cmd.Context.Err() != nil; gone != errors.Is(c.end, lost) {
				t.Errorf("its connection ended: %v", gone)
			}
			leave()
			<-cmd.Context.Done()
			cmd.End()
			if got := strings.Join(fed, " "); got != c.fed || len(ran) > 1 || (len(ran) == 1) != c.ended {
				t.Errorf("it saw %q, want %q; ended %d times, want %v", got, c.fed, len(ran), c.ended)
			}
		})
	}
	t.Run("ended by itself", func(t *testing.T) {
		cmd := Guard(t.Context(), "x", time.Minute, func(context.Context, string) { t.Error("nothing was left to end") })
		cmd.Ended()
		cmd.End()
	})
	t.Run("nothing answers", func(t *testing.T) { // the connection does not stay for good
		cmd := Guard(t.Context(), "x", 10*time.Millisecond, func(ctx context.Context, _ string) { <-ctx.Done() })
		cmd.End()
		<-cmd.Context.Done()
	})
}

// TestLine ends a real pipeline, in each shell there is: a part of it has a
// session of its own, another none of its variables.
func TestLine(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("it reads /proc")
	}
	tried := 0
	for _, shell := range [][]string{{"dash"}, {"bash"}, {"busybox", "sh"}, {"sh"}} {
		if _, err := exec.LookPath(shell[0]); err != nil {
			continue
		}
		tried++
		t.Run(shell[0], func(t *testing.T) {
			dir := t.TempDir()
			env, mark := Mark(nil, false)
			other := exec.CommandContext(t.Context(), "sleep", "60")
			other.Env = append(os.Environ(), variable+"=another")
			c := exec.CommandContext(t.Context(), "sh", "-c", `cat | { setsid sh -c 'cat | env -i PATH="$PATH" sh -c "cat >half; touch whole1"; touch whole2'; touch whole3; }; touch whole4`)
			c.Dir, c.Env = dir, append(os.Environ(), variable+"="+env[variable])
			in, err := c.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			for _, x := range []*exec.Cmd{other, c} {
				if err := x.Start(); err != nil {
					t.Fatal(err)
				}
			}
			defer func() { _ = other.Process.Kill(); _ = other.Wait() }()
			_, _ = io.WriteString(in, "half")
			files := func() []string {
				all, _ := filepath.Glob(filepath.Join(dir, "*"))
				for i := range all {
					all[i] = filepath.Base(all[i])
				}
				return all
			}
			for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				if b, _ := os.ReadFile(filepath.Join(dir, "half")); string(b) == "half" {
					break
				} else if time.Now().After(end) {
					t.Fatalf("the command never got its input: %v", files())
				}
			}
			if out, err := exec.CommandContext(t.Context(), shell[0], append(slices.Clone(shell[1:]), "-c", line(mark))...).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			_ = in.Close() // what closing the connection does
			if err := c.Wait(); err == nil {
				t.Error("it ended by itself")
			}
			time.Sleep(200 * time.Millisecond)
			if got := files(); !slices.Equal(got, []string{"half"}) {
				t.Errorf("half of the input was taken for all: %v", got)
			}
			if err := other.Process.Signal(syscall.Signal(0)); err != nil {
				t.Errorf("it ended another command too: %v", err)
			}
		})
	}
	if tried == 0 {
		t.Fatal("no shell")
	}
}
