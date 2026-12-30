package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestProvidersCmd runs the command against a stand-in for the realm.
// TestKeycloakProviders has a real one.
func TestProvidersCmd(t *testing.T) {
	var writes []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/token"):
			_, _ = fmt.Fprint(w, `{"access_token":"t","expires_in":60}`)
		case strings.HasSuffix(r.URL.Path, "/openid-configuration"):
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": srv.URL + "/idp", "authorization_endpoint": srv.URL + "/a", "token_endpoint": srv.URL + "/t", "jwks_uri": srv.URL + "/k"})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/instances"):
			_, _ = fmt.Fprint(w, `[{"alias":"saml.old","displayName":"Old","enabled":false,"config":{"entityId":"us"}},{"alias":"google"}]`)
		case r.Method == http.MethodGet:
			_, _ = fmt.Fprint(w, `[]`)
		default:
			writes = append(writes, r.Method+" "+r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	realm := []string{"-realm", srv.URL + "/realms/r", "-realm-client", "c", "-realm-secret-file", secret}
	file := `[{"providerId":"oidc.bee","issuer":"` + srv.URL + `/idp","clientId":"c","clientSecret":"s"}]`
	run := func(args ...string) (string, error) {
		writes = nil
		var out strings.Builder
		err := providersCmd(append(args, realm...), strings.NewReader(file), &out)
		return out.String(), err
	}
	out, err := run("apply", "-", "-prune", "-dry-run")
	if err != nil || out != "would be created oidc.bee\nwould be deleted saml.old\n" || len(writes) > 0 {
		t.Errorf("%q, %v, %v", out, err, writes)
	}
	if out, err = run("apply", "-"); err != nil || out != "created oidc.bee\n" || len(writes) == 0 || !strings.HasPrefix(writes[0], "POST ") {
		t.Errorf("%q, %v, %v", out, err, writes)
	}
	want := "saml.old  Old  (off)\n  callback URL  " + srv.URL + "/realms/r/broker/saml.old/endpoint\n  entity ID     us\n"
	if out, err = run("list"); err != nil || out != want {
		t.Errorf("%q, %v", out, err)
	}
	if _, err = run("delete", "saml.old"); err != nil || len(writes) != 1 || !strings.HasSuffix(writes[0], "/saml.old") {
		t.Errorf("%v, %v", err, writes)
	}
	for _, args := range [][]string{{}, {"apply"}, {"list", "-prune"}, {"delete", "google"}, {"drop", "x"}} {
		if _, err := run(args...); err == nil || len(writes) > 0 {
			t.Errorf("%v: %v, %v", args, err, writes)
		}
	}
}
