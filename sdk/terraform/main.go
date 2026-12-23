// The Terraform and OpenTofu provider for Kild (D376). It is a Go module of its
// own, so that nothing of HashiCorp's enters the kild binary.
package main

import (
	"context"
	"flag"
	"log"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"

	"github.com/lu2000luk/kild/sdk/terraform/internal/provider"
)

var version = "dev" // set by the release build

func main() {
	debug := flag.Bool("debug", false, "run for a debugger, and print how to attach Terraform to it")
	flag.Parse()
	if err := providerserver.Serve(context.Background(), provider.New(version), providerserver.ServeOpts{Address: provider.Address, Debug: *debug}); err != nil {
		log.Fatal(err)
	}
}
