// Command kild-shim is the native-library shim host (D99, core/component/nativeshim):
// kild starts it to load a component built as a .so/.dll/.dylib, so a crash in
// that library ends this process, never kild. It is not run by hand.
//
//	kild-shim --library /path/to/libcomponent.so
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/lu2000luk/kild/core/component/nativeshim/nativelib"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() {
	lib := flag.String("library", "", "path of the native component library")
	flag.Parse()
	if *lib == "" {
		fmt.Fprintln(os.Stderr, "kild-shim loads a native Kild component for kild. Usage: kild-shim --library <path>. kild starts it; to test a library run: kild conformance --kind <kind> --native <path>")
		os.Exit(2)
	}
	nativelib.Main(*lib, os.Getenv(sdk.EnvLogLevel))
}
