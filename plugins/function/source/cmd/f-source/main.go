// Command f-source runs f/source as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/function/source"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(source.New) }
