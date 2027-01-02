// Command bc-s3 runs bc/s3 as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/buildcache/s3"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(s3.New) }
