// Command g-github runs g/github as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/source/github"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(github.New) }
