// Command f-oci runs f/oci as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/function/oci"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(oci.New) }
