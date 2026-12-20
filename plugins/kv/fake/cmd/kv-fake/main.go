// Command kv-fake runs kv/fake as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/kv/fake"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(fake.New) }
