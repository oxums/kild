// Command f-oci runs f/oci as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/function/oci"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(oci.New) }
