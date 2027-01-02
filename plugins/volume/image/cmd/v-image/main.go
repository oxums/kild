// Command v-image runs v/image as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/volume/image"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(image.New) }
