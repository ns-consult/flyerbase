package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A question about a file is one for the file itself, not for its entry in a
// list, as the Storage API says it in context.listing.
func TestAskFileIsNoListing(t *testing.T) {
	dir := askFileRuleset(t)
	schema := filepath.Join(dir, "schema.cedarschema")
	b, err := os.ReadFile(schema)
	if err != nil {
		t.Fatal(err)
	}
	with := strings.Replace(string(b), "  updateMask?: Set<String>,", "  updateMask?: Set<String>,\n  listing?: Bool,", 1)
	if err := os.WriteFile(schema, []byte(with), 0o600); err != nil {
		t.Fatal(err)
	}
	policies := `@id("get")
permit (principal, action == Action::"readObject", resource in Folder::"docs")
when { context has listing && !context.listing };

@id("list")
permit (principal, action == Action::"readObject", resource in Folder::"names")
when { context has listing && context.listing };
`
	if err := os.WriteFile(filepath.Join(dir, "listing.cedar"), []byte(policies), 0o600); err != nil {
		t.Fatal(err)
	}
	entities := askFileEntities(t)
	for path, want := range map[string]string{"docs/a.txt": "yes", "names/a.txt": "no"} {
		out, _, err := runAskFileCmd("-entities", entities, dir, "Guest::anon", "readObject", "StorageObject::"+path)
		if !strings.HasPrefix(out, want) {
			t.Errorf("%s: %q, %v, want %s", path, out, err, want)
		}
	}
}
