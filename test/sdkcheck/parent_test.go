package sdkcheck

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// parentArg makes this test binary play the host of TestSdkParentDeath: it starts a component, says
// where it listens, and waits to be killed. All three pipes are its own, so they break when it dies.
const parentArg = "sdkcheck-parent"

func parentCommand(dir string, args []string) *exec.Cmd {
	return exec.Command(os.Args[0], append([]string{parentArg, dir}, args...)...)
}

func parentMain(args []string) {
	fail := func(err error) {
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
	}
	cmd := exec.Command(args[1], args[2:]...)
	cmd.Env = environ(args[0], filepath.Join(args[0], "c.sock"), "auto")
	_, err := cmd.StdinPipe()
	fail(err)
	out, err := cmd.StdoutPipe()
	fail(err)
	_, err = cmd.StderrPipe()
	fail(err)
	fail(cmd.Start())
	line, err := bufio.NewReader(out).ReadString('\n')
	fail(err)
	fmt.Print(line)
	time.Sleep(time.Minute)
	_ = cmd.Process.Kill()
}
