// Command v-nfs runs v/nfs as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/volume/nfs"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(nfs.New) }
