// Command v-zfs runs v/zfs as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/volume/zfs"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(zfs.New) }
