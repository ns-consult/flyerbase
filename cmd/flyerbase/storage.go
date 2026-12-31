package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/storage"
)

const storageUsage = `usage: flyerbase storage list <bucket> [folder]
       flyerbase storage get <bucket> <name> [file]
       flyerbase storage get <bucket> <folder> [directory] -recursive
       flyerbase storage put <bucket> <name> <file>
       flyerbase storage delete <bucket> <name>
       flyerbase storage [flags] import <bucket> [prefix]
       flyerbase storage check [flags] [bucket] [prefix]

  list    print what is in a folder, or in the bucket: its folders, and its
          files with their size in bytes and their type
  get     save a file on this computer, under its own name or as <file>, or
          with -recursive all files of a folder, in <directory>
  put     upload <file> as <name>, in place of a file that has the name
  delete  delete one file

These ask the Storage API as whoever the token belongs to, so the rules decide
(docs/storage.md#from-a-terminal), as in
  flyerbase storage get uploads flyers/jazz.png

flags of list, get, put and delete:
  -url URL          the Storage API (default $FLYERBASE_STORAGE_URL, else
                    http://localhost:8080)
  -token-file FILE  the file with your token (default: the token in
                    $FLYERBASE_TOKEN; without one you aren't signed in)
  -refresh-token-file FILE   the file with your refresh token instead: the command
                    gets its token with it, list each next one too, and writes a
                    new refresh token to the file
  -auth-url URL     the Auth API that gives them (default $FLYERBASE_AUTH_URL)
  -overwrite        get: save the file also in place of one that is there
  -recursive        get: save everything in a folder, or with / in the bucket.
                    What is here already with the same content is skipped, so
                    run it again to get what is missing
  -new              put: only if no file has the name
  -type TYPE        put: the file's type, such as image/png (default: what the
                    ending of <name> stands for, or else that of <file>)

import registers objects that were copied into the env's store directly (Storage
Transfer Service, rclone) so each one is known as if uploaded, with its
object.v1.finalized event (docs/storage.md#registering-copied-objects).
Objects that are registered already, or were uploaded, are skipped, so a
re-run only picks up what is new. It talks to the store and NATS directly,
as the operator flyerbase-cli; with -rules it also checks writeObject.

check compares the files in the store with what is recorded of them, after a
restore or a move to another store (flyerbase storage check -h). It changes nothing.

flags of import:
  -project P -env E -nats URL -replicas N
  -s3-endpoint URL -s3-bucket B -s3-region R
  -rules URL      check each object against the rules engine (default: no check)
  -paths PATHS    name parts of a file's path for the rules, as flyerbase-storage does
  -no-event       register without events, for buckets whose triggers must not run
  -dry-run        report what would be registered or fail, and change nothing
  -start-after N  resume after the object name N (the last line of a stopped run)
  -json           one JSON line per object, then the report`

// allowAll stands in for the rules when the operator imports: whoever runs
// this holds the store's keys already.
type allowAll struct{}

func (allowAll) Evaluate(context.Context, rules.Request) (rules.Decision, error) {
	return rules.Decision{Allow: true}, nil
}

