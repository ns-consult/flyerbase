package auth

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"
)

const realmUsage = `usage: flyerbase realm apply <file|-> -keycloak https://HOST [flags]

Makes a Keycloak realm have what the file says: its settings, clients with their
mappers and scopes, sign-in providers, roles, and what a client's service account
may do. It makes the realm if there is none. Running it again changes nothing, and
nobody is signed out.

The file has the form that Keycloak imports and exports (docs/auth-api.md, "A realm
as code"). ${NAME} in it stands for the environment variable NAME, for secrets. What
the file doesn't name stays, and is never deleted: a client that isn't in the file is
printed. What the command can't bring about, such as people and groups, is an error.

Sign in with one of:
  -admin NAME -admin-password-file FILE        an administrator of the whole Keycloak
  -realm-client ID -realm-secret-file FILE     a client of the realm whose service account
                                               has the realm-management role realm-admin.
                                               It can't make a new realm

-dry-run says what would change. -json prints JSON. -wait 5m waits that long for a
Keycloak that is starting.`

// RealmCommand is `flyerbase realm`, and `flyerbase-auth realm` in the job of the chart
// deploy/charts/flyerbase-identity.
func RealmCommand(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("realm", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, realmUsage) }
	base := fs.String("keycloak", "", "")
	admin := fs.String("admin", "", "")
	passwordFile := fs.String("admin-password-file", "", "")
	client := fs.String("realm-client", "", "")
	secretFile := fs.String("realm-secret-file", "", "")
	asJSON := fs.Bool("json", false, "")
	dry := fs.Bool("dry-run", false, "")
	wait := fs.Duration("wait", 0, "")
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
	if len(rest) != 2 || rest[0] != "apply" || *base == "" {
		fs.Usage()
		return errors.New("missing or wrong arguments")
	}
	byAdmin, byClient := *admin != "" && *passwordFile != "", *client != "" && *secretFile != ""
	if byAdmin == byClient {
		return errors.New("either -admin and -admin-password-file or -realm-client and -realm-secret-file are needed")
	}
	a := &RealmAdmin{URL: *base, ClientID: *client, User: *admin}
	file, to := *secretFile, &a.ClientSecret
	if byAdmin {
		file, to = *passwordFile, &a.Password
	}
	secret, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	*to = strings.TrimSpace(string(secret))
	if rest[1] != "-" {
		f, err := os.Open(rest[1])
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		stdin = f
	}
	realm, err := ReadRealm(stdin, os.LookupEnv)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := a.ready(ctx, *wait); err != nil {
		return err
	}
	changes, err := a.Sync(ctx, realm, *dry)
	if *asJSON {
		if changes == nil {
			changes = []RealmChange{}
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return errors.Join(err, enc.Encode(changes))
	}
	for _, c := range changes {
		line := c.Did + " " + c.What
		if c.Did == NotInFile {
			line = c.What + " is not in the file, and stays"
		} else if *dry {
			line = "would be " + line
		}
		if len(c.Fields) > 0 {
			line += ": " + strings.Join(c.Fields, ", ")
		}
		_, _ = fmt.Fprintln(stdout, line)
	}
	return err
}

// ready waits until Keycloak answers.
func (a *RealmAdmin) ready(ctx context.Context, wait time.Duration) error {
	for until := time.Now().Add(wait); time.Now().Before(until); {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(a.URL, "/")+"/realms/master", nil)
		if err != nil {
			return err
		}
		if resp, err := a.client().Do(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return nil // Sync says what is wrong
}
