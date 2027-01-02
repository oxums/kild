// Command b-fj runs b/fj as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/builder/fj"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(fj.New) }
