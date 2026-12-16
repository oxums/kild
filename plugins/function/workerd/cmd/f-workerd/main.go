// Command f-workerd runs f/workerd as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/function/workerd"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(workerd.New) }
