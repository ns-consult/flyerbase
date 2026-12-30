package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/pgconnect"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/subject"
)

const projectionUsage = `usage: flyerbase projection [flags] <command>

  status                         list generations, which is live, and how far each has applied
  rebuild [-no-switch]           build a new generation from the log, compare it with the
                                 live one, and switch reads to it if they match; with
                                 -force without comparing, after a restored commit log
  compare <a> <b>                compare two generations at the same log sequence
  switch <gen> [-force]          make a generation live (compares first unless -force)
  drop <gen>                     stop and delete a generation that is not live
  replay -from-seq N | -from-time T
                                 build a scratch generation from part of the log, for debugging

  copy -at T                     build a copy of the database as it was at a time, such as
                                 2026-12-30T09:00:00Z, beside the live one, which stays as it is
                                 (docs/projections.md#a-copy-of-an-earlier-time)
  diff <copy> [PATH...]          list the documents that are different now: changed, gone or new.
                                 PATH is a collection (posts) or a document (posts/p1), and with
                                 -below everything under it too
  copy-back <copy> PATH...       write these documents as they are in the copy through the Data
                                 API, as whoever has the token. One that changes meanwhile stays

The flyerbase-data service materializes every active generation; the first six
commands only change the generations table and wait. copy builds its own. Flags:
  -nats URL -pg URL -project P -env E -database D -timeout 10m -json
  -shards N, the database's commit log shards; not for status, compare and replay
Flags of copy:
  -at-seq N      instead of -at: the last event, on a database with one shard
  -from-archive  read the older events from the log archive, needed if the log is
                 compacted (-s3-endpoint, -s3-bucket, -s3-region, -archive-prefix
                 as for flyerbase log restore)
  -erased-ok     the environment has no archive: what the log lacks was erased
Flags of copy-back:
  -url URL       the Data API, default $FLYERBASE_DATA_URL
  -token-file F  your token, default $FLYERBASE_TOKEN
  -delete-new    also delete what is new since the copy
  -dry-run       only say what would be written`

type projectionCLI struct {
	store  *projection.Store
	log    *commitlog.Log
	shards int
	js     jetstream.JetStream
	scope  subject.Scope
	wait   time.Duration
	asJSON bool
	out    io.Writer
}

func projectionCmd(args []string) error { return projectionTo(args, os.Stdout) }

