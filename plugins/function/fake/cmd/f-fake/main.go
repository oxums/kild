// Command f-fake runs f/fake as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/function/fake"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(fake.New) }
