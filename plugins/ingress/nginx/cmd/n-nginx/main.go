// Command n-nginx runs n/nginx as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/ingress/nginx"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(nginx.New) }
