// Package cutoff keeps a command from taking half of its input for all of it.
//
// The caller of a container backend's Exec can vanish in the middle: its
// network is gone, Kild stops, a backup turns out to be damaged. Whatever then
// closes the connection to the command also closes its input, and that looks
// like the end of it: `psql -1` commits half a dump. Docker and Kubernetes have
// no other way to close one, and none to stop a command. So a second command
// beside it ends it first, with all that it started.
package cutoff

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// variable is what a command and the processes it starts are found by.
const variable = "KILD_EXEC"

// Mark returns a command's variables with one more, and the mark in that. A
// terminal gets none: it is left as it is (Guard).
func Mark(env map[string]string, tty bool) (marked map[string]string, mark string) {
	if tty {
		return env, ""
	}
	marked, mark = maps.Clone(env), rand.Text()
	if marked == nil {
		marked = map[string]string{}
	}
	marked[variable] = mark
	return marked, mark
}

// Command is a command that runs for a caller.
type Command struct {
	// Context is for the connection to the command. It ends with the caller's,
	// but not before the command.
	Context context.Context

	mark  string // "": a terminal
	limit time.Duration
	run   func(ctx context.Context, line string)
	over  atomic.Bool // its input is complete, or it has ended: there is nothing left to mistake
	once  sync.Once
	leave context.CancelFunc
}

// Guard is for a command that started with mark in its environment. run runs a
// line of shell beside it, as the same user, and waits for it; limit bounds that.
func Guard(ctx context.Context, mark string, limit time.Duration, run func(ctx context.Context, line string)) *Command {
	c := &Command{mark: mark, limit: limit, run: run}
	c.over.Store(mark == "")
	c.Context, c.leave = context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, c.End)
	context.AfterFunc(c.Context, func() { stop() })
	return c
}

// Feed passes on what the caller sends: input, a terminal's size, and the end
// of the input, once the caller says that it is complete or ends its side
// without having sent any. After any other end the command waits for more.
func (c *Command) Feed(stream interface {
	Receive() (*containerv1.ExecRequest, error)
}, write func([]byte) error, end func(), resize func(cols, rows uint32)) {
	sent := false
	for {
		req, err := stream.Receive()
		if err != nil {
			gone := !errors.Is(err, io.EOF)
			if c.mark == "" || !gone && !sent {
				c.over.Store(true)
				end()
			}
			if gone {
				c.End()
			}
			return
		}
		switch m := req.Msg.(type) {
		case *containerv1.ExecRequest_Stdin:
			sent = true
			if write(m.Stdin) != nil {
				return // it reads no more, or has ended
			}
		case *containerv1.ExecRequest_Resize:
			resize(m.Resize.Cols, m.Resize.Rows)
		case *containerv1.ExecRequest_CloseStdin:
			c.over.Store(true)
			end()
		}
	}
}

// Ended says that the command has ended by itself.
func (c *Command) Ended() { c.over.Store(true) }

// End must be called before anything closes the connection to the command: when
// that would look like the end of its input, it ends the command first.
func (c *Command) End() {
	c.once.Do(func() {
		defer c.leave()
		if c.over.Load() {
			return
		}
		ctx, cancel := context.WithTimeout(c.Context, c.limit)
		defer cancel()
		c.run(ctx, line(c.mark))
	})
}

// line is a line of shell that ends all processes with the mark, and what those
// started, also under another user or without their variables. All are stopped
// before one is killed: the end of one is the end of another's input too.
func line(mark string) string {
	return fmt.Sprintf(`a=' '; n=1; while [ "$n" ]; do n=
for p in /proc/[0-9]*; do
p=${p#/proc/}; case $a in *" $p "*) continue ;; esac
read -r s 2>/dev/null <"/proc/$p/stat" || continue
set -- ${s##*) }
case $a in *" $2 "*) ;; *) case $(cat "/proc/$p/environ" 2>/dev/null) in *%s=%s*) ;; *) continue ;; esac ;; esac
kill -s STOP "$p" && a="$a$p " n=1
done
done
[ "$a" = ' ' ] || kill -s KILL $a`, variable, mark)
}
