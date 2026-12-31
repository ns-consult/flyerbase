package auth_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/auth"
)

func TestRealmCommand(t *testing.T) {
	dir := t.TempDir()
	put := func(name, s string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	var asked []string
	starting := 0
	kc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.Path)
		if r.URL.Path == "/realms/master" {
			if starting--; starting >= 0 {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			return
		}
		if strings.HasSuffix(r.URL.Path, "/token") {
			if _ = r.ParseForm(); r.Form.Get("password") != "pw" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"access_token":"t","expires_in":60}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer kc.Close()
	file := put("realm.json", `{"realm":"acme","clients":[{"clientId":"web","secret":"${WEB_SECRET}"}]}`)
	pw := put("pw", "pw\n")
	admin := []string{"apply", file, "-keycloak", kc.URL, "-admin", "root", "-admin-password-file", pw}
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := auth.RealmCommand(args, strings.NewReader(""), &out)
		return out.String(), err
	}

	if _, err := run(append(admin, "-dry-run")...); err == nil || !strings.Contains(err.Error(), "WEB_SECRET") {
		t.Fatalf("a variable that isn't set: %v", err)
	}
	t.Setenv("WEB_SECRET", "s")
	out, err := run(append(admin, "-dry-run")...)
	if err != nil || out != "would be created realm\nwould be created client web\n" {
		t.Fatalf("%q %v", out, err)
	}
	if want := "POST /realms/master/protocol/openid-connect/token,GET /admin/realms/acme"; strings.Join(asked, ",") != want {
		t.Fatalf("asked %v", asked)
	}
	if out, err = run(append(admin, "-dry-run", "-json")...); err != nil || !strings.Contains(out, `"what": "client web"`) {
		t.Fatalf("%q %v", out, err)
	}
	for _, args := range [][]string{
		{"apply", file}, {"apply", "-keycloak", kc.URL}, {"apply", file, "-keycloak", kc.URL},
		append(admin, "-realm-client", "x", "-realm-secret-file", pw),
	} {
		if _, err := run(args...); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
	starting, asked = 1, nil
	if _, err := run(append(admin, "-dry-run", "-wait", "1m")...); err != nil || len(asked) != 4 {
		t.Fatalf("a Keycloak that is starting: %v, asked %v", err, asked)
	}
	put("pw", "wrong")
	if _, err := run(admin...); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("a wrong password: %v", err)
	}
}
