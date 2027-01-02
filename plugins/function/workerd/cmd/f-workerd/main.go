// Command f-workerd runs f/workerd as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/function/workerd"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(workerd.New) }
