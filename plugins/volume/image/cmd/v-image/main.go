// Command v-image runs v/image as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/volume/image"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(image.New) }
