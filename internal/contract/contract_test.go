package contract

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/query"
)

var update = flag.Bool("update", false, "rewrite testdata/tickets.golden.yaml")

func loadAll(t *testing.T, files ...string) []Loaded {
	t.Helper()
	var out []Loaded
	for _, f := range files {
		c, err := Load(filepath.Join("testdata/tickets", f))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

func TestCompileGolden(t *testing.T) {
	res, err := Compile(loadAll(t, "tickets.yaml", "notes.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := res.Values.YAML()
	if err != nil {
		t.Fatal(err)
	}
	golden := "testdata/tickets.golden.yaml"
	if *update {
		if err := os.WriteFile(golden, got, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("generated values differ from %s (go test ./internal/contract -update):\n%s", golden, got)
	}

	v := res.Values
	if v.Data.Types["tickets"] != "Ticket" || v.Data.Types["notes"] != "Note" {
		t.Fatalf("types %v", v.Data.Types)
	}
	ix, err := query.ParseIndexes(strings.NewReader(v.Data.Indexes))
	if err != nil || len(ix) != 1 || ix[0].Group != "tickets" || ix[0].Fields[1].Direction != "desc" {
		t.Fatalf("indexes %+v %v", ix, err)
	}
	if !v.Tools.Enabled || !v.Realtime.Enabled || v.Archive != nil || len(v.Vectors.Specs) != 1 {
		t.Fatalf("surfaces %+v", v)
	}
	if !strings.Contains(v.Rules.Files["tickets.cedar"], `resource is Ticket`) {
		t.Fatalf("rules files %v", v.Rules.Files)
	}
	// What no generated resource enforces is said, not silently dropped.
	notes := strings.Join(res.Notes, "\n")
	for _, w := range []string{"tickets: spec.events", "tickets: spec.governance", "notes: spec.share"} {
		if !strings.Contains(notes, w) {
			t.Errorf("notes lack %q:\n%s", w, notes)
		}
	}
}

func TestCompileRefuses(t *testing.T) {
	base := loadAll(t, "tickets.yaml")[0]
	cases := map[string]struct {
		edit func(c *Loaded) []Loaded
		want string
	}{
		"two contracts claim a collection": {func(c *Loaded) []Loaded {
			o := loadAll(t, "notes.yaml")[0]
			o.Spec.Storage.Collection = "tickets"
			return []Loaded{*c, o}
		}, "both claim collection tickets"},
		"a contract twice": {func(c *Loaded) []Loaded { return []Loaded{*c, *c} }, "declared twice"},
		"index field not in schema": {func(c *Loaded) []Loaded {
			c.Spec.Storage.Indexes = [][]string{{"status", "priority"}}
			return []Loaded{*c}
		}, "field priority is not in the schema"},
		"search field not in schema": {func(c *Loaded) []Loaded {
			c.Spec.Serving.Search.Fields = []string{"summary"}
			return []Loaded{*c}
		}, "field summary is not in the schema"},
		"missing schema file": {func(c *Loaded) []Loaded {
			c.Spec.Schema.Ref = "nope.json"
			return []Loaded{*c}
		}, "spec.schema"},
		"missing rules file": {func(c *Loaded) []Loaded {
			c.Spec.Governance.Rules = "nope.cedar"
			return []Loaded{*c}
		}, "spec.governance.rules"},
		"invalid after load": {func(c *Loaded) []Loaded {
			c.Spec.Storage.EntityType = ""
			return []Loaded{*c}
		}, "entityType is required"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := base
			cp := *base.Contract
			cp.Spec.Schema = new(*base.Spec.Schema)
			cp.Spec.Serving.Search = new(*base.Spec.Serving.Search)
			c.Contract = &cp
			_, err := Compile(tc.edit(&c))
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %v, want %q", err, tc.want)
			}
		})
	}
}
