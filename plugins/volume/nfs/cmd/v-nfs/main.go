// Command v-nfs runs v/nfs as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/volume/nfs"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(nfs.New) }
