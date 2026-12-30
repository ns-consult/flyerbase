package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func TestIndexesListAndWait(t *testing.T) {
	pool := testenv.Postgres(t)
	ctx, st := t.Context(), &projection.Store{Pool: pool}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var schema string
	if err := pool.QueryRow(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	pg := os.Getenv("FLYERBASE_TEST_PG")
	if strings.Contains(pg, "?") {
		pg += "&"
	} else {
		pg += "?"
	}
	pg += "search_path=" + schema
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := indexesCmd(append(args, "-pg", pg), strings.NewReader(""), &out)
		return out.String(), err
	}
	file := filepath.Join(t.TempDir(), "firestore.indexes.json")
	if err := os.WriteFile(file, []byte(`{"indexes":[{"collectionGroup":"tasks","fields":[{"fieldPath":"a"},{"fieldPath":"t","order":"DESCENDING"}]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	conf, err := readIndexFile(file)
	if err != nil {
		t.Fatal(err)
	}

	// The service hasn't read the file: only waiting for the file knows.
	if out, err := run("wait"); err != nil || out != "every index of generation 1 is ready\n" {
		t.Errorf("%q, %v", out, err)
	}
	if _, err := run("wait", "-indexes", file, "-timeout", "20ms"); err == nil || !strings.Contains(err.Error(), "tasks (a ASCENDING, t DESCENDING)") {
		t.Errorf("before the service read the file: %v", err)
	}
	if err := st.DeclareIndexes(ctx, conf.Indexes); err != nil {
		t.Fatal(err)
	}
	if out, err := run("list"); err != nil || out != "building      tasks (a ASCENDING, t DESCENDING)\n" {
		t.Errorf("%q, %v", out, err)
	}
	if err := st.BuildDeclaredIndexes(ctx, 0, slog.Default()); err != nil {
		t.Fatal(err)
	}
	if _, err := run("wait", "-indexes", file); err != nil {
		t.Error(err)
	}

	// One that Postgres refuses: eleven fields are more than its indexes have columns for.
	ix := query.Index{Group: "tasks"}
	for i := range 11 {
		ix.Fields = append(ix.Fields, query.Order{Field: string(rune('a' + i)), Direction: "asc"})
	}
	if err := st.DeclareIndexes(ctx, append(conf.Indexes, ix)); err != nil {
		t.Fatal(err)
	}
	if err := st.BuildDeclaredIndexes(ctx, 0, slog.Default()); err != nil {
		t.Fatal(err)
	}
	out, err := run("list", "-json")
	var states []projection.IndexState
	if err != nil || json.Unmarshal([]byte(out), &states) != nil || len(states) != 2 || states[1].State != projection.IndexReady ||
		states[0].State != projection.IndexFailed || !strings.Contains(states[0].Error, "32 columns") {
		t.Errorf("%s, %v", out, err)
	}
	if out, err = run("list"); err != nil || !strings.HasPrefix(out, "failed        tasks (a ASCENDING, b ") || !strings.Contains(out, "\nready         tasks") || !strings.Contains(out, "32 columns") {
		t.Errorf("%q, %v", out, err)
	}
	if _, err := run("wait"); err == nil || !strings.Contains(err.Error(), "32 columns") {
		t.Errorf("waiting for an index that failed: %v", err)
	}
	if _, err := run("wait", "extra"); err == nil {
		t.Error("an extra argument is accepted")
	}
}
