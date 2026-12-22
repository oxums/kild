package microvm

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// The OCI runtime of c/microvm: what containerd's runc v2 shim runs in runc's
// place. `create` starts a monitor for the VM, which is the process the shim
// watches: it boots the guest, keeps it, hands on its output and ends with the
// workload's exit code. All other commands ask the monitor. So a VM needs
// nothing of Kild to go on running: not the server, the agent nor containerd.

// RuntimeArg is the first argument this binary is run with as the runtime
// (the wrapper script in the state directory passes it).
const RuntimeArg = "microvm-runtime"

// ociCall is a parsed command line of runc's form.
type ociCall struct {
	root, log              string
	cmd                    string
	bundle, pidFile        string
	all, force             bool
	args                   []string
	version, consoleSocket bool
}

func parseCall(args []string) (ociCall, error) {
	c := ociCall{root: "/run/kild-microvm"}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") || a == "-" {
			if c.cmd == "" {
				c.cmd = a
			} else {
				c.args = append(c.args, a)
			}
			continue
		}
		name, value, has := strings.Cut(strings.TrimLeft(a, "-"), "=")
		take := func() (string, error) {
			if has {
				return value, nil
			}
			if i++; i >= len(args) {
				return "", fmt.Errorf("%s needs a value", a)
			}
			return args[i], nil
		}
		var err error
		switch name {
		case "root":
			c.root, err = take()
		case "log":
			c.log, err = take()
		case "log-format", "criu", "preserve-fds":
			_, err = take()
		case "bundle", "b":
			c.bundle, err = take()
		case "pid-file":
			c.pidFile, err = take()
		case "console-socket":
			c.consoleSocket = true
			_, err = take()
		case "all", "a":
			c.all = true
		case "force", "f":
			c.force = true
		case "version", "v":
			c.version = true
		case "debug", "systemd-cgroup", "no-pivot", "no-new-keyring", "rootless":
		default:
			err = fmt.Errorf("the microVM runtime does not know the option %s", a)
		}
		if err != nil {
			return c, err
		}
	}
	return c, nil
}

// report tells a caller in runc's way: a line in the log file for the shim, which reads the last one, and text for a person.
func (c ociCall) report(err error) {
	if c.log != "" {
		if f, ferr := os.OpenFile(c.log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); ferr == nil {
			_ = json.NewEncoder(f).Encode(map[string]string{"level": "error", "msg": err.Error(), "time": time.Now().Format(time.RFC3339)})
			_ = f.Close()
		}
	}
	fmt.Fprintln(os.Stderr, err)
}

// signalNumber reads the signal of `kill`: containerd passes a number.
func signalNumber(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 64 {
		return 0, fmt.Errorf("%q is not a signal's number (1 to 64)", s)
	}
	return n, nil
}

// lineErr is the answer on the status pipe and the control socket.
func lineErr(b []byte) error {
	var r reply
	if err := json.Unmarshal(b, &r); err != nil {
		return err
	}
	if r.Error != "" {
		return errors.New(r.Error)
	}
	return nil
}
