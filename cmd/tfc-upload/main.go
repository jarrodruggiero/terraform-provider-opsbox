// Command tfc-upload publishes a release that GoReleaser built to an HCP
// Terraform private registry. The release workflow runs it with -preflight
// before GoReleaser publishes anything, and without it afterwards; the API
// token is in TFC_PROVIDER_TOKEN.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"

	"github.com/jarrodruggiero/terraform-provider-opsbox/internal/tfcupload"
)

func main() {
	var cfg tfcupload.Config
	flag.StringVar(&cfg.API, "api", "https://app.terraform.io/api/v2", "the registry API")
	flag.StringVar(&cfg.Organization, "organization", "", "the organization that owns the registry, which is also the provider's namespace")
	flag.StringVar(&cfg.Name, "name", "opsbox", "the provider's name")
	flag.StringVar(&cfg.Version, "version", "", "the release's version, without its v")
	flag.StringVar(&cfg.KeyID, "key-id", "", "the registry's id of the GPG key that signed the checksums")
	flag.StringVar(&cfg.Dist, "dist", "dist", "the directory GoReleaser wrote the release to")
	preflight := flag.Bool("preflight", false, "only check that the registry will take this version; change nothing")
	flag.Parse()
	cfg.Namespace = cfg.Organization
	cfg.Token = os.Getenv("TFC_PROVIDER_TOKEN")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if *preflight {
		if err := tfcupload.Check(ctx, cfg); err != nil {
			log.Fatal(err)
		}
		log.Printf("the registry will take %s %s", cfg.Name, cfg.Version)
		return
	}
	if err := tfcupload.Upload(ctx, cfg); err != nil {
		log.Fatal(err)
	}
	log.Printf("published %s %s", cfg.Name, cfg.Version)
}
