// Command b-gl runs b/gl as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/builder/gl"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(gl.New) }
