package fake

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Exec runs a pretend shell: enough for the web terminal to feel real
// (ls, cat, env, hostname, echo, ps, uptime, exit).
func (b *backend) Exec(ctx context.Context, stream *connect.BidiStream[containerv1.ExecRequest, containerv1.ExecResponse]) error {
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start == nil {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("the first message must be start"))
	}
	b.mu.Lock()
	w, err := b.get(start.Handle)
	b.mu.Unlock()
	if err != nil {
		return err
	}
	if st, _ := w.state(time.Now()); st != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("workload is %s, not running", st))
	}
	out := func(s string) error {
		return stream.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stdout{Stdout: []byte(s)}})
	}
	exit := func(code int32) error {
		return stream.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_ExitCode{ExitCode: code}})
	}
	nl := "\n"
	if start.Tty {
		nl = "\r\n"
	}
	cmd := strings.Join(start.Command, " ")
	if cmd != "" && cmd != "sh" && cmd != "bash" && cmd != "/bin/sh" {
		text, code := b.run(w, cmd)
		if err := out(strings.ReplaceAll(text, "\n", nl)); err != nil {
			return err
		}
		return exit(code)
	}
	prompt := "root@" + w.Handle + ":/app# "
	if err := out(prompt); err != nil {
		return err
	}
	var line []byte
	for {
		if ctx.Err() != nil {
			return nil
		}
		msg, err := stream.Receive()
		if err != nil {
			return nil // client went away
		}
		if msg.GetCloseStdin() {
			return exit(0)
		}
		for _, c := range msg.GetStdin() {
			switch c {
			case '\r', '\n':
				if err := out(nl); err != nil {
					return err
				}
				text, code := b.run(w, strings.TrimSpace(string(line)))
				line = line[:0]
				if code == -1 {
					return exit(0)
				}
				if text != "" {
					if err := out(strings.ReplaceAll(text, "\n", nl)); err != nil {
						return err
					}
				}
				if err := out(prompt); err != nil {
					return err
				}
			case 0x7f, 0x08: // backspace
				if len(line) > 0 {
					line = line[:len(line)-1]
					if err := out("\b \b"); err != nil {
						return err
					}
				}
			case 0x03: // ctrl-c
				line = line[:0]
				if err := out("^C" + nl + prompt); err != nil {
					return err
				}
			default:
				line = append(line, c)
				if start.Tty {
					if err := out(string(c)); err != nil { // echo
						return err
					}
				}
			}
		}
	}
}

// run returns a command's output; code -1 means "exit the shell".
func (b *backend) run(w *workload, cmd string) (string, int32) {
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return "", 0
	}
	switch fields[0] {
	case "exit", "logout":
		return "", -1
	case "ls":
		return "Dockerfile  node_modules  package.json  public  server.js  src\n", 0
	case "pwd":
		return "/app\n", 0
	case "whoami":
		return "root\n", 0
	case "hostname":
		return w.Handle + "\n", 0
	case "echo":
		return strings.Join(fields[1:], " ") + "\n", 0
	case "env":
		keys := make([]string, 0, len(w.spec.Env))
		for k := range w.spec.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var sb strings.Builder
		sb.WriteString("HOSTNAME=" + w.Handle + "\nPATH=/usr/local/bin:/usr/bin:/bin\n")
		for _, k := range keys {
			sb.WriteString(k + "=" + w.spec.Env[k] + "\n")
		}
		return sb.String(), 0
	case "cat":
		if len(fields) > 1 && fields[1] == "package.json" {
			return "{\n  \"name\": \"app\",\n  \"scripts\": { \"start\": \"node server.js\" }\n}\n", 0
		}
		return "cat: " + strings.Join(fields[1:], " ") + ": No such file or directory\n", 1
	case "ps":
		return "PID   USER     TIME  COMMAND\n    1 root      0:03 " + strings.Join(append(w.spec.GetProcess().GetEntrypoint(), w.spec.GetProcess().GetCommand()...), " ") + "\n   42 root      0:00 sh\n", 0
	case "uptime":
		up := time.Since(time.UnixMilli(w.runningAt())).Round(time.Second)
		return fmt.Sprintf(" %s up %s, load average: 0.%02d\n", time.Now().Format("15:04:05"), up, w.seed()%100), 0
	}
	return "sh: " + fields[0] + ": not found\n", 127
}
