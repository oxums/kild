// Command c-docker runs c/docker as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/container/docker"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(docker.New) }
