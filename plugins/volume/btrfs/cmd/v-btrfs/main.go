// Command v-btrfs runs v/btrfs as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/volume/btrfs"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(btrfs.New) }
