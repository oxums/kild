// Command g-gitlab runs g/gitlab as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/source/gitlab"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(gitlab.New) }
