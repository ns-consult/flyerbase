package main

import (
	"context"
	"errors"
	"flag"
	"time"

	"github.com/ns-consult/flyerbase/internal/rules/bundle"
)

// fetch verifies a signed bundle and leaves its files in a directory, for
// the services that need an imported ruleset's paths.json and have no
// Sigstore client of their own. The chart runs it as their init container.
func fetch(args []string) error {
	fs := flag.NewFlagSet("fetch", flag.ContinueOnError)
	ref := fs.String("bundle", "", "signed OCI ruleset bundle (registry/repo@sha256:...)")
	identity := fs.String("bundle-identity", "", "regular expression the bundle's keyless signing identity must match")
	issuer := fs.String("bundle-issuer", bundle.GitHubIssuer, "OIDC issuer of the bundle's signing certificate")
	dir := fs.String("bundle-dir", "/var/lib/flyerbase/bundles", "writable directory; the ruleset's files go in its live directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *ref == "" {
		return errors.New("fetch needs -bundle")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, _, err := fetchBundles(ctx, *ref, "", *dir, bundle.Policy{Identity: *identity, Issuer: *issuer})
	return err
}
