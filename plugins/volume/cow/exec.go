package cow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Runner runs a command and returns its stdout. Backends take one so tests
// can record the exact commands and answer with recorded output.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// CmdError is a failed command, with what it printed on stderr.
type CmdError struct {
	Cmd    string
	Stderr string
	Err    error
}

func (e *CmdError) Error() string {
	if e.Stderr == "" {
		return fmt.Sprintf("`%s`: %v", e.Cmd, e.Err)
	}
	return fmt.Sprintf("`%s`: %s (%v)", e.Cmd, e.Stderr, e.Err)
}

func (e *CmdError) Unwrap() error { return e.Err }

// Stderr is what a failed command printed, "" for other errors.
func Stderr(err error) string {
	var ce *CmdError
	if errors.As(err, &ce) {
		return ce.Stderr
	}
	return ""
}

// Exec runs commands for real, each limited to timeout (0: no limit).
func Exec(timeout time.Duration) Runner {
	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		cmd := exec.CommandContext(ctx, name, args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		line := strings.Join(append([]string{name}, args...), " ")
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return out, &CmdError{Cmd: line, Err: fmt.Errorf("timed out after %s: raise commandTimeoutSeconds if the filesystem is just slow", timeout)}
		}
		if err != nil {
			return out, &CmdError{Cmd: line, Stderr: strings.TrimSpace(stderr.String()), Err: err}
		}
		return out, nil
	}
}
