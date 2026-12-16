// Command f-fake runs f/fake as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/function/fake"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(fake.New) }
