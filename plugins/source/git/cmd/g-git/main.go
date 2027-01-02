// Command g-git runs g/git as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/source/git"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(git.New) }
