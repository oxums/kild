// Command b-gh runs b/gh as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/builder/gh"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(gh.New) }
