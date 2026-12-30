package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"time"

	"github.com/ns-consult/flyerbase/internal/pgconnect"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/query"
)

const indexesUsage = `usage: flyerbase indexes <command> [flags]

  check -indexes FILE [-json] QUERIES
        say which of an app's queries the declared composite indexes don't serve, and
        the index that each of them needs. The Data API refuses those. QUERIES has
        queries as the Data API takes them, one after the other or in a list; - is
        standard input. A value can be left out:

          {"collection": "tasks", "where": [{"field": "team", "op": "=="}], "orderBy": [{"field": "due"}]}

        It ends with status 3 if a query isn't served.
  list -pg URL [-generation N] [-json]
        print each declared composite index with its state: ready, building or failed,
        with the error; and removed for one that isn't declared any more and goes soon
  wait -pg URL [-indexes FILE] [-generation N] [-timeout 30m]
        wait until every index is ready. It fails at once if one couldn't be built,
        and when the time is up. With FILE it waits for the indexes of the file, also
        if the service hasn't read it yet: use that after deploying it.

FILE is a firestore.indexes.json. Without -generation it is the live one.`

var errNotServed = errors.New("not every query is served")

// servedQuery is what check says of a query.
type servedQuery struct {
	Query  json.RawMessage `json:"query"`
	Served bool            `json:"served"`
	Why    string          `json:"why,omitempty"`
}

func indexesCmd(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) > 0 && (args[0] == "list" || args[0] == "wait") {
		return indexStatesCmd(args[0], args[1:], stdout)
	}
	fs := flag.NewFlagSet("indexes check", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, indexesUsage) }
	file := fs.String("indexes", "", "")
	asJSON := fs.Bool("json", false, "")
	if len(args) == 0 || args[0] != "check" {
		fs.Usage()
		return errors.New("missing or wrong arguments")
	}
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *file == "" || fs.NArg() != 1 {
		fs.Usage()
		return errors.New("missing or wrong arguments")
	}
	conf, err := readIndexFile(*file)
	if err != nil {
		return err
	}
	if name := fs.Arg(0); name != "-" {
		q, err := os.Open(name)
		if err != nil {
			return err
		}
		defer func() { _ = q.Close() }()
		stdin = q
	}
	queries, err := readQueries(stdin)
	if err != nil {
		return err
	}
	out := make([]servedQuery, len(queries))
	missing := 0
	for i, raw := range queries {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		var q query.Query
		if err := dec.Decode(&q); err != nil {
			return fmt.Errorf("query %d: %w", i+1, err)
		}
		fillValues(q.Where)
		out[i] = servedQuery{Query: raw, Served: true}
		switch err := query.CheckIndexes(q, conf.Indexes); {
		case errors.Is(err, query.ErrNeedsIndex):
			out[i].Served, out[i].Why = false, err.Error()
			missing++
		case err != nil:
			return fmt.Errorf("query %d: %w", i+1, err)
		}
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			return err
		}
	} else {
		for i, s := range out {
			if !s.Served {
				var one bytes.Buffer
				_ = json.Compact(&one, s.Query)
				_, _ = fmt.Fprintf(stdout, "query %d: %s\n  %s\n", i+1, one.Bytes(), s.Why)
			}
		}
		_, _ = fmt.Fprintf(stdout, "%d of %d queries are served\n", len(out)-missing, len(out))
	}
	if missing > 0 {
		return errNotServed
	}
	return nil
}

func readIndexFile(name string) (query.IndexConfig, error) {
	f, err := os.Open(name)
	if err != nil {
		return query.IndexConfig{}, err
	}
	defer func() { _ = f.Close() }()
	conf, err := query.ParseIndexConfig(f)
	if err != nil {
		return conf, fmt.Errorf("%s: %w", name, err)
	}
	for _, w := range conf.Warnings {
		fmt.Fprintf(os.Stderr, "%s: ignored: %s\n", name, w)
	}
	return conf, nil
}

// indexStatesCmd is `flyerbase indexes list` and `wait`.
func indexStatesCmd(cmd string, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("indexes "+cmd, flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, indexesUsage) }
	pgURL := fs.String("pg", os.Getenv("FLYERBASE_PG_URL"), "")
	gen := fs.Int("generation", 0, "")
	var asJSON bool
	var file string
	var timeout time.Duration
	if cmd == "list" {
		fs.BoolVar(&asJSON, "json", false, "")
	} else {
		fs.StringVar(&file, "indexes", "", "")
		fs.DurationVar(&timeout, "timeout", 30*time.Minute, "")
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 || *pgURL == "" {
		fs.Usage()
		return errors.New("missing or wrong arguments")
	}
	var want []query.Index
	if file != "" {
		conf, err := readIndexFile(file)
		if err != nil {
			return err
		}
		want = append([]query.Index{}, conf.Indexes...)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	pool, err := pgconnect.New(ctx, *pgURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	store := &projection.Store{Pool: pool}
	if *gen == 0 {
		if *gen, err = store.Live(ctx); err != nil {
			return err
		}
	}
	if cmd == "wait" {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		last := -1
		if err := store.WaitForIndexes(ctx, *gen, want, func(left []projection.IndexState) {
			if len(left) != last && len(left) > 0 {
				last = len(left)
				fmt.Fprintf(os.Stderr, "%d indexes aren't ready yet, next %s\n", last, left[0].Index)
			}
		}); err != nil {
			return err
		}
		_, err := fmt.Fprintf(stdout, "every index of generation %d is ready\n", *gen)
		return err
	}
	states, err := store.IndexStates(ctx, *gen)
	if err != nil {
		return err
	}
	if asJSON {
		if states == nil {
			states = []projection.IndexState{}
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(states)
	}
	for _, st := range states {
		state := st.State
		if st.Percent != nil {
			state = fmt.Sprintf("%s %d%%", state, *st.Percent)
		}
		if _, err := fmt.Fprintf(stdout, "%-13s %s\n", state, st.Index); err != nil {
			return err
		}
		if st.Error != "" {
			_, _ = fmt.Fprintf(stdout, "              %s\n", st.Error)
		}
	}
	return nil
}

// readQueries reads JSON objects, one after the other or in lists.
func readQueries(r io.Reader) ([]json.RawMessage, error) {
	var out []json.RawMessage
	for dec := json.NewDecoder(r); ; {
		var v json.RawMessage
		if err := dec.Decode(&v); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("queries: %w", err)
		}
		if v[0] != '[' {
			out = append(out, v)
			continue
		}
		var list []json.RawMessage
		if err := json.Unmarshal(v, &list); err != nil {
			return nil, fmt.Errorf("queries: %w", err)
		}
		out = append(out, list...)
	}
	if len(out) == 0 {
		return nil, errors.New("there are no queries")
	}
	return out, nil
}

// fillValues gives a filter without a value one, since only its shape counts.
func fillValues(fs []query.Filter) {
	for i := range fs {
		f := &fs[i]
		fillValues(f.Or)
		fillValues(f.And)
		if f.Value != nil || f.IsComposite() {
			continue
		}
		var v any = 0
		if f.Field == query.DocumentID {
			v = "a"
		}
		switch f.Op {
		case query.OpIn, query.OpNotIn, query.OpArrayContainsAny:
			v = []any{v}
		}
		f.Value = v
	}
}
