package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ns-consult/flyerbase/internal/archive"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/projection"
)

// copyFlags are the flags of copy.
type copyFlags struct {
	at       string
	atSeq    uint64
	erasedOK bool
	archive  archive.Store // nil without -from-archive
	prefix   string
}

func (c *projectionCLI) copy(ctx context.Context, f copyFlags) error {
	cp := projection.Copy{JS: c.js, Scope: c.scope, Store: c.store, Shards: c.shards, AtSeq: f.atSeq,
		Archive: f.archive, ArchivePrefix: f.prefix, ErasedOK: f.erasedOK}
	if (f.at == "") == (f.atSeq == 0) {
		return errors.New("copy needs -at or -at-seq")
	}
	if f.at != "" {
		t, err := time.Parse(time.RFC3339, f.at)
		if err != nil {
			return fmt.Errorf("-at: %w", err)
		}
		cp.At = t
	}
	start := time.Now()
	done, err := cp.Run(ctx)
	if errors.Is(err, projection.ErrEventsMissing) && f.archive == nil {
		return fmt.Errorf("%w. Add -from-archive. If the environment has no archive, the missing events are those of erased documents: add -erased-ok", err)
	}
	if err != nil {
		return err
	}
	if c.asJSON {
		return json.NewEncoder(c.out).Encode(done)
	}
	w := &strings.Builder{}
	events := 0
	for _, cut := range done.Cuts {
		events += cut.Events
	}
	fmt.Fprintf(w, "generation %d is the copy: %d documents out of %d events, in %s\n", done.Gen, done.Documents, events, time.Since(start).Round(time.Millisecond))
	for _, cut := range done.Cuts {
		at := ""
		if c.shards > 1 {
			at = fmt.Sprintf("shard %d: ", cut.Shard)
		}
		last, next := "no event", "nothing after it"
		if cut.LastTime != nil {
			last = fmt.Sprintf("the last event in it is %d, of %s", cut.Last, cut.LastTime.UTC().Format(time.RFC3339Nano))
		}
		if cut.NextTime != nil {
			next = fmt.Sprintf("the next one is %d, of %s", cut.Next, cut.NextTime.UTC().Format(time.RFC3339Nano))
		}
		fmt.Fprintf(w, "  %s%s; %s\n", at, last, next)
	}
	fmt.Fprintf(w, "See what is different now with flyerbase projection diff %d, or query the table %s. Drop it when done.\n", done.Gen, done.Table)
	_, err = io.WriteString(c.out, w.String())
	return err
}

// selections reads collections and documents from the command line.
func selections(paths []string, below bool) ([]projection.Selection, error) {
	var out []projection.Selection
	for _, p := range paths {
		p = strings.Trim(p, "/")
		if p == "" || strings.Contains(p, "//") {
			return nil, fmt.Errorf("%q is neither a collection, such as posts, nor a document, such as posts/p1", p)
		}
		out = append(out, projection.Selection{Path: p, Below: below})
	}
	return out, nil
}

// diffPage is how many differences are read at once. No snapshot of the
// database is held between them.
const diffPage = 500

func (c *projectionCLI) differences(ctx context.Context, gen int, sel []projection.Selection, each func(projection.Difference) error) error {
	for after := ""; ; {
		ds, err := c.store.Diff(ctx, gen, sel, after, diffPage)
		if err != nil {
			return err
		}
		for _, d := range ds {
			if err := each(d); err != nil {
				return err
			}
			after = d.Path
		}
		if len(ds) < diffPage {
			return nil
		}
	}
}

func (c *projectionCLI) diff(ctx context.Context, gen int, sel []projection.Selection) error {
	n := map[string]int{}
	err := c.differences(ctx, gen, sel, func(d projection.Difference) error {
		n[d.Change]++
		if c.asJSON {
			return json.NewEncoder(c.out).Encode(struct {
				Path   string          `json:"path"`
				Change string          `json:"change"`
				Data   json.RawMessage `json:"data,omitempty"`
				Types  json.RawMessage `json:"types,omitempty"`
			}{d.Path, d.Change, d.Data, d.Types})
		}
		_, err := fmt.Fprintf(c.out, "%-8s %s\n", d.Change, onOneLine(d.Path))
		return err
	})
	if err != nil || c.asJSON {
		return err
	}
	_, err = fmt.Fprintf(c.out, "%d changed, %d gone, %d new since the copy\n",
		n[projection.DiffChanged], n[projection.DiffGone], n[projection.DiffNew])
	return err
}

// copyBack is what copy-back was asked for.
type copyBack struct {
	gen       int
	sel       []projection.Selection
	deleteNew bool
	dryRun    bool
	data      dataClient
}

