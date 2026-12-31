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
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/storage"
)

const storageCheckUsage = `usage: flyerbase storage check [flags] [bucket] [prefix]

Compares the files in the store with the last event about each of them, and
prints those that don't match. After a loss, the files and what is recorded of
them come back from copies of different moments (docs/operations.md, "A whole
region lost"). It changes nothing. Without a bucket it looks at all that have
events.

  missing       recorded, but not in the store
  older         the store has the content from before the last recorded upload
  returned      deleted, but in the store: delete it again
  newer         uploaded after the last event about it, which is lost
  unrecorded    no event names it: its event is lost, or it was registered
                with -no-event
  unregistered  copied into the store without its mark: flyerbase storage import
                registers it

It fails if a file is missing, older or returned.

Flags:
  -project, -env   the environment (default demo, dev)
  -json            one JSON line per file, then the counts
  -nats URL        default $FLYERBASE_NATS_URL
  -s3-endpoint, -s3-bucket (default fb-{project}-{env}), -s3-region
                   the store, as for flyerbase-storage; credentials from
                   S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY`

// storageCheck runs flyerbase storage check. blobs and js replace the S3 store
// and NATS in tests.
func storageCheck(args []string, stdout io.Writer, blobs storage.Blobs, js jetstream.JetStream) error {
	fs := flag.NewFlagSet("storage check", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, storageCheckUsage) }
	natsURL := fs.String("nats", envOr("FLYERBASE_NATS_URL", nats.DefaultURL), "NATS URL")
	project := fs.String("project", "demo", "project")
	env := fs.String("env", "dev", "environment")
	s3Endpoint := fs.String("s3-endpoint", envOr("FLYERBASE_S3_ENDPOINT", "http://localhost:8333"), "S3-compatible endpoint")
	s3Bucket := fs.String("s3-bucket", "", "physical bucket (default fb-{project}-{env})")
	s3Region := fs.String("s3-region", "us-east-1", "S3 region")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 2 {
		fs.Usage()
		return errStorageUsage
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if js == nil {
		nc, err := natsconn.Connect(*natsURL)
		if err != nil {
			return fmt.Errorf("nats: %w", err)
		}
		defer nc.Close()
		if js, err = jetstream.New(nc); err != nil {
			return err
		}
	}
	if blobs == nil {
		key, secret := os.Getenv("S3_ACCESS_KEY_ID"), os.Getenv("S3_SECRET_ACCESS_KEY")
		if key == "" || secret == "" {
			return errors.New("S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY must be set")
		}
		if *s3Bucket == "" {
			*s3Bucket = fmt.Sprintf("fb-%s-%s", *project, *env)
		}
		blobs = storage.NewS3(storage.S3Config{Endpoint: *s3Endpoint, Region: *s3Region, Bucket: *s3Bucket, AccessKey: key, SecretKey: secret})
	}
	api := &storage.API{Blobs: blobs, JS: js, Project: *project, Env: *env}
	enc := json.NewEncoder(stdout)
	rep, err := api.Check(ctx, storage.CheckOptions{Bucket: fs.Arg(0), Prefix: fs.Arg(1), OnFile: func(f storage.CheckedFile) {
		if *asJSON {
			_ = enc.Encode(f)
			return
		}
		_, _ = fmt.Fprintf(stdout, "%-13s %s/%s", f.Outcome, f.Bucket, f.Name)
		if f.Recorded != nil {
			_, _ = fmt.Fprintf(stdout, ", recorded %s", f.Recorded.Format(time.RFC3339))
		}
		if f.Written != nil && !f.Written.IsZero() {
			_, _ = fmt.Fprintf(stdout, ", in the store since %s", f.Written.Format(time.RFC3339))
		}
		_, _ = fmt.Fprintln(stdout)
	}})
	if err != nil {
		return err
	}
	if *asJSON {
		_ = enc.Encode(rep)
	} else {
		_, _ = fmt.Fprintf(stdout, "%d files are as recorded; missing %d, older %d, returned %d, newer %d, unrecorded %d, unregistered %d\n",
			rep.Same, rep.Missing, rep.Older, rep.Returned, rep.Newer, rep.Unrecorded, rep.Unregistered)
	}
	if n := rep.Lost(); n > 0 {
		return fmt.Errorf("%d files are missing, older than recorded, or back after a delete", n)
	}
	return nil
}
