// Command n-nginx runs n/nginx as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/ingress/nginx"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(nginx.New) }
