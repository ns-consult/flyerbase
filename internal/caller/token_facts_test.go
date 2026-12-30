package caller

import (
	"encoding/base64"
	"net/http/httptest"
	"reflect"
	"testing"
)

func fromPayload(t *testing.T, payload string) Principal {
	t.Helper()
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set(PayloadHeader, base64.RawURLEncoding.EncodeToString([]byte(payload)))
	p, err := PrincipalFrom(r)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A custom claim doesn't stand in for what the user record says, and a token
// from before the record was in it means what it meant.
func TestTokenFactsAndCustomClaims(t *testing.T) {
	for name, c := range map[string]struct {
		payload  string
		token    map[string]any
		verified bool
	}{
		"both": {`{"sub":"u","email":"a@example.com","email_verified":false,"sign_in_provider":"phone","phone_number":"+491","auth_time":5,
			"claims":{"email":"boss@example.com","email_verified":true,"sub":"x","firebase":{"sign_in_provider":"google.com"},"plan":"pro"}}`,
			map[string]any{"sub": "u", "user_id": "u", "email": "a@example.com", "email_verified": false, "phone_number": "+491", "auth_time": int64(5),
				"firebase": map[string]any{"sign_in_provider": "phone"}, "plan": "pro"}, false},
		"no address":  {`{"sub":"u","email_verified":false}`, map[string]any{"sub": "u", "user_id": "u"}, false},
		"from before": {`{"sub":"u","claims":{"plan":"pro"}}`, map[string]any{"plan": "pro"}, true},
	} {
		p := fromPayload(t, c.payload)
		if !reflect.DeepEqual(p.Token, c.token) || p.Ref().Properties["emailVerified"] != c.verified {
			t.Errorf("%s: %v, verified %v; want %v, %v", name, p.Token, p.Ref().Properties["emailVerified"], c.token, c.verified)
		}
	}
	for payload, want := range map[string]bool{
		`{"sub":"a","kind":"agent","obo":"u"}`:                            true,
		`{"sub":"a","kind":"agent","obo":"u","obo_email_verified":true}`:  true,
		`{"sub":"a","kind":"agent","obo":"u","obo_email_verified":false}`: false,
	} {
		if got := fromPayload(t, payload).User().Properties["emailVerified"]; got != want {
			t.Errorf("%s: %v, want %v", payload, got, want)
		}
	}
}
