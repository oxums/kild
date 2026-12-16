// Command g-gitea runs g/gitea as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/source/gitea"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(gitea.New) }
