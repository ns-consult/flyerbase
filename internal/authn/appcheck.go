package authn

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

// AppCheckJWKSURL serves the public keys Firebase App Check signs tokens with.
const AppCheckJWKSURL = "https://firebaseappcheck.googleapis.com/v1/jwks"

// AppCheckHeader is the header Firebase SDKs send App Check tokens in.
const AppCheckHeader = "X-Firebase-AppCheck"

// AppCheckVerifier verifies Firebase App Check tokens for one Firebase
// project, the checks Firebase documents for a custom backend: RS256 with a
// key from AppCheckJWKSURL, iss https://firebaseappcheck.googleapis.com/{project
// number}, aud containing projects/{project number}, and exp. It returns the
// app id (the token's sub), so rules can tell which registered app called.
type AppCheckVerifier struct {
	// ProjectNumber is the Firebase project's number, not its id.
	ProjectNumber string
	// JWKSURL defaults to AppCheckJWKSURL; tests point it at a local key.
	JWKSURL string

	once sync.Once
	v    *Verifier
}

func (a *AppCheckVerifier) inner() *Verifier {
	a.once.Do(func() {
		url := a.JWKSURL
		if url == "" {
			url = AppCheckJWKSURL
		}
		a.v = &Verifier{Issuer: "https://firebaseappcheck.googleapis.com/" + a.ProjectNumber,
			Audience: "projects/" + a.ProjectNumber, JWKSURL: url, Alg: "RS256", CacheFor: time.Hour}
	})
	return a.v
}

// VerifyApp checks an App Check token and returns the app id.
func (a *AppCheckVerifier) VerifyApp(ctx context.Context, token string) (string, error) {
	if a.ProjectNumber == "" {
		return "", fmt.Errorf("%w: no Firebase project number configured", ErrInvalid)
	}
	raw, err := a.inner().Verify(ctx, token)
	if err != nil {
		return "", err
	}
	var c struct {
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return "", fmt.Errorf("%w: payload json", ErrInvalid)
	}
	return c.Sub, nil
}
