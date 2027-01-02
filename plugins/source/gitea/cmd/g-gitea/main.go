// Command g-gitea runs g/gitea as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/source/gitea"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(gitea.New) }
