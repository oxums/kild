// Command b-gh runs b/gh as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/builder/gh"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(gh.New) }
