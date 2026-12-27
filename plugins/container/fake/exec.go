package fake

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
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
	if c := start.Command; len(c) == 3 && isShell(c[0]) && c[1] == "-c" {
		if stdout, readsStdin, ok := backupTool(c[2]); ok {
			for readsStdin { // until CloseStdin or the client goes away
				msg, err := stream.Receive()
				if err != nil || msg.GetCloseStdin() {
					break
				}
			}
			if len(stdout) > 0 {
				if err := stream.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stdout{Stdout: stdout}}); err != nil {
					return err
				}
			}
			return exit(0)
		}
	}
	cmd := strings.Join(start.Command, " ")
	if cmd != "" && !isShell(cmd) {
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
	msgs := make(chan *containerv1.ExecRequest)
	go func() {
		defer close(msgs)
		for {
			msg, err := stream.Receive()
			if err != nil {
				return // client went away
			}
			select {
			case msgs <- msg:
			case <-ctx.Done():
				return
			}
		}
	}()
	alive := time.NewTicker(50 * time.Millisecond)
	defer alive.Stop()
	for {
		var msg *containerv1.ExecRequest
		select {
		case <-ctx.Done():
			return nil
		case m, ok := <-msgs:
			if !ok {
				return nil
			}
			msg = m
		case <-alive.C: // a shell dies with its container
			b.mu.Lock()
			w, err := b.get(start.Handle)
			b.mu.Unlock()
			if err == nil {
				if st, _ := w.state(time.Now()); st == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING || st == containerv1.WorkloadState_WORKLOAD_STATE_STOPPING {
					continue
				}
			}
			return exit(137)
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
				_, status, _ := strings.Cut(strings.TrimSpace(string(line)), " ")
				line = line[:0]
				if code == -1 {
					n, _ := strconv.Atoi(status) // exit 3
					return exit(int32(n))        //nolint:gosec // exit codes fit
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

// isShell reports whether cmd starts the pretend interactive shell (sh, bash, ash, zsh, by any path).
func isShell(cmd string) bool {
	switch cmd[strings.LastIndexByte(cmd, '/')+1:] {
	case "sh", "bash", "ash", "zsh":
		return true
	}
	return false
}

// run returns a command's output; code -1 means "exit the shell".
func (b *backend) run(w *workload, cmd string) (string, int32) {
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return "", 0
	}
	if isShell(fields[0]) && len(fields) > 2 && fields[1] == "-c" { // sh -c 'cmd' (the SSH gateway, the shell probe)
		rest := strings.Trim(strings.Join(fields[2:], " "), `'"`)
		if f := strings.Fields(rest); len(f) == 2 && f[0] == "exit" {
			code, _ := strconv.Atoi(f[1])
			return "", int32(code) //nolint:gosec // exit codes fit
		}
		var out strings.Builder
		var code int32
		for seq := range strings.SplitSeq(rest, ";") { // a; b: run both (the terminal's shell detection)
			for part := range strings.SplitSeq(seq, "&&") { // a && b: stop at the first failure
				var text string
				text, code = b.run(w, strings.TrimSpace(part))
				out.WriteString(text)
				if code != 0 {
					break
				}
			}
		}
		return out.String(), code
	}
	if left, target, ok := strings.Cut(cmd, ">"); ok { // cmd > file: the write is what can fail (volumes.go)
		target = strings.TrimSpace(strings.TrimLeft(target, ">")) // > and >>
		b.mu.Lock()
		ok, why := b.canWrite(w, target)
		b.mu.Unlock()
		if !ok {
			return "sh: can't create " + target + ": " + why + "\n", 1
		}
		_, code := b.run(w, strings.TrimSpace(left))
		return "", code
	}
	uid, gid := w.runAs()
	switch fields[0] {
	case "id":
		switch {
		case len(fields) > 1 && fields[1] == "-u":
			return strconv.FormatUint(uint64(uid), 10) + "\n", 0
		case len(fields) > 1 && fields[1] == "-g":
			return strconv.FormatUint(uint64(gid), 10) + "\n", 0
		}
		return fmt.Sprintf("uid=%d gid=%d\n", uid, gid), 0
	case "touch":
		for _, f := range fields[1:] {
			b.mu.Lock()
			ok, why := b.canWrite(w, f)
			b.mu.Unlock()
			if !ok {
				return "touch: " + f + ": " + why + "\n", 1
			}
		}
		return "", 0
	case "exit", "logout":
		return "", -1
	case "cd", "git": // git: a clean checkout (coding tasks clone, then ask git status)
		return "", 0
	case "ls":
		return "Dockerfile  node_modules  package.json  public  server.js  src\n", 0
	case "pwd":
		return "/app\n", 0
	case "whoami":
		if uid != 0 {
			return "app\n", 0
		}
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
		if len(fields) > 1 && fields[1] == "/etc/passwd" { // root's login shell: zsh when the image's name says so (core/terminal detection)
			sh := "/bin/bash"
			if strings.Contains(strings.ToLower(w.spec.GetImage().GetRef()), "zsh") {
				sh = "/bin/zsh"
			}
			return "root:x:0:0:root:/root:" + sh + "\nnobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin\n", 0
		}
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
