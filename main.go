// Command terraform-provider-togglebox is the ToggleBox provider for
// Terraform and OpenTofu.
package main

import (
	"context"
	"flag"
	"log"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/toggleboxcloud/terraform-provider-togglebox/internal/provider"
)

// version is set by the release build.
var version = "dev"

func main() {
	debug := flag.Bool("debug", false, "run under a debugger such as delve")
	flag.Parse()
	err := providerserver.Serve(context.Background(), provider.New(version), providerserver.ServeOpts{
		Address: "registry.terraform.io/toggleboxcloud/togglebox",
		Debug:   *debug,
	})
	if err != nil {
		log.Fatal(err)
	}
}
