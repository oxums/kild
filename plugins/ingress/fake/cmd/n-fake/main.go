// Command n-fake runs n/fake as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/ingress/fake"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(fake.New) }
