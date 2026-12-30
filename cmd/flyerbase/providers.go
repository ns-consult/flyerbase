package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
)

const providersUsage = `usage: flyerbase providers [flags] <command>

  apply <file|->  make the realm have the SAML and OIDC providers of the file.
                  Running it again changes nothing. A provider that isn't in the
                  file stays, but for -prune
  list            print the realm's SAML and OIDC providers, and the URLs that a
                  customer's administrator enters for each
  delete <id>     delete one. Whoever signed in through it isn't linked to it any
                  more: to switch it off for a while, set "enabled": false

The file is a JSON list with the fields of Firebase's Admin SDK, so
listProviderConfigs can write it (docs/auth-api.md):

  [{"providerId": "saml.acme", "displayName": "Acme", "idpEntityId": "https://idp.acme.example",
    "ssoURL": "https://idp.acme.example/sso", "x509Certificates": ["-----BEGIN CERTIFICATE-----..."]},
   {"providerId": "oidc.bee", "issuer": "https://login.bee.example", "clientId": "...",
    "clientSecretFile": "bee-secret"}]

Flags: -realm https://HOST/realms/REALM, and -realm-client ID -realm-secret-file FILE
of a client whose service account has the realm-management role
manage-identity-providers. -json prints JSON. For apply: -dry-run says what it would
do, and -prune deletes the providers that aren't in the file.`

func providersCmd(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("providers", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, providersUsage) }
	realm := fs.String("realm", "", "")
	client := fs.String("realm-client", "", "")
	secretFile := fs.String("realm-secret-file", "", "")
	asJSON := fs.Bool("json", false, "")
	dry := fs.Bool("dry-run", false, "")
	prune := fs.Bool("prune", false, "")
	// Flags may come after the command too.
	var rest []string
	for left := args; ; {
		if err := fs.Parse(left); err != nil {
			return err
		}
		if left = fs.Args(); len(left) == 0 {
			break
		}
		rest, left = append(rest, left[0]), left[1:]
	}
	want := map[string]int{"apply": 2, "list": 1, "delete": 2}
	if len(rest) == 0 || want[rest[0]] != len(rest) {
		fs.Usage()
		return errors.New("missing or wrong arguments")
	}
	if (*dry || *prune) && rest[0] != "apply" {
		return errors.New("-dry-run and -prune go with apply")
	}
	if *realm == "" || *client == "" || *secretFile == "" {
		return errors.New("-realm, -realm-client and -realm-secret-file are needed")
	}
	secret, err := os.ReadFile(*secretFile)
	if err != nil {
		return err
	}
	k := &auth.KeycloakAdmin{Issuer: *realm, ClientID: *client, ClientSecret: strings.TrimSpace(string(secret))}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	printJSON := func(v any) error {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
	switch rest[0] {
	case "delete":
		return k.DeleteProvider(ctx, rest[1])
	case "list":
		ps, err := k.Providers(ctx)
		if err != nil || *asJSON {
			return errors.Join(err, printJSON(ps))
		}
		for _, p := range ps {
			state := ""
			if !p.Enabled {
				state = "  (off)"
			}
			_, _ = fmt.Fprintf(stdout, "%s  %s%s\n  callback URL  %s\n", p.ID, p.DisplayName, state, p.CallbackURL)
			if p.RPEntityID != "" {
				_, _ = fmt.Fprintf(stdout, "  entity ID     %s\n", p.RPEntityID)
			}
			for _, t := range p.CertificatesUntil {
				note := ""
				if time.Until(t) < 30*24*time.Hour {
					note = "  <- soon, or past"
				}
				_, _ = fmt.Fprintf(stdout, "  certificate   until %s%s\n", t.Format(time.DateOnly), note)
			}
		}
		return nil
	}
	if rest[1] != "-" {
		f, err := os.Open(rest[1])
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		stdin = f
	}
	ps, err := auth.ReadProviders(stdin)
	if err != nil {
		return err
	}
	changes, err := k.SyncProviders(ctx, ps, *prune, *dry)
	if *asJSON {
		if changes == nil {
			changes = []auth.ProviderChange{}
		}
		return errors.Join(err, printJSON(changes))
	}
	for _, c := range changes {
		line := c.Did + " " + c.ID
		if len(c.Fields) > 0 {
			line += ": " + strings.Join(c.Fields, ", ")
		}
		if *dry && c.Did != "unchanged" {
			line = "would be " + line
		}
		_, _ = fmt.Fprintln(stdout, line)
	}
	return err
}
