// Command c-docker runs c/docker as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/container/docker"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(docker.New) }
