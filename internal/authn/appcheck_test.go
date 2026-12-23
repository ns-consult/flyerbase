package authn

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAppCheckVerifier(t *testing.T) {
	key := newRSASigner(t, "ac1")
	v := &AppCheckVerifier{ProjectNumber: "123456", JWKSURL: keySet(t, key.jwk()).URL}
	v.inner().Now = func() time.Time { return now }
	base := func(over map[string]any) map[string]any {
		c := map[string]any{
			"iss": "https://firebaseappcheck.googleapis.com/123456", "sub": "1:123456:web:abc",
			"aud": []string{"projects/123456", "projects/acme-app"},
			"iat": now.Add(-time.Minute).Unix(), "exp": now.Add(time.Hour).Unix(),
		}
		for k, val := range over {
			if val == nil {
				delete(c, k)
			} else {
				c[k] = val
			}
		}
		return c
	}
	ctx := context.Background()
	app, err := v.VerifyApp(ctx, key.sign(t, "RS256", base(nil)))
	if err != nil || app != "1:123456:web:abc" {
		t.Fatalf("app %q, %v", app, err)
	}
	for name, tok := range map[string]string{
		"other project aud": key.sign(t, "RS256", base(map[string]any{"aud": []string{"projects/999"}})),
		"other issuer":      key.sign(t, "RS256", base(map[string]any{"iss": "https://firebaseappcheck.googleapis.com/999"})),
		"expired":           key.sign(t, "RS256", base(map[string]any{"exp": now.Add(-time.Hour).Unix()})),
		"no app":            key.sign(t, "RS256", base(map[string]any{"sub": ""})),
		"other key":         newRSASigner(t, "ac1").sign(t, "RS256", base(nil)),
		"an ID token":       key.sign(t, "RS256", fbClaims(nil)),
	} {
		if _, err := v.VerifyApp(ctx, tok); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
}
