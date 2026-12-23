package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
)

func TestSharesOption(t *testing.T) {
	const dir = "../../internal/rules/testdata/ruleset"
	plain, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "shares.json")
	write := func(s string) {
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`[{"name": "posts-for-shop", "collection": "posts", "to": [{"project": "shop", "env": "prod", "issuer": "https://a"}]}]`)
	shared, err := rules.LoadDir(dir, sharesOption(p))
	if err != nil || shared.Revision == plain.Revision {
		t.Fatalf("with shares: %v %v", shared, err)
	}
	// A bad file fails the load, so the watcher keeps the live ruleset.
	write(`[{"name": "BAD"}]`)
	if _, err := rules.LoadDir(dir, sharesOption(p)); err == nil {
		t.Fatal("a bad shares file loaded")
	}
	// A deleted file shares nothing: the revision is the plain one again.
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if rs, err := rules.LoadDir(dir, sharesOption(p)); err != nil || rs.Revision != plain.Revision {
		t.Fatalf("after delete: %v %v", rs, err)
	}
	if rs, err := rules.LoadDir(dir, sharesOption("")); err != nil || rs.Revision != plain.Revision {
		t.Fatalf("no flag: %v %v", rs, err)
	}
}
