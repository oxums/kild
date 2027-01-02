// Command b-railpack runs b/railpack as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/builder/railpack"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(railpack.New) }
