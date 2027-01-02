// Command v-dir runs v/dir as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/volume/dir"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(dir.New) }
