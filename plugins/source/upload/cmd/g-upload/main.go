// Command g-upload runs g/upload as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/source/upload"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(upload.New) }
