// Command kild-fx runs fx in a coding sandbox for Kild, which copies it there
// and starts it (core/coding/fxlink). It is not run by hand.
package main

import (
	"fmt"
	"os"
	"time"

	"github.com/lu2000luk/kild/core/coding/fxlink"
)

func main() {
	silence, err := time.ParseDuration(append(os.Args, "")[1])
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "kild-fx runs fx in a coding sandbox for Kild, which starts it itself.")
		os.Exit(fxlink.Trouble)
	}
	os.Exit(fxlink.Help(os.Stdin, os.Stdout, os.Stderr, silence))
}
