package auth

import (
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/authn"
)

// FirebaseTokens is the Firebase ID token verifier a service uses to accept
// Firebase Auth tokens directly: a Firebase uid maps to the Flyerbase user
// the Auth API linked to it (see LinkResolver). It returns nil when
// firebaseProject is empty. jwksURL is for tests; empty means Google's keys.
func FirebaseTokens(js jetstream.JetStream, project, env, firebaseProject, jwksURL string) *authn.FirebaseVerifier {
	if firebaseProject == "" {
		return nil
	}
	return &authn.FirebaseVerifier{
		Project:  firebaseProject,
		JWKSURL:  jwksURL,
		Subjects: &LinkResolver{Dir: &Directory{JS: js, Project: project, Env: env}},
	}
}
