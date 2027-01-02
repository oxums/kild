// Command v-fake runs v/fake as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/volume/fake"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(fake.New) }
