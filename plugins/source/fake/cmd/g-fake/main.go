// Command g-fake runs g/fake as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/source/fake"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(fake.New) }
