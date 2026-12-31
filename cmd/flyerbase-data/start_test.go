package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/testenv"
	"github.com/ns-consult/flyerbase/internal/topics"
)

// TestRunAsAProgram is the service itself when TestAFailedStartEnds starts it.
func TestRunAsAProgram(t *testing.T) {
	args := os.Getenv("FLYERBASE_DATA_TEST_ARGS")
	if args == "" {
		t.Skip("only for TestAFailedStartEnds")
	}
	os.Args = os.Args[:1]
	var more []string
	if err := json.Unmarshal([]byte(args), &more); err != nil {
		t.Fatal(err)
	}
	os.Args = append(os.Args, more...)
	main()
}

// A start that fails has to end the program: only then does Kubernetes start it
// again. Closing the pool waits for the connections in use, and one can be in use
// for long: an index that is built concurrently waits for whoever holds an older
// snapshot, such as a session that an earlier version left behind.
func TestAFailedStartEnds(t *testing.T) {
	pg := os.Getenv("FLYERBASE_TEST_PG")
	if pg == "" {
		t.Skip("set FLYERBASE_TEST_PG")
	}
	nc, js := testenv.NATS(t)
	pool := testenv.Postgres(t)
	var schema string
	if err := pool.QueryRow(t.Context(), "SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	if err := (&projection.Store{Pool: pool}).Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), "DROP INDEX "+projection.Table(1)+"_data"); err != nil {
		t.Fatal(err)
	}
	old, err := pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Rollback(context.Background()) }()
	if _, err := old.Exec(t.Context(), "SELECT count(*) FROM "+projection.Table(1)); err != nil {
		t.Fatal(err)
	}
	// Another stream has the subjects of the topics, so theirs can't be made.
	cfg := topics.Env{Project: "p", Env: "e"}.StreamConfig()
	if _, err := js.CreateStream(t.Context(), jetstream.StreamConfig{Name: "IN_THE_WAY", Subjects: cfg.Subjects}); err != nil {
		t.Fatal(err)
	}
	sep := "?"
	if strings.Contains(pg, "?") {
		sep = "&"
	}
	args, err := json.Marshal([]string{"-addr", "127.0.0.1:0", "-nats", nc.ConnectedUrl(), "-pg", pg + sep + "search_path=" + schema,
		"-project", "p", "-env", "e", "-replicas", "1", "-trust-payload-header", "-live-roles"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRunAsAProgram$")
	cmd.Env = append(os.Environ(), "FLYERBASE_DATA_TEST_ARGS="+string(args))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	start := time.Now()
	err = cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("still there after %s, neither serving nor ended:\n%s", time.Since(start).Round(time.Second), out.String())
	}
	if err == nil || !strings.Contains(out.String(), "topics stream") {
		t.Errorf("ended with %v:\n%s", err, out.String())
	}
}
