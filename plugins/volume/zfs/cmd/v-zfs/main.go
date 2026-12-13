// Command v-zfs runs v/zfs as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/volume/zfs"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(zfs.New) }
