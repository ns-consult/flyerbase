package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func TestUsersExportForFirebase(t *testing.T) {
	nc, js := testenv.NATS(t)
	run := func(stdin string, args ...string) (string, error) {
		var out bytes.Buffer
		err := usersCmd(append(args, "-nats", nc.ConnectedUrl(), "-project", "acme", "-env", "prod"), strings.NewReader(stdin), &out)
		return out.String(), err
	}
	if err := (&auth.Directory{JS: js, Project: "acme", Env: "prod"}).Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := run(`{"users": [{"localId": "u1", "email": "a@example.com"}, {"localId": "u2", "email": "b@example.com"},
		{"localId": "u3", "email": "c@example.com", "customAttributes": "{\"iss\":\"x\"}"}]}`, "import", "-", "-firebase-project", "acme-fb"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	old, file := filepath.Join(dir, "old.json"), filepath.Join(dir, "back.json")
	if err := os.WriteFile(old, []byte(`{"users": [{"localId": "u1", "email": "a@example.com"}, {"localId": "x"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	back := []string{"export", file, "-firebase-project", "acme-fb", "-firebase-users", old}
	out, err := run("", back...)
	want := "for Firebase to import: 1 (1 are the same there)\nof them need a new password, or a link by email: 1\n  u2\nonly in Firebase: 1\n  not in the file u3: Firebase takes no claim iss\n"
	if out != want || err == nil || err.Error() != "1 users aren't in the file" {
		t.Errorf("export: %q, %v", out, err)
	}
	var f struct{ Users []map[string]any }
	b, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(b, &f) != nil || len(f.Users) != 1 || f.Users[0]["localId"] != "u2" {
		t.Errorf("the file: %s, %v", b, err)
	}
	if fi, err := os.Stat(file); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the file has mode %v, %v; want 0600", fi.Mode(), err)
	}
	var rep auth.FirebaseReport
	if out, _ := run("", append(back, "-json")...); json.Unmarshal([]byte(out), &rep) != nil || rep.Users != 1 || len(rep.Refused) != 1 {
		t.Errorf("as JSON: %s", out)
	}

	for want, args := range map[string][]string{
		"needs -firebase-users":           {"export", file, "-firebase-project", "acme-fb"},
		"only for -firebase-project":      {"export", file, "-firebase-users", old},
		"-json goes with export only for": {"export", file, "-json"},
		"go with -realm only":             append(back, "-realm-client", "c"),
		"-realm needs -realm-client":      append(back, "-realm", "https://id.example/realms/a"),
		"goes to a file":                  {"export", "-", "-firebase-project", "acme-fb", "-firebase-users", old},
		"goes with export only":           {"import", old, "-firebase-project", "acme-fb", "-firebase-users", old},
	} {
		if _, err := run("", args...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: %v, want %q", args, err, want)
		}
	}
}
