// Command b-nixpacks runs b/nixpacks as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/builder/nixpacks"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(nixpacks.New) }