// projectionTo is projectionCmd with what copies print going to out.
func projectionTo(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("projection", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, projectionUsage) }
	natsURL := fs.String("nats", envOr("FLYERBASE_NATS_URL", nats.DefaultURL), "NATS URL")
	pgURL := fs.String("pg", os.Getenv("FLYERBASE_PG_URL"), "Postgres URL of the projection")
	project := fs.String("project", "demo", "project")
	env := fs.String("env", "dev", "environment")
	db := fs.String("database", "default", "database")
	timeout := fs.Duration("timeout", 10*time.Minute, "how long to wait for a generation to catch up")
	asJSON := fs.Bool("json", false, "print JSON")
	noSwitch := fs.Bool("no-switch", false, "rebuild: build and compare, but leave the live generation")
	force := fs.Bool("force", false, "switch, rebuild: skip the comparison")
	shards := fs.Int("shards", 1, "commit log shards of the database")
	fromSeq := fs.Uint64("from-seq", 0, "replay: first log sequence")
	fromTime := fs.String("from-time", "", "replay: first event time, RFC 3339")
	at := fs.String("at", "", "copy: the time, RFC 3339")
	atSeq := fs.Uint64("at-seq", 0, "copy: the last event")
	erasedOK := fs.Bool("erased-ok", false, "copy: events that the log lacks were erased")
	fromArchive := fs.Bool("from-archive", false, "copy: read the older events from the log archive")
	s3Endpoint := fs.String("s3-endpoint", "http://seaweedfs-s3:8333", "S3-compatible endpoint of the log archive")
	s3Bucket := fs.String("s3-bucket", "", "archive bucket (default fb-{project}-{env}-log)")
	s3Region := fs.String("s3-region", "us-east-1", "S3 region")
	archivePrefix := fs.String("archive-prefix", "log", "key prefix of the archive in the bucket")
	below := fs.Bool("below", false, "diff, copy-back: everything under the paths too")
	dataURL := fs.String("url", os.Getenv("FLYERBASE_DATA_URL"), "copy-back: the Data API")
	tokenFile := fs.String("token-file", "", "copy-back: a file with your token")
	deleteNew := fs.Bool("delete-new", false, "copy-back: delete what is new since the copy")
	dryRun := fs.Bool("dry-run", false, "copy-back: only say what would be written")
	// Flags may come before or after the command and its arguments.
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if len(pos) == 0 {
		fs.Usage()
		return errors.New("missing command")
	}
	cmd, rest := pos[0], pos[1:]

	ctx := context.Background()
	pool, err := pgconnect.New(ctx, *pgURL)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer pool.Close()
	nc, err := natsconn.Connect(*natsURL)
	if err != nil {
		return fmt.Errorf("nats: %w", err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	scope := subject.Scope{Project: *project, Env: *env, Database: *db}
	c := &projectionCLI{store: &projection.Store{Pool: pool}, log: &commitlog.Log{JS: js, Scope: scope}, shards: *shards,
		js: js, scope: scope, wait: *timeout, asJSON: *asJSON, out: out}
	if err := c.store.Migrate(ctx); err != nil {
		return err
	}

	gen := func(i int) (int, error) {
		if len(rest) <= i {
			return 0, errors.New("missing generation number")
		}
		return strconv.Atoi(rest[i])
	}
	if *shards > 1 && !slices.Contains([]string{"drop", "copy", "diff", "copy-back"}, cmd) && (!*force || (cmd != "rebuild" && cmd != "switch")) {
		return fmt.Errorf("%s doesn't work with -shards; rebuild -force, switch -force, drop, copy, diff and copy-back do", cmd)
	}
	switch cmd {
	case "status":
		return c.status(ctx)
	case "rebuild":
		return c.rebuild(ctx, !*noSwitch, *force)
	case "compare":
		a, err := gen(0)
		if err != nil {
			return err
		}
		b, err := gen(1)
		if err != nil {
			return err
		}
		cmp, err := c.store.CompareWhenAligned(ctx, a, b, c.wait)
		if err != nil {
			return err
		}
		c.printComparison(cmp)
		if !cmp.Equal() {
			return errors.New("generations differ")
		}
		return nil
	case "switch":
		g, err := gen(0)
		if err != nil {
			return err
		}
		return c.switchTo(ctx, g, *force)
	case "drop":
		g, err := gen(0)
		if err != nil {
			return err
		}
		return c.drop(ctx, g)
	case "copy":
		f := copyFlags{at: *at, atSeq: *atSeq, erasedOK: *erasedOK, prefix: *archivePrefix}
		if *fromArchive {
			bucket := *s3Bucket
			if bucket == "" {
				bucket = fmt.Sprintf("fb-%s-%s-log", *project, *env)
			}
			f.archive = storage.NewS3(storage.S3Config{Endpoint: *s3Endpoint, Region: *s3Region, Bucket: bucket,
				AccessKey: os.Getenv("S3_ACCESS_KEY_ID"), SecretKey: os.Getenv("S3_SECRET_ACCESS_KEY")})
		}
		// Ctrl-C drops what there is of the copy.
		sctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		return c.copy(sctx, f)
	case "diff", "copy-back":
		g, err := gen(0)
		if err != nil {
			return err
		}
		sel, err := selections(rest[1:], *below)
		if err != nil {
			return err
		}
		if cmd == "diff" {
			return c.diff(ctx, g, sel)
		}
		if len(sel) == 0 {
			return errors.New("copy-back needs the collections or documents to copy back")
		}
		b := copyBack{gen: g, sel: sel, deleteNew: *deleteNew, dryRun: *dryRun}
		if !*dryRun {
			if b.data, err = newCopyBackClient(*dataURL, *tokenFile); err != nil {
				return err
			}
		}
		return c.back(ctx, b)
	case "replay":
		var start *time.Time
		if *fromTime != "" {
			t, err := time.Parse(time.RFC3339, *fromTime)
			if err != nil {
				return err
			}
			start = &t
		}
		if *fromSeq == 0 && start == nil {
			return errors.New("replay needs -from-seq or -from-time")
		}
		g, err := c.store.NewGeneration(ctx, projection.StateScratch, *fromSeq, start)
		if err != nil {
			return err
		}
		fmt.Printf("scratch generation %d (table %s) is replaying; query it directly, and drop it when done\n", g, projection.Table(g))
		return nil
	}
	fs.Usage()
	return fmt.Errorf("unknown command %q", cmd)
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func (c *projectionCLI) status(ctx context.Context) error {
	gens, err := c.store.Generations(ctx)
	if err != nil {
		return err
	}
	head, err := c.log.Head(ctx)
	if err != nil {
		return err
	}
	if c.asJSON {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"head": head, "generations": gens})
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintf(tw, "GEN\tLIVE\tSTATE\tAPPLIED\tLAG\tCREATED\n")
	for _, g := range gens {
		live := ""
		if g.Live {
			live = "*"
		}
		lag := strconv.FormatUint(head-min(head, g.Applied), 10)
		if g.State == projection.StateCopy {
			lag = "-" // it doesn't follow the log
		}
		_, _ = fmt.Fprintf(tw, "%d\t%s\t%s\t%d\t%s\t%s\n", g.Gen, live, asOf(g), g.Applied, lag, g.Created.Format(time.RFC3339))
	}
	_, _ = fmt.Fprintf(tw, "\nlog head: %d\n", head)
	return tw.Flush()
}

// caughtUp waits until gen has applied everything the log held when called.
func (c *projectionCLI) caughtUp(ctx context.Context, gen int) error {
	deadline := time.Now().Add(c.wait)
	if c.shards <= 1 {
		return c.logCaughtUp(ctx, gen, c.log, deadline, func() (uint64, error) { return c.store.Applied(ctx, gen) })
	}
	logs, err := commitlog.NewSharded(c.js, c.scope, c.shards, 0, 0)
	if err != nil {
		return err
	}
	for k, l := range logs.Logs {
		if err := c.logCaughtUp(ctx, gen, l, deadline, func() (uint64, error) { return c.store.ShardApplied(ctx, gen, k) }); err != nil {
			return fmt.Errorf("shard %d: %w", k, err)
		}
	}
	return nil
}

func (c *projectionCLI) logCaughtUp(ctx context.Context, gen int, l *commitlog.Log, deadline time.Time, appliedTo func() (uint64, error)) error {
	head, err := l.Head(ctx)
	if err != nil {
		return err
	}
	for {
		applied, err := appliedTo()
		if err != nil {
			return err
		}
		if applied >= head {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("generation %d at %d of %d after %s; is flyerbase-data running with -materialize?", gen, applied, head, c.wait)
		}
		fmt.Fprintf(os.Stderr, "generation %d: %d of %d\n", gen, applied, head)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (c *projectionCLI) rebuild(ctx context.Context, doSwitch, force bool) error {
	live, err := c.store.Live(ctx)
	if err != nil {
		return err
	}
	g, err := c.store.NewGeneration(ctx, projection.StateActive, 0, nil)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "building generation %d from the log (live is %d)\n", g, live)
	if err := c.caughtUp(ctx, g); err != nil {
		return err
	}
	if !doSwitch {
		cmp, err := c.store.CompareWhenAligned(ctx, live, g, c.wait)
		if err != nil {
			return err
		}
		c.printComparison(cmp)
		return nil
	}
	return c.switchTo(ctx, g, force)
}

func (c *projectionCLI) switchTo(ctx context.Context, g int, force bool) error {
	live, err := c.store.Live(ctx)
	if err != nil {
		return err
	}
	if live == g {
		fmt.Printf("generation %d is already live\n", g)
		return nil
	}
	gens, err := c.store.Generations(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(gens, func(x projection.Generation) bool { return x.Gen == g })
	if i < 0 || gens[i].State != projection.StateActive {
		return fmt.Errorf("generation %d is not an active generation", g)
	}
	if !force {
		cmp, err := c.store.CompareWhenAligned(ctx, live, g, c.wait)
		if err != nil {
			return err
		}
		c.printComparison(cmp)
		if !cmp.Equal() {
			return fmt.Errorf("generation %d differs from live generation %d; not switching (use -force to switch anyway)", g, live)
		}
		wctx, cancel := context.WithTimeout(ctx, c.wait)
		defer cancel()
		if err := c.store.WaitForIndexes(wctx, g, nil, nil); err != nil {
			return fmt.Errorf("generation %d: %w; not switching (use -force to switch anyway)", g, err)
		}
	}
	if err := c.store.Switch(ctx, g); err != nil {
		return err
	}
	fmt.Printf("generation %d is live; generation %d keeps materializing for rollback (flyerbase projection switch %d), drop it when done\n", g, live, live)
	return nil
}

func (c *projectionCLI) drop(ctx context.Context, g int) error {
	if err := c.store.MarkDropping(ctx, g); err != nil {
		return err
	}
	deadline := time.Now().Add(min(c.wait, time.Minute))
	for time.Now().Before(deadline) {
		gens, err := c.store.Generations(ctx)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(gens, func(x projection.Generation) bool { return x.Gen == g }) {
			fmt.Printf("generation %d dropped\n", g)
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	fmt.Printf("generation %d is marked for dropping; flyerbase-data removes it on its next pass\n", g)
	return nil
}

func (c *projectionCLI) printComparison(cmp projection.Comparison) {
	if c.asJSON {
		_ = json.NewEncoder(os.Stdout).Encode(cmp)
		return
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintf(tw, "COLLECTION\tGEN %d\tGEN %d\tMATCH\n", cmp.A, cmp.B)
	for _, coll := range slices.Sorted(func(yield func(string) bool) {
		for k := range cmp.Collections {
			if !yield(k) {
				return
			}
		}
	}) {
		p := cmp.Collections[coll]
		_, _ = fmt.Fprintf(tw, "%s\t%d\t%d\t%v\n", coll, p[0].Count, p[1].Count, p[0] == p[1])
	}
	_, _ = fmt.Fprintf(tw, "\ncompared at log sequence %d: %d collections differ\n", cmp.At, len(cmp.Mismatched))
	_ = tw.Flush()
}
