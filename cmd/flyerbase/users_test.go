package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func TestUsersImportCLI(t *testing.T) {
	nc, js := testenv.NATS(t)
	url := nc.ConnectedUrl()
	export := `{"users": [
	  {"localId": "u1", "email": "a@example.com", "passwordHash": "aA==",
	   "providerUserInfo": [{"providerId": "google.com", "rawId": "g1"}, {"providerId": "password", "rawId": "a@example.com"}]},
	  {"localId": "u2"}]}`
	file := filepath.Join(t.TempDir(), "users.json")
	if err := os.WriteFile(file, []byte(export), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := usersCmd(append(args, "-nats", url, "-project", "acme", "-env", "prod", "-firebase-project", "acme-fb"), nil, &out)
		return out.String(), err
	}
	if _, err := run("import", file); err == nil || !strings.Contains(err.Error(), "Auth API") {
		t.Fatalf("import without the stream: %v", err)
	}
	dir := &auth.Directory{JS: js, Project: "acme", Env: "prod"}
	if err := dir.Ensure(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	out, err := run("import", file, "-dry-run")
	if err != nil || !strings.Contains(out, "would import: 2 created") {
		t.Fatalf("dry run: %q, %v", out, err)
	}
	out, err = run("import", file)
	if err != nil || !strings.Contains(out, "imported: 2 created, 0 updated") ||
		!strings.Contains(out, "password hashes not imported: 1") || !strings.Contains(out, "provider links not imported: password 1") {
		t.Fatalf("import: %q, %v", out, err)
	}
	out, err = run("import", file, "-json")
	var rep auth.ImportReport
	if err != nil || json.Unmarshal([]byte(out), &rep) != nil || rep.Unchanged != 2 {
		t.Fatalf("re-import: %q, %v", out, err)
	}
	u, err := dir.ByProvider(context.Background(), auth.ProviderLink{Issuer: auth.FirebaseIssuer("acme-fb"), Subject: "u1"})
	if err != nil || u.UID != "u1" {
		t.Fatalf("firebase link: %+v, %v", u, err)
	}
	if _, err := run("import"); err == nil {
		t.Fatal("import without a file accepted")
	}
}
