// Command b-fj runs b/fj as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/builder/fj"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(fj.New) }
