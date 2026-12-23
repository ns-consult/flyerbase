package auth

import (
	"errors"
	"flag"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/caller"
)

// FirebaseFlags are the flags every API service takes to accept Firebase
// Auth ID tokens and App Check tokens next to Flyerbase tokens.
type FirebaseFlags struct {
	Project         *string
	JWKS            *string
	AppCheck        *string
	RequireAppCheck *bool
	AppCheckJWKS    *string
}

// RegisterFirebaseFlags adds the flags to fs.
func RegisterFirebaseFlags(fs *flag.FlagSet) *FirebaseFlags {
	return &FirebaseFlags{
		Project: fs.String("firebase-project", "", "also accept Firebase Auth ID tokens of this Firebase project, mapped to the Flyerbase user linked to them (needs -issuer)"),
		JWKS:    fs.String("firebase-jwks", "", "JWKS URL for Firebase ID tokens (default Google's securetoken keys)"),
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
	if *f.Project != "" && issuer == "" {
		return errors.New("-firebase-project needs -issuer")
	}
	return nil
}

// Verifier is fb, plus Firebase ID tokens when -firebase-project is set.
func (f *FirebaseFlags) Verifier(js jetstream.JetStream, project, env string, fb *authn.Verifier) caller.TokenVerifier {
	return authn.Accept(fb, FirebaseTokens(js, project, env, *f.Project, *f.JWKS))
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
