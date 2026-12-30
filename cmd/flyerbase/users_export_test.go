package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func TestUsersExportCLI(t *testing.T) {
	nc, js := testenv.NATS(t)
	run := func(env, stdin string, args ...string) (string, error) {
		var out bytes.Buffer
		err := usersCmd(append(args, "-nats", nc.ConnectedUrl(), "-project", "acme", "-env", env), strings.NewReader(stdin), &out)
		return out.String(), err
	}
	file := filepath.Join(t.TempDir(), "users.jsonl")
	if _, err := run("prod", "", "export", file); err == nil {
		t.Fatal("exported an environment that isn't there")
	}
	if _, err := os.Stat(file); err == nil {
		t.Fatal("a failed export left a file")
	}
	for _, env := range []string{"prod", "copy"} {
		if err := (&auth.Directory{JS: js, Project: "acme", Env: env}).Ensure(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := run("prod", "", "export", file); err != nil || out != "exported: 0\n" {
		t.Fatalf("nobody: %q, %v", out, err)
	}
	if _, err := run("prod", `{"users": [{"localId": "u1", "email": "a@example.com"}, {"localId": "u2"}]}`, "import", "-", "-firebase-project", "acme-fb"); err != nil {
		t.Fatal(err)
	}
	if out, err := run("prod", "", "export", file); err != nil || out != "exported: 2\n" {
		t.Fatalf("export: %q, %v", out, err)
	}
	if fi, err := os.Stat(file); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the file has mode %v, %v; want 0600", fi.Mode(), err)
	}
	if left, err := os.ReadDir(filepath.Dir(file)); err != nil || len(left) != 1 {
		t.Errorf("files beside it: %v, %v", left, err)
	}

	if out, err := run("copy", "", "import", file, "-dry-run"); err != nil || !strings.HasPrefix(out, "would import: 2 created") {
		t.Fatalf("dry run: %q, %v", out, err)
	}
	if out, err := run("copy", "", "import", file); err != nil || out != "imported: 2 created, 0 updated, 0 unchanged, 0 conflicts\n" {
		t.Fatalf("import: %q, %v", out, err)
	}
	was, _ := run("prod", "", "list", "-json")
	if is, err := run("copy", "", "list", "-json"); err != nil || is != was || !strings.Contains(is, "a@example.com") {
		t.Errorf("the copy has\n%s want\n%s(%v)", is, was, err)
	}

	// Through a pipe.
	whole, err := run("prod", "", "export", "-")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := run("copy", whole, "import", "-"); err != nil || !strings.Contains(out, "2 unchanged") {
		t.Errorf("through a pipe: %q, %v", out, err)
	}
	if _, err := run("copy", whole[:len(whole)/2], "import", "-"); err == nil || !strings.Contains(err.Error(), "too early") {
		t.Errorf("half of it: %v", err)
	}
	for _, flags := range [][]string{{"-firebase-project", "acme-fb"}, {"-realm", "https://id.example.com/realms/acme", "-realm-users", file + ".realm"}} {
		if _, err := run("copy", whole, append([]string{"import", "-"}, flags...)...); err == nil || !strings.Contains(err.Error(), "from Firebase") {
			t.Errorf("import with %v: %v", flags, err)
		}
	}
	for _, args := range [][]string{{"export"}, {"export", file, "more"}, {"export", file, "-dry-run"}, {"export", file, "-json"}} {
		if _, err := run("prod", "", args...); err == nil {
			t.Errorf("%v was taken", args)
		}
	}
}
