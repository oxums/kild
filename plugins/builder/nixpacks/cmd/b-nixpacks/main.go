// Command b-nixpacks runs b/nixpacks as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/builder/nixpacks"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(nixpacks.New) }
