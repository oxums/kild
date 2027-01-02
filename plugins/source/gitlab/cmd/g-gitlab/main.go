// Command g-gitlab runs g/gitlab as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/source/gitlab"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(gitlab.New) }
