// Command fakerunsc stands in for gVisor's runsc in tests: it answers
// --version and appends every invocation's arguments to $FAKERUNSC_LOG.
package main

import (
	"fmt"
	"os"
	"strings"
)

func main() {
	if log := os.Getenv("FAKERUNSC_LOG"); log != "" {
		f, err := os.OpenFile(log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = fmt.Fprintln(f, strings.Join(os.Args[1:], " "))
			_ = f.Close()
		}
	}
	for _, a := range os.Args[1:] {
		if a == "--version" {
			fmt.Println("runsc version release-20251201.0 (fake)")
			return
		}
	}
	if os.Getenv("FAKERUNSC_FAIL") != "" {
		fmt.Fprintln(os.Stderr, "fake failure")
		os.Exit(1)
	}
}
