// Command g-github runs g/github as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/source/github"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(github.New) }
