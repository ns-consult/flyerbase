package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/ns-consult/flyerbase/internal/query"
)

const indexesUsage = `usage: flyerbase indexes check -indexes FILE [-json] QUERIES

check says which of an app's queries the declared composite indexes don't serve,
and the index that each of them needs. The Data API refuses those. FILE is a
firestore.indexes.json. QUERIES has queries as the Data API takes them, one after
the other or in a list; - is standard input. A value can be left out:

  {"collection": "tasks", "where": [{"field": "team", "op": "=="}], "orderBy": [{"field": "due"}]}

It ends with status 3 if a query isn't served.
Flags: -indexes FILE -json`

var errNotServed = errors.New("not every query is served")

// servedQuery is what check says of a query.
type servedQuery struct {
	Query  json.RawMessage `json:"query"`
	Served bool            `json:"served"`
	Why    string          `json:"why,omitempty"`
}

func indexesCmd(args []string, stdin io.Reader, stdout io.Writer) error {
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
	f, err := os.Open(*file)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	conf, err := query.ParseIndexConfig(f)
	if err != nil {
		return fmt.Errorf("%s: %w", *file, err)
	}
	for _, w := range conf.Warnings {
		fmt.Fprintf(os.Stderr, "%s: ignored: %s\n", *file, w)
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