// errNotCopied means that some documents weren't copied back.
var errNotCopied = errors.New("some documents are not as they are in the copy: run it again, or look at them")

// back writes documents of a copy through the Data API, as whoever has the
// token. Each write asks for the version that the difference was found with,
// so what somebody writes meanwhile stays.
func (c *projectionCLI) back(ctx context.Context, b copyBack) error {
	type result struct{ written, deleted, left, failed int }
	var (
		mu  sync.Mutex
		n   result
		out error
	)
	say := func(format string, args ...any) {
		if _, err := fmt.Fprintf(c.out, format, args...); err != nil && out == nil {
			out = err
		}
	}
	work := make(chan projection.Difference)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for d := range work {
				err := b.data.putBack(ctx, d, c.version(d))
				mu.Lock()
				var refused *dataRefused
				switch {
				case err == nil && d.Change == projection.DiffNew:
					n.deleted++
				case err == nil:
					n.written++
				case errors.As(err, &refused) && refused.status == http.StatusConflict:
					n.left++
					say("left     %s: it has changed meanwhile\n", onOneLine(d.Path))
				default:
					n.failed++
					say("failed   %s: %v\n", onOneLine(d.Path), withoutToken(err, b.data.token))
				}
				mu.Unlock()
			}
		})
	}
	stay := 0
	err := c.differences(ctx, b.gen, b.sel, func(d projection.Difference) error {
		if d.Change == projection.DiffNew && !b.deleteNew {
			stay++
			return nil
		}
		if b.dryRun {
			what := "write"
			if d.Change == projection.DiffNew {
				what = "delete"
				n.deleted++
			} else {
				n.written++
			}
			say("%-8s %s\n", what, onOneLine(d.Path))
			return out
		}
		select {
		case work <- d:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	close(work)
	wg.Wait()
	if b.dryRun {
		say("%d would be written, %d deleted. Nothing has changed.\n", n.written, n.deleted)
	} else {
		say("%d written, %d deleted, %d left since they have changed meanwhile, %d failed\n", n.written, n.deleted, n.left, n.failed)
	}
	if stay > 0 {
		say("%d are new since the copy and stay; -delete-new deletes them\n", stay)
	}
	if err = errors.Join(err, out); err == nil && n.left+n.failed > 0 {
		err = errNotCopied
	}
	return err
}

// version is the live version of a document that is different, as the API has it.
func (c *projectionCLI) version(d projection.Difference) string {
	v := commitlog.Version{Seq: d.LiveSeq}
	if c.shards > 1 {
		if sh, err := c.scope.ShardFor(d.Path, c.shards); err == nil {
			v.Shard = sh.K
		}
	}
	return strconv.FormatUint(v.Encode(c.shards), 10)
}

// putBack writes one document as it is in the copy, or deletes it if it isn't there.
func (c dataClient) putBack(ctx context.Context, d projection.Difference, version string) error {
	w := map[string]any{"op": "set", "path": d.Path, "data": d.Data, "ifVersion": json.RawMessage(version)}
	if d.Types != nil {
		w["types"] = d.Types
	}
	if d.Change == projection.DiffNew {
		w = map[string]any{"op": "delete", "path": d.Path, "ifVersion": json.RawMessage(version)}
	}
	body, err := json.Marshal(map[string]any{"writes": []any{w}})
	if err != nil {
		return err
	}
	b, err := c.ask(ctx, dataAsk{method: http.MethodPost, path: []string{"v1", "batch"}, body: body})
	if err != nil {
		return err
	}
	if _, ok := dataAnswer(b, true); !ok {
		return fmt.Errorf("the answer from %s isn't one to a change", c.base.Redacted())
	}
	return nil
}

// newCopyBackClient is the Data API's client, with the operator's own token.
func newCopyBackClient(addr, tokenFile string) (dataClient, error) {
	if addr == "" {
		return dataClient{}, errors.New("copy-back needs -url or $FLYERBASE_DATA_URL, the address of the Data API")
	}
	base, err := apiAddress("Data API", addr)
	if err != nil {
		return dataClient{}, err
	}
	var file *string
	if tokenFile != "" {
		file = &tokenFile
	}
	token, err := apiToken(file)
	if err != nil {
		return dataClient{}, err
	}
	return dataClient{base: base, token: token, http: &http.Client{Timeout: time.Minute}}, nil
}

// asOf says of which time a copy is.
func asOf(g projection.Generation) string {
	switch {
	case g.State == projection.StateCopy && g.AsOf != nil:
		return "copy of " + g.AsOf.UTC().Format(time.RFC3339)
	case g.State == projection.StateCopy:
		return fmt.Sprintf("copy at %d", g.Applied)
	}
	return g.State
}