// storageCmd runs the storage CLI. blobs and js replace the S3 store and
// NATS in tests.
func storageCmd(args []string, stdout io.Writer, blobs storage.Blobs, js jetstream.JetStream) error {
	if len(args) > 0 && args[0] == "check" {
		return storageCheck(args[1:], stdout, blobs, js)
	}
	fs := flag.NewFlagSet("storage", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, storageUsage) }
	natsURL := fs.String("nats", envOr("FLYERBASE_NATS_URL", nats.DefaultURL), "NATS URL")
	project := fs.String("project", "demo", "project")
	env := fs.String("env", "dev", "environment")
	replicas := fs.Int("replicas", 1, "storage stream replicas, if this creates the stream")
	s3Endpoint := fs.String("s3-endpoint", envOr("FLYERBASE_S3_ENDPOINT", "http://localhost:8333"), "S3-compatible endpoint")
	s3Bucket := fs.String("s3-bucket", "", "physical bucket (default fb-{project}-{env})")
	s3Region := fs.String("s3-region", "us-east-1", "S3 region")
	rulesURL := fs.String("rules", "", "rules engine URL; default no check")
	pathList := fs.String("paths", "", "paths that name parts of a file's path for the rules")
	noEvent := fs.Bool("no-event", false, "register without events")
	dryRun := fs.Bool("dry-run", false, "change nothing")
	startAfter := fs.String("start-after", "", "resume after this object name")
	asJSON := fs.Bool("json", false, "print JSON")
	files := storageAsked{}
	fs.StringVar(&files.url, "url", envOr("FLYERBASE_STORAGE_URL", "http://localhost:8080"), "Storage API")
	tokenFile := fs.String("token-file", "", "file with your token")
	refreshFile := fs.String("refresh-token-file", "", "file with your refresh token")
	authURL := fs.String("auth-url", os.Getenv("FLYERBASE_AUTH_URL"), "Auth API")
	typ := fs.String("type", "", "type of the uploaded file")
	fs.BoolVar(&files.overwrite, "overwrite", false, "save in place of a file that is there")
	fs.BoolVar(&files.onlyNew, "new", false, "only if no file has the name")
	fs.BoolVar(&files.recursive, "recursive", false, "save all files of a folder")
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
	var given []string
	fs.Visit(func(f *flag.Flag) { given = append(given, f.Name) })
	if err := storageArgs(pos, given, files.recursive); errors.Is(err, errStorageUsage) {
		fs.Usage()
		return err
	} else if err != nil {
		return err
	}
	if pos[0] != "import" {
		files.pos = pos
		if slices.Contains(given, "token-file") {
			files.tokenFile = tokenFile
		}
		if slices.Contains(given, "refresh-token-file") {
			files.refreshFile = refreshFile
		}
		files.authURL, files.authGiven = *authURL, slices.Contains(given, "auth-url")
		if slices.Contains(given, "type") {
			files.typ = typ
		}
		return storageFiles(files, stdout)
	}
	paths, err := storage.ParsePaths(*pathList)
	if err != nil {
		return fmt.Errorf("-paths: %w", err)
	}
	bucket, prefix := pos[1], ""
	if len(pos) == 3 {
		prefix = pos[2]
	}

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Hour)
	defer cancel()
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
		blobs = storage.NewS3(storage.S3Config{Endpoint: *s3Endpoint, Region: *s3Region, Bucket: *s3Bucket,
			AccessKey: key, SecretKey: secret})
	}
	var az storage.Authorizer = allowAll{}
	if *rulesURL != "" {
		az = &rules.Client{BaseURL: *rulesURL}
	}
	api := &storage.API{Blobs: blobs, Rules: az, JS: js, Project: *project, Env: *env, Paths: paths,
		Source: fmt.Sprintf("//flyerbase/projects/%s/envs/%s/cli", *project, *env)}
	if !*dryRun {
		if err := api.Ensure(ctx, *replicas); err != nil {
			return fmt.Errorf("storage stream: %w", err)
		}
	}
	api.Operator = operatorName()
	p := caller.Principal{AuthType: event.AuthOperator, ID: "flyerbase-cli"}
	enc := json.NewEncoder(stdout)
	rep, err := api.Import(ctx, p, bucket, prefix, storage.ImportOptions{
		NoEvent: *noEvent, DryRun: *dryRun, StartAfter: *startAfter,
		OnObject: func(r storage.ImportResult) {
			switch {
			case *asJSON:
				_ = enc.Encode(r)
			case r.Error != "":
				_, _ = fmt.Fprintf(stdout, "%-14s %s: %s\n", r.Outcome, r.Name, r.Error)
			default:
				_, _ = fmt.Fprintf(stdout, "%-14s %s\n", r.Outcome, r.Name)
			}
		},
	})
	if *asJSON {
		_ = enc.Encode(rep)
	} else {
		_, _ = fmt.Fprintf(stdout, "registered %d, known %d, failed %d", rep.Registered, rep.Known, rep.Failed)
		if *dryRun {
			_, _ = fmt.Fprintf(stdout, ", would register %d", rep.WouldRegister)
		}
		_, _ = fmt.Fprintln(stdout)
	}
	if err != nil {
		return fmt.Errorf("%w (resume with -start-after %q)", err, rep.Last)
	}
	if rep.Failed > 0 {
		return fmt.Errorf("%d objects failed", rep.Failed)
	}
	return nil
}
