package auth

import (
	"errors"
	"flag"
	"fmt"
	"strings"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/caller"
)

// FirebaseFlags are the flags every API service takes to accept Firebase
// Auth ID tokens and App Check tokens next to Flyerbase tokens.
type FirebaseFlags struct {
	Project         *string
	JWKS            *string
	Tenants         *string
	RequireTenant   *bool
	AppCheck        *string
	RequireAppCheck *bool
	AppCheckJWKS    *string
}

// RegisterFirebaseFlags adds the flags to fs.
func RegisterFirebaseFlags(fs *flag.FlagSet) *FirebaseFlags {
	return &FirebaseFlags{
		Project: fs.String("firebase-project", "", "also accept Firebase Auth ID tokens of this Firebase project, mapped to the Flyerbase user linked to them (needs -issuer)"),
		JWKS:    fs.String("firebase-jwks", "", "JWKS URL for Firebase ID tokens (default Google's securetoken keys)"),
		Tenants: fs.String("firebase-tenants", "",
			"comma-separated Identity Platform tenants of that Firebase project whose people may come in, as tenant.UID (needs -firebase-project)"),
		RequireTenant: fs.Bool("require-firebase-tenant", false, "refuse Firebase ID tokens of people who are in no tenant (needs -firebase-tenants)"),
		AppCheck: fs.String("firebase-app-check", "",
			"Firebase project number whose App Check tokens (X-Firebase-AppCheck) are verified and passed to rules as the caller's app"),
		RequireAppCheck: fs.Bool("require-app-check", false, "refuse requests without a valid App Check token (needs -firebase-app-check)"),
		AppCheckJWKS:    fs.String("app-check-jwks", "", "JWKS URL for App Check tokens (default Google's App Check keys)"),
	}
}

// Check reports flag combinations that can't work.
func (f *FirebaseFlags) Check(issuer string) error {
	if *f.RequireAppCheck && *f.AppCheck == "" {
		return errors.New("-require-app-check needs -firebase-app-check")
	}
	if *f.RequireTenant && *f.Tenants == "" {
		return errors.New("-require-firebase-tenant needs -firebase-tenants")
	}
	if *f.Tenants != "" && *f.Project == "" {
		return errors.New("-firebase-tenants needs -firebase-project")
	}
	if err := checkTenants(f.tenants()); err != nil {
		return err
	}
	if *f.Project != "" && issuer == "" {
		return errors.New("-firebase-project needs -issuer")
	}
	return nil
}

// tenants are the names in -firebase-tenants, as they are.
func (f *FirebaseFlags) tenants() []string {
	if *f.Tenants == "" {
		return nil
	}
	return strings.Split(*f.Tenants, ",")
}

func checkTenants(names []string) error {
	seen := map[string]bool{}
	for _, name := range names {
		switch {
		case name == "":
			return errors.New("-firebase-tenants has an empty name")
		case strings.ContainsFunc(name, notInTenantName):
			return fmt.Errorf("-firebase-tenants: %q has other characters than letters, digits and hyphens", name)
		case seen[name]:
			return fmt.Errorf("-firebase-tenants has %q twice", name)
		}
		seen[name] = true
	}
	return nil
}

func notInTenantName(r rune) bool {
	return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-'
}

// Verifier is fb, plus Firebase ID tokens when -firebase-project is set.
func (f *FirebaseFlags) Verifier(js jetstream.JetStream, project, env string, fb *authn.Verifier) caller.TokenVerifier {
	firebase := FirebaseTokens(js, project, env, *f.Project, *f.JWKS)
	if firebase != nil {
		firebase.Tenants, firebase.RequireTenant = f.tenants(), *f.RequireTenant
	}
	return authn.Accept(fb, firebase)
}

// Apply sets a's verifier and App Check settings from the flags; fb is
// the Flyerbase token verifier, nil when there is no -issuer.
func (f *FirebaseFlags) Apply(a *caller.Authenticator, js jetstream.JetStream, project, env string, fb *authn.Verifier) {
	if fb != nil {
		a.Verifier = f.Verifier(js, project, env, fb)
	}
	a.AppCheck, a.RequireAppCheck = f.AppCheckVerifier(), *f.RequireAppCheck
}

// AppCheckVerifier is the App Check verifier, or nil without -firebase-app-check.
func (f *FirebaseFlags) AppCheckVerifier() caller.AppCheckVerifier {
	if *f.AppCheck == "" {
		return nil
	}
	return &authn.AppCheckVerifier{ProjectNumber: *f.AppCheck, JWKSURL: *f.AppCheckJWKS}
}
