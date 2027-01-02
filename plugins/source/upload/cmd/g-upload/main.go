// Command g-upload runs g/upload as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/source/upload"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(upload.New) }
