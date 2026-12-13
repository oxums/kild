// Command b-dockerfile runs b/dockerfile as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/builder/dockerfile"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(dockerfile.New) }
