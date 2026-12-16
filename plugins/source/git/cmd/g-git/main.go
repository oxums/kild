// Command g-git runs g/git as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/source/git"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(git.New) }
