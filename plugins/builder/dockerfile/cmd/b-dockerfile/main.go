// Command b-dockerfile runs b/dockerfile as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/builder/dockerfile"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(dockerfile.New) }
