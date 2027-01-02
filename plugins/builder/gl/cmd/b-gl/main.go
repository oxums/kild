// Command b-gl runs b/gl as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/builder/gl"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(gl.New) }
