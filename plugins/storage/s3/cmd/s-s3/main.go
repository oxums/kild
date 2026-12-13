// Command s-s3 runs s/s3 as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/storage/s3"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(s3.New) }
