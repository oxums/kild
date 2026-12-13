// Command v-btrfs runs v/btrfs as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/volume/btrfs"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(btrfs.New) }
