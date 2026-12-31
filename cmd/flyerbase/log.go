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
	"strings"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/archive"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/subject"
)

const logUsage = `usage: flyerbase log restore [flags]

Writes a database's commit log back from its archive after every NATS volume
was lost, each event at the sequence it had, so documents keep their
versions. Stop every service of the environment first, and follow "All NATS
volumes lost" in docs/operations.md. Cut short, it goes on where it stopped
when run again.

Flags:
  -project, -env, -database   the database (default demo, dev, default)
  -shards N           its commit log shards (ADR-0013), as data.shards
  -replicas 3         copies of the stream, as nats.replicas
  -keep 168h          full history for this long, as archive.compaction.keep;
                      of older events each document's latest. 0 writes all
  -margin 1000000     sequences to leave unused after the last known event, so
                      versions of lost writes don't come back; more than a
                      shard takes in archive.maxAge
  -dry-run            read the archive and say what would be written
  -replace            delete a stream that already holds events, and them
  -allow-gaps         restore what there is if the archive lacks events
  -json               print the result as JSON
  -nats URL           default $FLYERBASE_NATS_URL
  -s3-endpoint, -s3-bucket (default fb-{project}-{env}-log), -s3-region,
  -archive-prefix     the archive, as for flyerbase-data; credentials from
                      S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY`

func logCmd(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("log", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, logUsage) }
	natsURL := fs.String("nats", envOr("FLYERBASE_NATS_URL", nats.DefaultURL), "NATS URL")
	project := fs.String("project", "demo", "project")
	env := fs.String("env", "dev", "environment")
	db := fs.String("database", "default", "database")
	shards := fs.Int("shards", 1, "commit log shards")
	replicas := fs.Int("replicas", 3, "copies of the stream")
	keep := fs.Duration("keep", 7*24*time.Hour, "full history for this long")
	margin := fs.Uint64("margin", archive.DefaultMargin, "sequences to leave unused")
	dryRun := fs.Bool("dry-run", false, "change nothing")
	replace := fs.Bool("replace", false, "delete a stream that holds events")
	allowGaps := fs.Bool("allow-gaps", false, "restore from an archive that lacks events")
	asJSON := fs.Bool("json", false, "print JSON")
	s3Endpoint := fs.String("s3-endpoint", "http://seaweedfs-s3:8333", "S3-compatible endpoint of the log archive")
	s3Bucket := fs.String("s3-bucket", "", "archive bucket (default fb-{project}-{env}-log)")
	s3Region := fs.String("s3-region", "us-east-1", "S3 region")
	archivePrefix := fs.String("archive-prefix", "log", "key prefix of the archive in the bucket")
	if len(args) == 0 || args[0] != "restore" {
		fs.Usage()
		if len(args) > 0 && (args[0] == "-h" || args[0] == "-help" || args[0] == "--help") {
			return nil
		}
		return errors.New("the command is restore")
	}
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if *shards < 1 {
		return errors.New("-shards must be 1 or more")
	}
	if *margin == 0 {
		return errors.New("-margin must be 1 or more")
	}
	bucket := *s3Bucket
	if bucket == "" {
		bucket = fmt.Sprintf("fb-%s-%s-log", *project, *env)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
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
	st := storage.NewS3(storage.S3Config{Endpoint: *s3Endpoint, Region: *s3Region, Bucket: bucket,
		AccessKey: os.Getenv("S3_ACCESS_KEY_ID"), SecretKey: os.Getenv("S3_SECRET_ACCESS_KEY")})
	for k := range *shards {
		r := archive.Restore{JS: js, Scope: scope, Shard: subject.Shard{Scope: scope, K: k, N: *shards}, Store: st, Prefix: *archivePrefix,
			Replicas: *replicas, Keep: *keep, Margin: *margin, Replace: *replace, AllowGaps: *allowGaps}
		run := r.Run
		if *dryRun {
			run = r.Plan
		}
		res, err := run(ctx)
		if errors.Is(err, archive.ErrNotEmpty) {
			return fmt.Errorf("%w; -replace deletes them", err)
		}
		if err != nil {
			return err
		}
		if *asJSON {
			if err := json.NewEncoder(stdout).Encode(res); err != nil {
				return err
			}
			continue
		}
		printRestored(stdout, res, *dryRun)
	}
	return nil
}

func printRestored(w io.Writer, r archive.Restored, dry bool) {
	did := "wrote"
	if dry {
		did = "would write"
	}
	_, _ = fmt.Fprintf(w, "%s: %s %d of %d archived events, up to %d; new events start at %d\n", r.Stream, did, r.Events, r.Archived, r.LastArchived, r.Next)
	if !r.AsOf.IsZero() {
		_, _ = fmt.Fprintf(w, "  the documents are as of %s\n", r.AsOf.Format(time.RFC3339))
	}
	if r.LastKnown > r.LastArchived {
		_, _ = fmt.Fprintf(w, "  lost: the log was last seen at %d, so events %d to %d, and any after, never reached the archive\n",
			r.LastKnown, r.LastArchived+1, r.LastKnown)
	}
	for _, g := range r.Gaps {
		_, _ = fmt.Fprintf(w, "  lost: the archive lacks events %d to %d\n", g[0], g[1])
	}
	switch {
	case r.NoPositions:
		_, _ = fmt.Fprintln(w, "  the archive doesn't say where function triggers stood: they start with new events")
	case len(r.Consumers) > 0:
		_, _ = fmt.Fprintf(w, "  triggers go on where they stood: %s\n", strings.Join(r.Consumers, ", "))
	}
}
