package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func TestUsersImportForARealm(t *testing.T) {
	nc, js := testenv.NATS(t)
	dir := &auth.Directory{JS: js, Project: "acme", Env: "prod"}
	if err := dir.Ensure(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	export := `{"users": [
	  {"localId": "u1", "email": "a@example.com", "passwordHash": "aA==",
	   "providerUserInfo": [{"providerId": "google.com", "rawId": "g1"}, {"providerId": "password", "rawId": "a@example.com"}]},
	  {"localId": "u2", "phoneNumber": "+15550100", "providerUserInfo": [{"providerId": "phone", "rawId": "+15550100"}]}]}`
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := usersCmd(append(args, "import", "-", "-nats", nc.ConnectedUrl(), "-project", "acme", "-env", "prod", "-firebase-project", "acme-fb"),
			strings.NewReader(export), &out)
		return out.String(), err
	}
	const realm = "https://id.example.com/realms/acme"
	file := filepath.Join(t.TempDir(), "realm-users.json")
	for _, args := range [][]string{
		{"-realm", realm}, // the users would not be in the realm
		{"-realm-users", file},
		{"-realm-provider", "google.com=google"},
		{"-realm-passwords"},
		{"-realm", realm + "/", "-realm-users", file},
		{"-realm", realm, "-realm-users", file, "-realm-provider", "google.com"},
	} {
		if out, err := run(args...); err == nil {
			t.Errorf("%v was taken: %s", args, out)
		}
	}
	out, err := run("-realm", realm, "-realm-users", file, "-realm-provider", "google.com=google", "-dry-run")
	if err != nil || !strings.Contains(out, "for the realm to load: 1\n") {
		t.Fatalf("dry run: %v\n%s", err, out)
	}
	if _, err := os.Stat(file); err == nil {
		t.Error("a dry run wrote the file")
	}
	out, err = run("-realm", realm, "-realm-users", file, "-realm-provider", "google.com=google")
	want := `for the realm to load: 1
of them need a new password: 1 (the realm gets no password hashes)
can't use phone in the realm: 1
  u2
no way into the realm: 1 (no email address, and no provider that it has)
  u2
`
	if err != nil || !strings.HasSuffix(out, want) || strings.Contains(out, "keep signing in through Firebase") {
		t.Fatalf("import: %v\n%s", err, out)
	}
	// The hash in this export has no salt.
	pw, err := run("-realm", realm, "-realm-users", file, "-realm-provider", "google.com=google", "-realm-passwords")
	if err != nil || !strings.Contains(pw, "password hashes that can't be used: 1 (the hash has no salt, so it isn't Firebase's own)\n  u1\n") {
		t.Fatalf("with passwords: %v\n%s", err, pw)
	}
	export = strings.Replace(export, `"passwordHash": "aA=="`, `"passwordHash": "aA==", "salt": "c2FsdA=="`, 1)
	pw, err = run("-realm", realm, "-realm-users", file, "-realm-provider", "google.com=google", "-realm-passwords")
	if err != nil || !strings.Contains(pw, "of them keep their Firebase password: 1\n") || strings.Contains(pw, "need a new password") {
		t.Fatalf("with passwords: %v\n%s", err, pw)
	}
	st, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("others can read the addresses: %v", st.Mode())
	}
	if b, _ := os.ReadFile(file); !bytes.Contains(b, []byte(`"identityProvider": "google"`)) {
		t.Errorf("the file lacks the Google identity: %s", b)
	}
	u, err := dir.Get(context.Background(), "u1")
	if err != nil || u.Providers[len(u.Providers)-1].Issuer != realm {
		t.Errorf("u1: %+v, %v", u, err)
	}
}
