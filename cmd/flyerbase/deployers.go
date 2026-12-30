package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"text/tabwriter"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/deploytoken"
)

const deployersUsage = `usage: flyerbase deployers [-json] <file|->

List the credentials with which CI jobs may deploy to an environment, and what each
may do. The file is the Auth API's config. What an environment runs with:

  kubectl -n fb-acme-prod get configmap acme-prod-auth \
    -o jsonpath='{.data.auth-config\.json}' | flyerbase deployers -

To take one away, delete its entry from auth.config in the chart's values and apply
them. Its last token ends within 10 minutes (docs/auth-api.md).`

// deployersCmd prints the deployers of an Auth API's config.
func deployersCmd(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("deployers", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, deployersUsage) }
	asJSON := fs.Bool("json", false, "")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return errors.New("name the Auth API's config")
	}
	raw, err := fileOrStdin(fs.Arg(0), stdin)
	if err != nil {
		return err
	}
	var c struct {
		Deployers []auth.Deployer `json:"deployers"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return fmt.Errorf("the Auth API's config: %w", err)
	}
	if *asJSON {
		if c.Deployers == nil {
			c.Deployers = []auth.Deployer{}
		}
		return json.NewEncoder(stdout).Encode(c.Deployers)
	}
	if len(c.Deployers) == 0 {
		_, err := fmt.Fprintln(stdout, "No credential can only deploy: the config has no deployers.")
		return err
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "NAME\tMAY\tHELD BY\tISSUER")
	for _, d := range c.Deployers {
		held := d.Subject
		for _, k := range slices.Sorted(maps.Keys(d.Claims)) {
			held += fmt.Sprintf(", %s=%s", k, d.Claims[k])
		}
		name, issuer := d.Name, d.Issuer
		for _, may := range d.Allow {
			if err := deploytoken.CheckGrant(may); err != nil {
				may += " (not valid)"
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", name, may, held, issuer)
			name, held, issuer = "", "", ""
		}
	}
	return tw.Flush()
}
