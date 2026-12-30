package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIndexesCheck(t *testing.T) {
	file := filepath.Join(t.TempDir(), "firestore.indexes.json")
	if err := os.WriteFile(file, []byte(`{"indexes":[
	  {"collectionGroup":"tasks","fields":[{"fieldPath":"a"},{"fieldPath":"t","order":"DESCENDING"}]},
	  {"collectionGroup":"tasks","fields":[{"fieldPath":"b"},{"fieldPath":"t","order":"DESCENDING"}]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const byT = `"orderBy":[{"field":"t","direction":"desc"}]`
	const served = `{"collection":"tasks","where":[{"field":"a","op":"=="},{"field":"b","op":"in"}],` + byT + `}
	  [{"collection":"tasks"},{"collection":"tasks","where":[{"field":"__name__","op":">"}]},
	   {"collection":"teams/x/tasks","where":[{"or":[{"field":"a","op":"==","value":null},{"field":"b","op":"=="}]}],` + byT + `}]`
	const not = `{"collectionGroup":"tasks","where":[{"field":"a","op":"=="}],` + byT + `}`
	run := func(in string, args ...string) (string, error) {
		var out bytes.Buffer
		err := indexesCmd(append([]string{"check", "-indexes", file}, args...), strings.NewReader(in), &out)
		return out.String(), err
	}
	if out, err := run(served, "-"); err != nil || out != "4 of 4 queries are served\n" {
		t.Errorf("%q, %v", out, err)
	}
	out, err := run(served+not, "-")
	if want := "query 5: " + not + "\n  invalid query: missing index: this query needs a composite index: tasks (a ASCENDING, t DESCENDING) COLLECTION_GROUP\n4 of 5 queries are served\n"; !errors.Is(err, errNotServed) || out != want {
		t.Errorf("%q, %v", out, err)
	}
	out, err = run(served+not, "-json", "-")
	var list []servedQuery
	if json.Unmarshal([]byte(out), &list) != nil || !errors.Is(err, errNotServed) || len(list) != 5 || !list[0].Served || list[4].Served || !strings.Contains(list[4].Why, "tasks (a") {
		t.Errorf("%s, %v", out, err)
	}
	for _, in := range []string{``, `{`, `{"colection":"tasks"}`, `{"collection":"tasks","where":[{"field":"a","op":"~"}]}`, `7`} {
		if out, err := run(in, "-"); err == nil || errors.Is(err, errNotServed) {
			t.Errorf("%q: %q, %v", in, out, err)
		}
	}
}
