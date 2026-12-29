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
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/statebackup"
	"github.com/ns-consult/flyerbase/internal/storage"
)

const stateUsage = `usage: flyerbase state list|restore|backup [flags] [stream ...]

The streams of an environment that aren't a commit log: accounts with their
roles, flags, hosting releases, schedules, tasks, the push registry and the
erasure ledger. The archiver copies them to object storage (archive.state).

  list      the newest copy of each stream
  restore   write the newest copies back, after every NATS volume was lost.
            Stop every service of the environment first, and follow "All NATS
            volumes lost" in docs/operations.md. Cut short, run it again
  backup    copy what has changed now, such as before an upgrade of NATS

Without a stream's name, all of them.

Flags:
  -project, -env      the environment (default demo, dev)
  -at TIME            list, restore: the newest copies from before this time
                      (2026-12-29T18:00:00Z)
  -replicas N         restore: copies of each stream in NATS (default as before)
  -replace            restore: delete a stream that already holds events, and them
  -json               list: print JSON
  -nats URL           default $FLYERBASE_NATS_URL
  -s3-endpoint, -s3-bucket (default fb-{project}-{env}-log), -s3-region,
  -state-prefix       the copies, as for flyerbase-data; credentials from
                      S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY`

func stateCmd(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("state", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, stateUsage) }
	natsURL := fs.String("nats", envOr("FLYERBASE_NATS_URL", nats.DefaultURL), "NATS URL")
	project := fs.String("project", "demo", "project")
	env := fs.String("env", "dev", "environment")
	at := fs.String("at", "", "the newest copies from before this time")
	replicas := fs.Int("replicas", 0, "copies of each stream in NATS")
	replace := fs.Bool("replace", false, "delete a stream that holds events")
	asJSON := fs.Bool("json", false, "print JSON")
	s3Endpoint := fs.String("s3-endpoint", "http://seaweedfs-s3:8333", "S3-compatible endpoint")
	s3Bucket := fs.String("s3-bucket", "", "bucket (default fb-{project}-{env}-log)")
	s3Region := fs.String("s3-region", "us-east-1", "S3 region")
	prefix := fs.String("state-prefix", statebackup.DefaultPrefix, "key prefix of the copies in the bucket")
	if len(args) == 0 || !slices.Contains([]string{"list", "restore", "backup"}, args[0]) {
		fs.Usage()
		if len(args) > 0 && (args[0] == "-h" || args[0] == "-help" || args[0] == "--help") {
			return nil
		}
		return errors.New("the command is list, restore or backup")
	}
	cmd := args[0]
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	var before time.Time
	if *at != "" {
		var err error
		if before, err = time.Parse(time.RFC3339, *at); err != nil {
			return fmt.Errorf("-at: %w", err)
		}
	}
	if cmd == "backup" && (fs.NArg() > 0 || *at != "") {
		return errors.New("backup copies every stream, as it is now")
	}
	if *replicas < 0 {
		return errors.New("-replicas must be 1 or more")
	}
	bucket := *s3Bucket
	if bucket == "" {
		bucket = fmt.Sprintf("fb-%s-%s-log", *project, *env)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	e := statebackup.Env{Project: *project, Env: *env, Prefix: *prefix, Store: storage.NewS3(storage.S3Config{
		Endpoint: *s3Endpoint, Region: *s3Region, Bucket: bucket,
		AccessKey: os.Getenv("S3_ACCESS_KEY_ID"), SecretKey: os.Getenv("S3_SECRET_ACCESS_KEY")})}
	if cmd != "list" { // which reads the bucket only
		nc, err := natsconn.Connect(*natsURL)
		if err != nil {
			return fmt.Errorf("nats: %w", err)
		}
		defer nc.Close()
		if e.JS, err = jetstream.New(nc); err != nil {
			return err
		}
	}
	if cmd == "backup" {
		n, err := (&statebackup.Worker{Env: e}).Once(ctx)
		_, _ = fmt.Fprintf(stdout, "copied %d streams that had changed\n", n)
		return err
	}

	copies, err := e.Latest(ctx, before)
	if err != nil {
		return err
	}
	for _, name := range fs.Args() {
		if !slices.ContainsFunc(copies, func(m *statebackup.Manifest) bool { return m.Stream == name }) {
			return fmt.Errorf("there is no copy of %s", name)
		}
	}
	if fs.NArg() > 0 {
		copies = slices.DeleteFunc(copies, func(m *statebackup.Manifest) bool { return !slices.Contains(fs.Args(), m.Stream) })
	}
	if len(copies) == 0 {
		return fmt.Errorf("no copies under %s/ in bucket %s", *prefix, bucket)
	}
	if cmd == "list" && *asJSON {
		return json.NewEncoder(stdout).Encode(copies)
	}
	var errs []error
	for _, m := range copies {
		if cmd == "restore" {
			if err := e.Restore(ctx, m, statebackup.RestoreOptions{Replicas: *replicas, Replace: *replace}); err != nil {
				if errors.Is(err, statebackup.ErrNotEmpty) {
					err = fmt.Errorf("%w; -replace deletes them", err)
				}
				errs = append(errs, err)
				continue
			}
		}
		_, _ = fmt.Fprintf(stdout, "%s: %d events, as of %s\n", m.Stream, m.Seen.Messages, m.Time.Format(time.RFC3339))
	}
	return errors.Join(errs...)
}
