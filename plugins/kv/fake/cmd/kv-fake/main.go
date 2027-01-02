// Command kv-fake runs kv/fake as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/kv/fake"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(fake.New) }
